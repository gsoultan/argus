package control

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

func TestChMaintDue(t *testing.T) {
	now := time.Date(2026, 12, 12, 3, 0, 0, 0, time.UTC)
	failed := now.Add(-time.Minute)
	cases := []struct {
		name  string
		edit  func(s *tunnel.ChMaintSurvey)
		rules []string
		check func(t *testing.T, d []MaintDue)
	}{
		{name: "a healthy database is due nothing", edit: func(s *tunnel.ChMaintSurvey) {
			s.Partitions = []tunnel.ChMaintPartition{{Table: "events", ID: "202612", Parts: 40}}
			s.SystemLogs = []tunnel.ChMaintSystemLog{{Name: "query_log", Bytes: 2 << 30, TTL: true}, {Name: "trace_log", Bytes: 100 << 20}}
		}},
		{name: "parts piling up: low, medium, and high once inserts are slowed", edit: func(s *tunnel.ChMaintSurvey) {
			s.Partitions = []tunnel.ChMaintPartition{{Table: "events", ID: "202612", Parts: 1200, Rows: 9_000_000, Bytes: 3 << 30},
				{Table: "events", ID: "202611", Parts: 600}, {Table: "clicks", ID: "all", Parts: 320}, {Table: "clicks", ID: "x", Parts: 299}}
		}, rules: []string{"parts", "parts", "parts"}, check: func(t *testing.T, d []MaintDue) {
			if d[0].Severity != "high" || d[1].Severity != "medium" || d[2].Severity != "low" {
				t.Errorf("severities %s %s %s", d[0].Severity, d[1].Severity, d[2].Severity)
			}
			a := d[0].Action
			if a.Kind != tunnel.MaintCHOptimize || a.Weight != tunnel.MaintHeavy || a.Options["partition"] != "202612" ||
				d[0].ID != "parts:logs.events:202612" || d[0].Title != "Partition 202612 of logs.events has 1,200 parts" {
				t.Errorf("%+v %+v", d[0], a)
			}
			if len(d[0].Also) != 1 || d[0].Also[0].Kind != tunnel.MaintCHOptimizeFinal || d[0].Also[0].Weight != tunnel.MaintLocks {
				t.Errorf("also %+v", d[0].Also)
			}
			if !strings.Contains(strings.Join(d[0].Evidence, " "), "being slowed down now") {
				t.Errorf("evidence %v", d[0].Evidence)
			}
		}},
		{name: "the server's own thresholds are the ones measured against", edit: func(s *tunnel.ChMaintSurvey) {
			s.PartsToDelay, s.PartsToThrow = 150, 300
			s.Partitions = []tunnel.ChMaintPartition{{Table: "events", ID: "1", Parts: 160}}
		}, rules: []string{"parts"}, check: func(t *testing.T, d []MaintDue) {
			if d[0].Severity != "high" {
				t.Errorf("%+v", d[0])
			}
		}},
		{name: "a failing mutation is high and offers the kill; a slow one is low", edit: func(s *tunnel.ChMaintSurvey) {
			s.Mutations = []tunnel.ChMaintMutation{
				{Table: "events", ID: "mutation_7.txt", Command: "UPDATE s = 'x' WHERE 1", Created: now.Add(-2 * time.Hour), PartsToDo: 4,
					FailReason: "Code: 395. DB::Exception: boom", FailedAt: &failed},
				{Table: "events", ID: "mutation_8.txt", Command: "DELETE WHERE id < 10", Created: now.Add(-30 * time.Hour), PartsToDo: 100},
				{Table: "events", ID: "mutation_9.txt", Command: "DELETE WHERE id < 20", Created: now.Add(-time.Hour), PartsToDo: 100}}
		}, rules: []string{"mutation-failed", "mutation-slow"}, check: func(t *testing.T, d []MaintDue) {
			a := d[0].Action
			if a.Kind != tunnel.MaintCHKillMutation || a.Weight != tunnel.MaintDrops || a.Options["mutation"] != "mutation_7.txt" ||
				!strings.Contains(strings.Join(d[0].Evidence, " "), "1 min ago: Code: 395") {
				t.Errorf("%+v %+v", d[0], a)
			}
			if d[1].Severity != "low" || !strings.Contains(d[1].Title, "has run for 30 h") {
				t.Errorf("%+v", d[1])
			}
		}},
		{name: "detached parts: the ones ClickHouse set aside are offered, the ones a person detached are not", edit: func(s *tunnel.ChMaintSurvey) {
			s.Detached = []tunnel.ChMaintDetached{
				{Table: "events", Name: "broken-on-start_202612_1_1_0", Reason: "broken-on-start", Bytes: 1 << 20},
				{Table: "events", Name: "ignored_202612_2_2_0", Reason: "ignored", Bytes: 1 << 20},
				{Table: "events", Name: "202612_3_3_0", Bytes: 1 << 20},
				{Table: "clicks", Name: "all_1_1_0"},
				{Table: "views", Name: "attaching_all_1_1_0", Reason: "attaching"}}
		}, rules: []string{"detached", "detached", "detached"}, check: func(t *testing.T, d []MaintDue) {
			a := d[0].Action
			if d[0].Severity != "medium" || a.Kind != tunnel.MaintCHDropDetached || a.Options["parts"] != "broken-on-start_202612_1_1_0,ignored_202612_2_2_0" {
				t.Errorf("%+v %+v", d[0], a)
			}
			ev := strings.Join(d[0].Evidence, " ")
			if !strings.Contains(ev, "1 broken-on-start, 1 ignored") || !strings.Contains(ev, "1 more were detached by hand") {
				t.Errorf("evidence %v", d[0].Evidence)
			}
			if d[1].Action != nil || d[1].ID != "detached-kept:logs.clicks" || d[2].Action != nil {
				t.Errorf("%+v / %+v", d[1], d[2])
			}
		}},
		{name: "more detached parts than one run drops", edit: func(s *tunnel.ChMaintSurvey) {
			for i := range 130 {
				s.Detached = append(s.Detached, tunnel.ChMaintDetached{Table: "events", Name: "ignored_all_" + strconv.Itoa(i) + "_0", Reason: "ignored"})
			}
		}, rules: []string{"detached"}, check: func(t *testing.T, d []MaintDue) {
			parts, _ := tunnel.CHDetachedParts(d[0].Action.Options["parts"])
			if len(parts) != tunnel.MaintCHDetachedMax || d[0].Severity != "low" ||
				!strings.Contains(strings.Join(d[0].Evidence, " "), "and 95 more") {
				t.Errorf("%d parts, %+v", len(parts), d[0])
			}
		}},
		{name: "system logs without a TTL", edit: func(s *tunnel.ChMaintSurvey) {
			s.SystemLogs = []tunnel.ChMaintSystemLog{{Name: "query_log", Bytes: 12 << 30}, {Name: "trace_log", Bytes: 2 << 30},
				{Name: "part_log", Bytes: 5 << 30, TTL: true}}
		}, rules: []string{"system-log-ttl"}, check: func(t *testing.T, d []MaintDue) {
			if d[0].Severity != "medium" || d[0].Action != nil || !strings.Contains(d[0].Evidence[0], "system.query_log (12.0 GiB), system.trace_log (2.0 GiB)") {
				t.Errorf("%+v", d[0])
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := &tunnel.ChMaintSurvey{Database: "logs", Version: "24.8.14.39", PartsToDelay: 1000, PartsToThrow: 3000}
			c.edit(s)
			d := chMaintDue(s, now)
			var rules []string
			for _, x := range d {
				rules = append(rules, x.Rule)
				for _, a := range x.Also {
					if _, err := tunnel.MaintText(a.Kind, a.Target, a.Options); err != nil {
						t.Errorf("%s offers a run that does not build: %v", x.Rule, err)
					}
				}
				if x.Action != nil {
					if _, err := tunnel.MaintText(x.Action.Kind, x.Action.Target, x.Action.Options); err != nil {
						t.Errorf("%s offers a run that does not build: %v", x.Rule, err)
					}
				}
			}
			if strings.Join(rules, ",") != strings.Join(c.rules, ",") {
				t.Fatalf("rules %v, want %v", rules, c.rules)
			}
			if c.check != nil {
				c.check(t, d)
			}
		})
	}

	// The alert: none below the first threshold, a warning past it, and
	// critical at four fifths of the way to refusing inserts.
	db := Database{ID: "d1", Name: "logs"}
	s := &tunnel.ChMaintSurvey{Database: "logs", PartsToDelay: 1000, PartsToThrow: 3000,
		Partitions: []tunnel.ChMaintPartition{{Table: "events", ID: "1", Parts: 999}, {Table: "events", ID: "2", Parts: 10}}}
	if w := chMaintAlertsFor(db, s); len(w) != 0 {
		t.Fatalf("below the threshold: %+v", w)
	}
	s.Partitions[1].Parts = 1500
	if w := chMaintAlertsFor(db, s); len(w) != 1 || w[0].Severity != "warning" || w[0].Subject != "maint-chparts:d1" ||
		w[0].Title != "logs: partition 2 of events has 1,500 parts" {
		t.Fatalf("warning: %+v", w)
	}
	s.Partitions[1].Parts = 2400
	if w := chMaintAlertsFor(db, s); len(w) != 1 || w[0].Severity != "critical" || maintAlertSubject("d1", w[0].Key) != w[0].Subject {
		t.Fatalf("critical: %+v", w)
	}
}

func TestMaintenanceClickHouse(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	pub, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	f := &maintAgent{t: t, pub: pub}
	a.openAgent = f.open

	asset, _ := enrolledAsset(t, s, h)
	if _, err := s.pool.Exec(ctx, `UPDATE agent_credentials SET tunnel_seen_at = now() WHERE lower(hostname) = lower($1)`, asset.Hostname); err != nil {
		t.Fatal(err)
	}
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: tunnel.EngineClickHouse, Host: "127.0.0.1", Port: 9000,
		Name: "logs", Label: "staging"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/databases/" + db.ID + "/maintenance"
	call := func(method, path, body string, want int) []byte {
		t.Helper()
		w := do(t, h, method, base+path, "admin-token", body)
		if w.Code != want {
			t.Fatalf("%s %s: %d %s, want %d", method, path, w.Code, w.Body, want)
		}
		return w.Body.Bytes()
	}
	view := func() maintView {
		t.Helper()
		var v maintView
		_ = json.Unmarshal(call(http.MethodGet, "", ``, http.StatusOK), &v)
		return v
	}
	idle := func() {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if busy, _ := s.MaintRunActive(ctx, db.ID); !busy {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("a run stayed active")
			}
		}
	}
	alerts := func() []string {
		t.Helper()
		rows, err := s.pool.Query(ctx, `SELECT severity FROM console_alerts WHERE subject = $1 AND closed = '' ORDER BY seq`, "maint-chparts:"+db.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var sv string
			_ = rows.Scan(&sv)
			out = append(out, sv)
		}
		return out
	}

	v := view()
	kinds := map[string]bool{}
	for _, k := range v.Kinds {
		kinds[k.Kind] = true
		if tunnel.MaintEngine(k.Kind) != tunnel.EngineClickHouse {
			t.Errorf("a %s database offers %s", db.Engine, k.Kind)
		}
	}
	if len(kinds) != 5 || !kinds[tunnel.MaintCHDropDetached] || strings.Join(v.PlanRules, ",") != "parts" {
		t.Fatalf("kinds %+v, plan rules %v", v.Kinds, v.PlanRules)
	}

	// The survey, read back as ClickHouse's Due, its server facts and the
	// parts alert.
	f.chSurvey = &tunnel.ChMaintSurvey{Database: "logs", Version: "24.8.14.39", PartsToDelay: 1000, PartsToThrow: 3000,
		Tables:     []tunnel.ChMaintTable{{Name: "events", Engine: "MergeTree", Parts: 1900, Partitions: 2}},
		Partitions: []tunnel.ChMaintPartition{{Table: "events", ID: "202612", Parts: 1400}, {Table: "events", ID: "202611", Parts: 500}},
		Mutations: []tunnel.ChMaintMutation{{Table: "events", ID: "mutation_7.txt", Command: "UPDATE s = 'x' WHERE 1",
			Created: time.Now().Add(-time.Hour), PartsToDo: 3, FailReason: "boom"}}}
	survey := func() {
		t.Helper()
		if ok, err := s.ClaimMaintSurvey(ctx, db.ID, 0, 0); err != nil || !ok {
			t.Fatal(ok, err)
		}
		a.SurveyMaint(ctx, db)
	}
	survey()
	v = view()
	var ids []string
	for _, d := range v.Due {
		ids = append(ids, d.ID)
	}
	if strings.Join(ids, ",") != "parts:logs.events:202612,mutation:logs.events:mutation_7.txt,parts:logs.events:202611" {
		t.Fatalf("due: %v", ids)
	}
	if v.Server == nil || v.Server.Edition != "24.8.14.39" {
		t.Fatalf("server: %+v", v.Server)
	}
	if got := alerts(); len(got) != 1 || got[0] != "warning" {
		t.Fatalf("parts alert: %v", got)
	}

	// A plan in its window merges both partitions of the table, each once:
	// the partition is part of what a window has done.
	now := time.Now().UTC()
	from := (now.Hour()*60 + now.Minute() - 60 + 1440) % 1440
	spec := func(rule string) string {
		return `{"name":"Nightly","enabled":true,"windowDays":[0,1,2,3,4,5,6],"windowStart":` + strconv.Itoa(from) +
			`,"windowLen":180,"work":[{"rule":"` + rule + `"}]}`
	}
	call(http.MethodPost, "/plans", spec("free-space"), http.StatusBadRequest)
	call(http.MethodPost, "/plans", spec("parts"), http.StatusCreated)
	stmt := func(p string) string {
		x, _ := tunnel.MaintText(tunnel.MaintCHOptimize, tunnel.MaintTarget{Schema: "logs", Table: "events"}, map[string]string{"partition": p})
		return x
	}
	for _, p := range []string{"202612", "202611"} {
		a.TickMaintPlans(ctx, time.Now().UTC())
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if seen := f.seen(); seen[len(seen)-1] == stmt(p) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the plan ran %v, want partition %s", f.seen(), p)
			}
		}
		idle()
	}
	runs := len(f.seen())
	a.TickMaintPlans(ctx, time.Now().UTC())
	time.Sleep(200 * time.Millisecond)
	idle()
	if len(f.seen()) != runs {
		t.Fatalf("the window ran more than its work: %v", f.seen()[runs:])
	}

	// Killing a mutation, dropping detached parts and FINAL wait for
	// approval even on staging; MATERIALIZE TTL does not.
	for _, body := range []string{`{"kind":"ch.kill_mutation","target":{"schema":"logs","table":"events"},"options":{"mutation":"mutation_7.txt"}}`,
		`{"kind":"ch.drop_detached","target":{"schema":"logs","table":"events"},"options":{"parts":"ignored_all_1_1_0"}}`,
		`{"kind":"ch.optimize_final","target":{"schema":"logs","table":"events"}}`} {
		var r MaintRun
		_ = json.Unmarshal(call(http.MethodPost, "/runs", body, http.StatusAccepted), &r)
		if r.State != "waiting" {
			t.Fatalf("%s: %+v", body, r)
		}
	}
	call(http.MethodPost, "/runs", `{"kind":"ch.optimize","target":{"schema":"logs","table":"events"},"options":{"partition":"x'"}}`, http.StatusBadRequest)

	// Merged: the alert closes.
	f.mu.Lock()
	f.chSurvey.Partitions = []tunnel.ChMaintPartition{{Table: "events", ID: "202612", Parts: 12}}
	f.chSurvey.Mutations = nil
	f.mu.Unlock()
	survey()
	if got := alerts(); len(got) != 0 {
		t.Fatalf("still open: %v", got)
	}
	if v = view(); len(v.Due) != 0 {
		t.Fatalf("due after the merge: %+v", v.Due)
	}
}
