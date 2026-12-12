package control

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// A plan's spec: what it refuses, and what it tidies.
func TestMaintPlanSpec(t *testing.T) {
	good := func() MaintPlanSpec {
		return MaintPlanSpec{Name: " Nightly upkeep ", Enabled: true, WindowDays: []int{0, 3, 0}, WindowStart: 120, WindowLen: 180,
			Work: []MaintPlanWork{{Rule: "dead-rows"}, {Rule: "stale-stats"}, {Rule: "dead-rows"}}}
	}
	p := good()
	if err := p.validate(tunnel.EnginePostgres); err != nil || p.Name != "Nightly upkeep" || len(p.WindowDays) != 2 || len(p.Work) != 2 {
		t.Fatalf("tidy: %+v %v", p, err)
	}
	if !strings.Contains(p.words(), "Sun, Wed 02:00 to 05:00 server time") {
		t.Fatalf("words: %s", p.words())
	}
	for name, edit := range map[string]func(*MaintPlanSpec){
		"no name":                 func(p *MaintPlanSpec) { p.Name = "  " },
		"no day":                  func(p *MaintPlanSpec) { p.WindowDays = nil },
		"day 7":                   func(p *MaintPlanSpec) { p.WindowDays = []int{7} },
		"start past midnight":     func(p *MaintPlanSpec) { p.WindowStart = 1440 },
		"a window under 30 min":   func(p *MaintPlanSpec) { p.WindowLen = 20 },
		"a window over 12 h":      func(p *MaintPlanSpec) { p.WindowLen = 721 },
		"nothing to do":           func(p *MaintPlanSpec) { p.Work = nil },
		"VACUUM FULL is no rule":  func(p *MaintPlanSpec) { p.Work = []MaintPlanWork{{Rule: "table-bloat"}} },
		"sequences have no fixer": func(p *MaintPlanSpec) { p.Work = []MaintPlanWork{{Rule: "sequence"}} },
	} {
		p := good()
		edit(&p)
		if err := p.validate(tunnel.EnginePostgres); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Windows on the server's clock, including one that runs past midnight
// and a server east of UTC.
func TestMaintPlanWindow(t *testing.T) {
	p := MaintPlanSpec{WindowDays: []int{0}, WindowStart: 23 * 60, WindowLen: 180} // Sunday 23:00 to Monday 02:00
	sun := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)                           // a Sunday
	for _, c := range []struct {
		at     time.Time
		offset int
		open   bool
	}{
		{sun.Add(22*time.Hour + 59*time.Minute), 0, false},
		{sun.Add(23 * time.Hour), 0, true},
		{sun.Add(25*time.Hour + 59*time.Minute), 0, true}, // Monday 01:59, still Sunday's window
		{sun.Add(26 * time.Hour), 0, false},
		// Jakarta is UTC+7: 23:00 there is 16:00 UTC.
		{sun.Add(16 * time.Hour), 7 * 60, true},
		{sun.Add(23 * time.Hour), 7 * 60, false},
	} {
		start, end, open := p.window(c.at, c.offset)
		if open != c.open {
			t.Errorf("%s at %+d: open %v", c.at, c.offset, open)
		}
		if open && end.Sub(start) != 3*time.Hour {
			t.Errorf("%s: window %s to %s", c.at, start, end)
		}
	}
	if n := p.next(sun, 0); n == nil || !n.Equal(sun.Add(23*time.Hour)) {
		t.Fatalf("next: %v", n)
	}
}

// What a plan takes on: its rules only, never what locks, and of what
// drops only the copy a stopped rebuild left.
func TestMaintPlanCovers(t *testing.T) {
	p := MaintPlanSpec{Work: []MaintPlanWork{{Rule: "dead-rows"}, {Rule: "invalid-index"}, {Rule: "index-bloat"}}}
	act := func(kind string, t tunnel.MaintTarget) *MaintAction {
		return &MaintAction{Kind: kind, Target: t, Weight: tunnel.MaintWeight(kind)}
	}
	tbl := tunnel.MaintTarget{Schema: "public", Table: "orders"}
	for _, c := range []struct {
		d    MaintDue
		want bool
	}{
		{MaintDue{Rule: "dead-rows", Action: act(tunnel.MaintPGVacuum, tbl)}, true},
		{MaintDue{Rule: "stale-stats", Action: act(tunnel.MaintPGAnalyze, tbl)}, false},
		{MaintDue{Rule: "holder"}, false},
		{MaintDue{Rule: "invalid-index", Action: act(tunnel.MaintPGDropInvalid, tunnel.MaintTarget{Schema: "public", Index: "orders_pkey_ccnew"})}, true},
		{MaintDue{Rule: "invalid-index", Action: act(tunnel.MaintPGDropInvalid, tunnel.MaintTarget{Schema: "public", Index: "orders_email_key"})}, false},
		{MaintDue{Rule: "index-bloat", Action: act(tunnel.MaintPGReindex, tunnel.MaintTarget{Schema: "public", Index: "orders_pkey"})}, true},
		// Even if a rule ever offered it, a plan never locks a table.
		{MaintDue{Rule: "dead-rows", Action: act(tunnel.MaintPGVacuumFull, tbl)}, false},
	} {
		if got := planCovers(p, c.d); got != c.want {
			t.Errorf("%s %s: %v", c.d.Rule, c.d.Action, got)
		}
	}
}

// Plans through the API and the scheduler: on staging a plan is in force
// at once; in its window the scheduler runs the fix of each Due item it
// takes on, once per window and one at a time, and names the plan; a run
// sent to the next window waits for it and starts first; a run still going
// when the window closes is cancelled. On production a plan change waits
// for someone else and the version in force goes on; turning it off does
// not wait; a plan that was never approved goes when it is denied. With no
// plan left, a run that waited for a window is skipped.
func TestMaintenancePlans(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	pub, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	f := &maintAgent{t: t, pub: pub}
	a.openAgent = f.open
	approver, _ := newAccount(t, s, "approver")
	a.UserTokens["approver-token"] = approver

	asset, _ := enrolledAsset(t, s, h)
	if _, err := s.pool.Exec(ctx, `UPDATE agent_credentials SET tunnel_seen_at = now() WHERE lower(hostname) = lower($1)`, asset.Hostname); err != nil {
		t.Fatal(err)
	}
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: "postgres", Host: "/var/run/postgresql",
		Port: 5432, Name: "shop", Label: "staging"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/databases/" + db.ID + "/maintenance"
	call := func(method, path, token, body string, want int) []byte {
		t.Helper()
		w := do(t, h, method, base+path, token, body)
		if w.Code != want {
			t.Fatalf("%s %s: %d %s, want %d", method, path, w.Code, w.Body, want)
		}
		return w.Body.Bytes()
	}
	view := func() maintView {
		t.Helper()
		var v maintView
		_ = json.Unmarshal(call(http.MethodGet, "", "admin-token", ``, http.StatusOK), &v)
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

	// A window open now: every day, from an hour ago for three hours (UTC:
	// this server reports no clock of its own).
	now := time.Now().UTC()
	from := (now.Hour()*60 + now.Minute() - 60 + 1440) % 1440
	spec := func(enabled bool, rules ...string) string {
		work := make([]string, len(rules))
		for i, r := range rules {
			work[i] = `{"rule":"` + r + `"}`
		}
		b, _ := json.Marshal(map[string]any{"name": "Nightly upkeep", "enabled": enabled, "windowDays": []int{0, 1, 2, 3, 4, 5, 6},
			"windowStart": from, "windowLen": 180})
		return strings.TrimSuffix(string(b), "}") + `,"work":[` + strings.Join(work, ",") + `]}`
	}

	// Without a window, nothing can be sent to one.
	call(http.MethodPost, "/runs", "admin-token", `{"kind":"pg.analyze","target":{"schema":"public","table":"orders"},"when":"window"}`, http.StatusConflict)
	call(http.MethodPost, "/plans", "admin-token", `{"name":"x","windowDays":[1],"windowStart":0,"windowLen":60,"work":[{"rule":"table-bloat"}]}`, http.StatusBadRequest)

	var plan MaintPlan
	_ = json.Unmarshal(call(http.MethodPost, "/plans", "admin-token", spec(true, "dead-rows", "stale-stats"), http.StatusCreated), &plan)
	if plan.Version != 1 || plan.Pending != nil || !plan.Enabled {
		t.Fatalf("staging plan: %+v", plan)
	}
	if v := view(); len(v.Plans) != 1 || !v.Plans[0].InWindow || v.NextWindow == nil {
		t.Fatalf("view: %+v", v.Plans)
	}

	// The survey says two tables need work, and one needs VACUUM FULL,
	// which no plan takes on.
	tbl := func(name string, dead, mod int64) tunnel.PGMaintTable {
		return tunnel.PGMaintTable{Schema: "public", Name: name, Live: 100_000, Dead: dead, ModSinceAnalyze: mod,
			LastAutoanalyze: new(time.Now()), LastAutovacuum: new(time.Now())}
	}
	sv := &tunnel.PGMaintSurvey{BlockSize: 8192, FreezeMaxAge: 200_000_000, AutovacuumOn: true,
		Tables: []tunnel.PGMaintTable{tbl("orders", 80_000, 0), tbl("customers", 0, 90_000)}}
	if _, err := s.ClaimMaintSurvey(ctx, db.ID, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.PutMaintSurvey(ctx, db.ID, sv, ""); err != nil {
		t.Fatal(err)
	}

	// A single run sent to the window starts before the plan's own work.
	var sent MaintRun
	_ = json.Unmarshal(call(http.MethodPost, "/runs", "admin-token",
		`{"kind":"pg.reindex","target":{"schema":"public","index":"orders_pkey"},"when":"window"}`, http.StatusAccepted), &sent)
	if sent.State != "scheduled" || sent.WindowStart == nil {
		t.Fatalf("sent to the window: %+v", sent)
	}
	tick := func() {
		t.Helper()
		a.TickMaintPlans(ctx, time.Now().UTC())
		idle()
	}
	for range 4 {
		tick()
	}
	ran := f.seen()
	want := []string{"REINDEX INDEX CONCURRENTLY public.orders_pkey", "VACUUM (ANALYZE) public.orders", "ANALYZE public.customers"}
	if strings.Join(ran, "|") != strings.Join(want, "|") {
		t.Fatalf("ran %q, want %q", ran, want)
	}
	runs, _ := s.MaintRuns(ctx, db.ID, nil, 10)
	for _, r := range runs[:2] {
		if r.PlanID == nil || *r.PlanID != plan.ID || r.RequestedBy != "plan “Nightly upkeep” v1" || r.WindowStart == nil || r.State != "done" {
			t.Fatalf("plan run: %+v", r)
		}
	}

	// The window closes on a run still going: it is cancelled.
	f.mu.Lock()
	f.hold, f.busy = true, make(chan struct{})
	busy := f.busy
	f.mu.Unlock()
	var held MaintRun
	_ = json.Unmarshal(call(http.MethodPost, "/runs", "admin-token", `{"kind":"pg.freeze","target":{"schema":"public","table":"orders"},"when":"window"}`,
		http.StatusAccepted), &held)
	a.TickMaintPlans(ctx, time.Now().UTC())
	<-busy
	a.TickMaintPlans(ctx, held.WindowEnd.Add(time.Minute))
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		r, _ := s.MaintRun(ctx, held.ID)
		if r.State == "cancelled" {
			if r.CancelledBy == nil || *r.CancelledBy != maintWindowCloser {
				t.Fatalf("closed: %+v", r)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("run past its window stayed %s", r.State)
		}
	}
	f.mu.Lock()
	f.hold = false
	f.mu.Unlock()

	// Production: a change waits for someone else, and the version in force
	// goes on meanwhile.
	if _, err := s.pool.Exec(ctx, `UPDATE databases SET label = 'production' WHERE id::text = $1`, db.ID); err != nil {
		t.Fatal(err)
	}
	var changed MaintPlan
	_ = json.Unmarshal(call(http.MethodPut, "/plans/"+plan.ID, "admin-token", spec(true, "dead-rows", "stale-stats", "index-bloat"), http.StatusAccepted), &changed)
	if changed.Version != 1 || changed.Pending == nil || changed.RequestID == nil || len(changed.Work) != 2 {
		t.Fatalf("pending: %+v", changed)
	}
	call(http.MethodPut, "/plans/"+plan.ID, "admin-token", spec(true, "dead-rows"), http.StatusConflict)
	w := do(t, h, http.MethodPost, "/api/v1/requests/"+*changed.RequestID+"/decision", "approver-token", `{"decision":"approved"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	got, _ := s.MaintPlan(ctx, plan.ID)
	if got.Version != 2 || got.Pending != nil || len(got.Work) != 3 || got.ApprovedBy == nil || *got.ApprovedBy != approver {
		t.Fatalf("approved: %+v", got)
	}
	// Turning it off does not wait.
	_ = json.Unmarshal(call(http.MethodPut, "/plans/"+plan.ID, "admin-token", spec(false, "dead-rows", "stale-stats", "index-bloat"), http.StatusOK), &got)
	if got.Enabled || got.Version != 3 {
		t.Fatalf("off: %+v", got)
	}

	// A new plan on production is off until approved, and goes if denied.
	var fresh MaintPlan
	_ = json.Unmarshal(call(http.MethodPost, "/plans", "admin-token", spec(true, "wraparound"), http.StatusAccepted), &fresh)
	if fresh.Version != 0 || fresh.Enabled || fresh.RequestID == nil {
		t.Fatalf("new on production: %+v", fresh)
	}
	w = do(t, h, http.MethodPost, "/api/v1/requests/"+*fresh.RequestID+"/decision", "approver-token", `{"decision":"denied","note":"not now"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("deny: %d %s", w.Code, w.Body)
	}
	if _, err := s.MaintPlan(ctx, fresh.ID); err != ErrMaintPlanNotFound {
		t.Fatalf("a denied new plan stayed: %v", err)
	}

	// No plan turned on: a run that waited for a window is skipped.
	if _, err := s.pool.Exec(ctx, `UPDATE databases SET label = 'staging' WHERE id::text = $1`, db.ID); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(call(http.MethodPut, "/plans/"+plan.ID, "admin-token", spec(true, "dead-rows"), http.StatusOK), &got)
	var later MaintRun
	_ = json.Unmarshal(call(http.MethodPost, "/runs", "admin-token", `{"kind":"pg.analyze","target":{"schema":"public","table":"orders"},"when":"window"}`,
		http.StatusAccepted), &later)
	call(http.MethodDelete, "/plans/"+plan.ID, "admin-token", ``, http.StatusNoContent)
	a.TickMaintPlans(ctx, time.Now().UTC())
	if r, _ := s.MaintRun(ctx, later.ID); r.State != "skipped" || !strings.Contains(r.Error, "no maintenance plan") {
		t.Fatalf("skipped: %+v", r)
	}
	// What the plan ran keeps its record.
	if r, _ := s.MaintRun(ctx, runs[0].ID); r.PlanID != nil || r.RequestedBy != "plan “Nightly upkeep” v1" {
		t.Fatalf("after delete: %+v", r)
	}
}
