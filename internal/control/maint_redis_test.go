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

func TestRdMaintDue(t *testing.T) {
	const mib = 1 << 20
	cases := []struct {
		name  string
		edit  func(s *tunnel.RdMaintSurvey)
		rules []string
		check func(t *testing.T, d []MaintDue)
	}{
		{name: "a healthy server is due nothing", edit: func(s *tunnel.RdMaintSurvey) {
			s.UsedMemory, s.RSS, s.FragRatio, s.FragBytes = 900*mib, 1000*mib, 1.11, 100*mib
			s.AOFBaseSize, s.AOFCurrentSize = 100*mib, 150*mib
		}},
		{name: "a small server's ratio means nothing", edit: func(s *tunnel.RdMaintSurvey) {
			s.UsedMemory, s.RSS, s.FragRatio, s.FragBytes = 2*mib, 12*mib, 6, 10*mib
			s.AOFBaseSize, s.AOFCurrentSize = 1*mib, 20*mib
		}},
		{name: "holes the allocator can fill: defragment, or purge", edit: func(s *tunnel.RdMaintSurvey) {
			s.UsedMemory, s.RSS, s.FragRatio, s.FragBytes = 1000*mib, 1700*mib, 1.7, 700*mib
			s.AllocatorFragRatio, s.AllocatorFragBytes = 1.45, 450*mib
		}, rules: []string{"fragmentation"}, check: func(t *testing.T, d []MaintDue) {
			if d[0].Severity != "medium" || d[0].Action == nil || d[0].Action.Kind != tunnel.MaintRDDefrag || d[0].Action.Weight != tunnel.MaintHeavy ||
				len(d[0].Also) != 1 || d[0].Also[0].Kind != tunnel.MaintRDMemoryPurge || d[0].Title != "Redis holds 700.0 MiB more memory than its data needs" {
				t.Errorf("%+v %+v", d[0], d[0].Action)
			}
		}},
		{name: "high when twice the data and a gigabyte over", edit: func(s *tunnel.RdMaintSurvey) {
			s.UsedMemory, s.RSS, s.FragRatio, s.FragBytes = 2000*mib, 4500*mib, 2.25, 2500*mib
			s.AllocatorFragRatio, s.AllocatorFragBytes = 1.05, 50*mib
		}, rules: []string{"fragmentation"}, check: func(t *testing.T, d []MaintDue) {
			// Most of it is empty pages, not holes: purge.
			if d[0].Severity != "high" || d[0].Action.Kind != tunnel.MaintRDMemoryPurge || len(d[0].Also) != 0 ||
				!strings.Contains(strings.Join(d[0].Evidence, " "), "Little of it is holes") {
				t.Errorf("%+v", d[0])
			}
		}},
		{name: "activedefrag on: it defragments on its own", edit: func(s *tunnel.RdMaintSurvey) {
			s.UsedMemory, s.RSS, s.FragRatio, s.FragBytes = 1000*mib, 1700*mib, 1.7, 700*mib
			s.AllocatorFragRatio, s.AllocatorFragBytes, s.ActiveDefrag = 1.45, 450*mib, true
		}, rules: []string{"fragmentation"}, check: func(t *testing.T, d []MaintDue) {
			if d[0].Action.Kind != tunnel.MaintRDMemoryPurge || !strings.Contains(strings.Join(d[0].Evidence, " "), "on its own") {
				t.Errorf("%+v", d[0])
			}
		}},
		{name: "libc can neither defragment nor purge", edit: func(s *tunnel.RdMaintSurvey) {
			s.Allocator, s.Server = "libc", "valkey"
			s.UsedMemory, s.RSS, s.FragRatio, s.FragBytes = 1000*mib, 1700*mib, 1.7, 700*mib
		}, rules: []string{"fragmentation"}, check: func(t *testing.T, d []MaintDue) {
			if d[0].Action != nil || !strings.HasPrefix(d[0].Title, "Valkey holds") || !strings.Contains(strings.Join(d[0].Evidence, " "), "a restart") {
				t.Errorf("%+v", d[0])
			}
		}},
		{name: "swapping is high and offers nothing", edit: func(s *tunnel.RdMaintSurvey) {
			s.UsedMemory, s.RSS, s.FragRatio, s.FragBytes = 4000*mib, 3000*mib, 0.75, -1000*mib
		}, rules: []string{"swapping"}, check: func(t *testing.T, d []MaintDue) {
			if d[0].Severity != "high" || d[0].Action != nil {
				t.Errorf("%+v", d[0])
			}
		}},
		{name: "a grown AOF: low at 2×, medium at 4×, and says why Redis has not", edit: func(s *tunnel.RdMaintSurvey) {
			s.AOFBaseSize, s.AOFCurrentSize, s.AutoRewritePct = 100*mib, 450*mib, 0
		}, rules: []string{"aof"}, check: func(t *testing.T, d []MaintDue) {
			if d[0].Severity != "medium" || d[0].Action.Kind != tunnel.MaintRDAOFRewrite || d[0].Title != "The append-only file has grown to 4.5× its rewritten size" ||
				!strings.Contains(strings.Join(d[0].Evidence, " "), "never rewrites it on its own") {
				t.Errorf("%+v", d[0])
			}
		}},
		{name: "no AOF, or a rewrite running, is not due", edit: func(s *tunnel.RdMaintSurvey) {
			s.AOFBaseSize, s.AOFCurrentSize, s.AOFRewriting = 100*mib, 450*mib, true
		}},
		{name: "a failed rewrite and a failed write are high", edit: func(s *tunnel.RdMaintSurvey) {
			s.AOFBaseSize, s.AOFCurrentSize, s.AOFRewriteFailed, s.AOFWriteFailed = 100*mib, 120*mib, true, true
		}, rules: []string{"aof", "aof-write"}, check: func(t *testing.T, d []MaintDue) {
			if d[0].Action == nil || d[0].Action.Kind != tunnel.MaintRDAOFRewrite || d[1].Action != nil || d[1].Severity != "high" {
				t.Errorf("%+v %+v", d[0], d[1])
			}
		}},
		{name: "the doctor's findings are shown as it says them", edit: func(s *tunnel.RdMaintSurvey) {
			s.Doctor = "Sam, I detected a few issues in this Redis instance memory implants:\n\n * High allocator fragmentation: This instance has an allocator external fragmentation greater than 1.1.\n\nI'm here to keep you safe, Sam."
			s.DoctorIssues = true
		}, rules: []string{"doctor"}, check: func(t *testing.T, d []MaintDue) {
			if d[0].Severity != "low" || d[0].Action != nil || len(d[0].Evidence) != 3 || !strings.HasPrefix(d[0].Evidence[1], "High allocator") {
				t.Errorf("%+v", d[0])
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := &tunnel.RdMaintSurvey{Version: "7.4.2", Role: "master", Allocator: "jemalloc-5.3.0", AOF: true, AutoRewritePct: 100,
				DefragIgnoreBytes: 100 * mib, DefragLower: 10}
			c.edit(s)
			d := rdMaintDue(s)
			var rules []string
			for _, x := range d {
				rules = append(rules, x.Rule)
				for _, a := range append(x.Also, func() []MaintAction {
					if x.Action != nil {
						return []MaintAction{*x.Action}
					}
					return nil
				}()...) {
					if _, err := tunnel.MaintText(a.Kind, a.Target, a.Options); err != nil {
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

func TestMaintenanceRedis(t *testing.T) {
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
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: tunnel.EngineRedis, Host: "127.0.0.1", Port: 6379,
		Name: "0", Label: "staging", ConfigPath: "/etc/valkey/valkey.conf"}, admin)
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

	v := view()
	if len(v.Kinds) != 3 || strings.Join(v.PlanRules, ",") != "aof,fragmentation" {
		t.Fatalf("kinds %+v, plan rules %v", v.Kinds, v.PlanRules)
	}
	for _, k := range v.Kinds {
		if k.Approval {
			t.Errorf("%s waits for approval on staging", k.Kind)
		}
	}

	// The survey, read back as Redis's Due and its server facts.
	const mib = 1 << 20
	f.rdSurvey = &tunnel.RdMaintSurvey{Server: "valkey", Version: "8.1.1", Role: "master", Allocator: "jemalloc-5.3.0",
		UsedMemory: 1000 * mib, RSS: 1700 * mib, FragRatio: 1.7, FragBytes: 700 * mib, AllocatorFragRatio: 1.45, AllocatorFragBytes: 450 * mib,
		DefragIgnoreBytes: 100 * mib, DefragLower: 10, AOF: true, AOFBaseSize: 100 * mib, AOFCurrentSize: 300 * mib, AutoRewritePct: 0}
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
	if strings.Join(ids, ",") != "fragmentation,aof" {
		t.Fatalf("due: %v", ids)
	}
	if v.Server == nil || v.Server.Edition != "Valkey 8.1.1" || !v.Server.Jemalloc || !v.Server.AOF || v.Server.ActiveDefrag {
		t.Fatalf("server: %+v", v.Server)
	}

	// A plan in its window defragments and rewrites, each once, the
	// defragmenting no longer than the window has left.
	now := time.Now().UTC()
	from := (now.Hour()*60 + now.Minute() - 160 + 1440) % 1440
	spec := `{"name":"Nightly","enabled":true,"windowDays":[0,1,2,3,4,5,6],"windowStart":` + strconv.Itoa(from) +
		`,"windowLen":180,"work":[{"rule":"aof"},{"rule":"fragmentation"}]}`
	call(http.MethodPost, "/plans", strings.Replace(spec, `"aof"`, `"parts"`, 1), http.StatusBadRequest)
	call(http.MethodPost, "/plans", spec, http.StatusCreated)
	for range 2 {
		before := len(f.seen())
		a.TickMaintPlans(ctx, time.Now().UTC())
		for deadline := time.Now().Add(5 * time.Second); len(f.seen()) == before; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the plan ran %v", f.seen())
			}
		}
		idle()
	}
	runs := len(f.seen())
	a.TickMaintPlans(ctx, time.Now().UTC())
	time.Sleep(200 * time.Millisecond)
	idle()
	seen := strings.Join(f.seen(), "\n")
	if len(f.seen()) != runs || !strings.Contains(seen, "BGREWRITEAOF") || !strings.Contains(seen, "CONFIG SET activedefrag yes") {
		t.Fatalf("the window ran %q", f.seen())
	}
	f.mu.Lock()
	var limit string
	for _, o := range f.options {
		if o["maxMinutes"] != "" {
			limit = o["maxMinutes"]
		}
	}
	f.mu.Unlock()
	if n, _ := strconv.Atoi(limit); n < 10 || n > 20 {
		t.Fatalf("defragmenting with %q minutes left in the window", limit)
	}

	// A run names no target; one that does is refused.
	call(http.MethodPost, "/runs", `{"kind":"rd.memory_purge","target":{"schema":"0"}}`, http.StatusBadRequest)
	var r MaintRun
	_ = json.Unmarshal(call(http.MethodPost, "/runs", `{"kind":"rd.memory_purge"}`, http.StatusAccepted), &r)
	if r.State != "queued" || r.Statement != "MEMORY PURGE" {
		t.Fatalf("purge: %+v", r)
	}
	idle()
}
