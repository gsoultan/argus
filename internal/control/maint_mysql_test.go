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

func TestMyMaintDue(t *testing.T) {
	now := time.Date(2026, 12, 12, 3, 0, 0, 0, time.UTC)
	tbl := func(name string, mut func(*tunnel.MyMaintTable)) tunnel.MyMaintTable {
		x := tunnel.MyMaintTable{Name: name, Engine: "InnoDB", Rows: 1_000_000, DataBytes: 2 << 30, IndexBytes: 1 << 30, Modified: 10}
		if mut != nil {
			mut(&x)
		}
		return x
	}
	cases := []struct {
		name  string
		edit  func(s *tunnel.MyMaintSurvey)
		rules []string
		check func(t *testing.T, d []MaintDue)
	}{
		{name: "a healthy database is due nothing", edit: func(s *tunnel.MyMaintSurvey) {
			s.Tables = []tunnel.MyMaintTable{tbl("orders", nil)}
		}},
		{name: "a replica is due nothing: maintenance runs on its source", edit: func(s *tunnel.MyMaintSurvey) {
			s.ReadOnly = true
			s.Tables = []tunnel.MyMaintTable{tbl("orders", func(x *tunnel.MyMaintTable) { x.FreeBytes, x.Modified = 3<<30, 900_000 })}
		}},
		{name: "much free space in an InnoDB table: optimize online", edit: func(s *tunnel.MyMaintSurvey) {
			s.Tables = []tunnel.MyMaintTable{tbl("orders", func(x *tunnel.MyMaintTable) { x.FreeBytes = 3 << 30 })}
		}, rules: []string{"data-free"}, check: func(t *testing.T, d []MaintDue) {
			a := d[0].Action
			if a.Kind != tunnel.MaintMyOptimize || a.Target.Schema != "shop" || a.Target.Table != "orders" || a.Weight != tunnel.MaintHeavy ||
				d[0].Severity != "medium" || d[0].Title != "shop.orders is 50% free space" {
				t.Errorf("%+v %+v", d[0], a)
			}
		}},
		{name: "a FULLTEXT table is offered the rebuild that holds writes", edit: func(s *tunnel.MyMaintSurvey) {
			s.Tables = []tunnel.MyMaintTable{tbl("docs", func(x *tunnel.MyMaintTable) { x.FreeBytes, x.Fulltext = 1<<30, true })}
		}, rules: []string{"data-free"}, check: func(t *testing.T, d []MaintDue) {
			if d[0].Action.Kind != tunnel.MaintMyRebuildOffline || d[0].Action.Weight != tunnel.MaintLocks || d[0].Severity != "low" {
				t.Errorf("%+v", d[0].Action)
			}
		}},
		{name: "a shared tablespace gives nothing back, so nothing is proposed", edit: func(s *tunnel.MyMaintSurvey) {
			s.FilePerTable = false
			s.Tables = []tunnel.MyMaintTable{tbl("orders", func(x *tunnel.MyMaintTable) { x.FreeBytes = 3 << 30 })}
		}},
		{name: "a little free space, or a small share of a big table, is ordinary", edit: func(s *tunnel.MyMaintSurvey) {
			s.Tables = []tunnel.MyMaintTable{tbl("a", func(x *tunnel.MyMaintTable) { x.FreeBytes = 100 << 20; x.DataBytes, x.IndexBytes = 100<<20, 0 }),
				tbl("b", func(x *tunnel.MyMaintTable) { x.FreeBytes = 500 << 20 })}
		}},
		{name: "a fifth of the rows changed since the statistics", edit: func(s *tunnel.MyMaintSurvey) {
			at := now.Add(-40 * 24 * time.Hour)
			s.Tables = []tunnel.MyMaintTable{tbl("orders", func(x *tunnel.MyMaintTable) { x.Modified, x.StatsUpdated = 300_000, &at }),
				tbl("tiny", func(x *tunnel.MyMaintTable) { x.Rows, x.Modified = 10, 900 }),
				tbl("unknown", func(x *tunnel.MyMaintTable) { x.Modified = -1 })}
		}, rules: []string{"stale-stats"}, check: func(t *testing.T, d []MaintDue) {
			if d[0].Action.Kind != tunnel.MaintMyAnalyze || !strings.Contains(strings.Join(d[0].Evidence, " "), "40 d") {
				t.Errorf("%+v", d[0])
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := &tunnel.MyMaintSurvey{Database: "shop", Version: "8.4.3", Histograms: true, FilePerTable: true, Modified: true}
			c.edit(s)
			d := myMaintDue(s, now)
			var rules []string
			for _, x := range d {
				rules = append(rules, x.Rule)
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
}

func TestMaintenanceMySQL(t *testing.T) {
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
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: tunnel.EngineMySQL, Host: "127.0.0.1", Port: 3306,
		Name: "shop", Label: "staging"}, admin)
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

	v := view()
	kinds := map[string]bool{}
	for _, k := range v.Kinds {
		kinds[k.Kind] = true
		if tunnel.MaintEngine(k.Kind) != tunnel.EngineMySQL {
			t.Errorf("a %s database offers %s", db.Engine, k.Kind)
		}
	}
	if !kinds[tunnel.MaintMyOptimize] || !kinds[tunnel.MaintMyHistogram] || strings.Join(v.PlanRules, ",") != "stale-stats,data-free" {
		t.Fatalf("kinds %+v, plan rules %v", v.Kinds, v.PlanRules)
	}
	call(http.MethodPost, "/runs", `{"kind":"ms.stats","target":{"schema":"dbo","table":"orders"}}`, http.StatusBadRequest)

	// The survey, as the agent sends it, read back as MySQL's Due and its
	// server facts.
	f.mySurvey = &tunnel.MyMaintSurvey{Database: "shop", Version: "11.4.4-MariaDB", MariaDB: true, FilePerTable: true, Modified: true,
		Tables: []tunnel.MyMaintTable{{Name: "orders", Engine: "InnoDB", Rows: 1000, DataBytes: 1 << 30, FreeBytes: 2 << 30, Modified: 5}}}
	if ok, err := s.ClaimMaintSurvey(ctx, db.ID, 0, 0); err != nil || !ok {
		t.Fatal(ok, err)
	}
	a.SurveyMaint(ctx, db)
	v = view()
	if len(v.Due) != 1 || v.Due[0].Rule != "data-free" || v.Due[0].Action.Kind != tunnel.MaintMyOptimize {
		t.Fatalf("due: %+v", v.Due)
	}
	if v.Server == nil || !v.Server.MariaDB || v.Server.Histograms {
		t.Fatalf("server: %+v", v.Server)
	}

	// A plan in its window runs the online OPTIMIZE; plans take MySQL's
	// rules only.
	now := time.Now().UTC()
	from := (now.Hour()*60 + now.Minute() - 60 + 1440) % 1440
	spec := func(rule string) string {
		return `{"name":"Nightly","enabled":true,"windowDays":[0,1,2,3,4,5,6],"windowStart":` + strconv.Itoa(from) +
			`,"windowLen":180,"work":[{"rule":"` + rule + `"}]}`
	}
	call(http.MethodPost, "/plans", spec("checkdb"), http.StatusBadRequest)
	call(http.MethodPost, "/plans", spec("data-free"), http.StatusCreated)
	a.TickMaintPlans(ctx, time.Now().UTC())
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if seen := f.seen(); seen[len(seen)-1] == "OPTIMIZE TABLE `shop`.`orders`" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the plan ran %v", f.seen())
		}
	}

	// What holds writes waits for approval, even on staging.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if busy, _ := s.MaintRunActive(ctx, db.ID); !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a run stayed active")
		}
	}
	var off MaintRun
	_ = json.Unmarshal(call(http.MethodPost, "/runs", `{"kind":"my.rebuild_offline","target":{"schema":"shop","table":"orders"}}`,
		http.StatusAccepted), &off)
	if off.State != "waiting" || off.Weight != tunnel.MaintLocks {
		t.Fatalf("offline rebuild: %+v", off)
	}
}
