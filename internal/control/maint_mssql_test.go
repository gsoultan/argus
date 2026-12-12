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

func TestMSMaintDue(t *testing.T) {
	now := time.Date(2026, 12, 12, 3, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) *time.Time { x := now.Add(-d); return &x }
	base := func() *tunnel.MSMaintSurvey {
		return &tunnel.MSMaintSurvey{Version: "16.0.4135.4", Edition: "Enterprise Edition", Online: true, Resumable: true,
			DatabaseBytes: 20 << 30, LastGoodCheckDB: ago(24 * time.Hour), ErrorLogBytes: 1 << 20, ErrorLogSince: ago(48 * time.Hour)}
	}
	ix := func(name string, pages int64, frag float64) tunnel.MSMaintIndex {
		return tunnel.MSMaintIndex{Schema: "dbo", Table: "orders", Name: name, Pages: pages, Frag: frag}
	}
	cases := []struct {
		name  string
		edit  func(s *tunnel.MSMaintSurvey)
		rules []string
		check func(t *testing.T, d []MaintDue)
	}{
		{name: "a healthy database is due nothing", edit: func(*tunnel.MSMaintSurvey) {}},
		{name: "a secondary is due nothing: maintenance runs on the primary", edit: func(s *tunnel.MSMaintSurvey) {
			s.Secondary, s.LastGoodCheckDB = true, nil
		}},
		{name: "past 30% on Enterprise: an online, resumable rebuild of that one index", edit: func(s *tunnel.MSMaintSurvey) {
			s.Indexes = []tunnel.MSMaintIndex{ix("ix_customer", 50_000, 42)}
		}, rules: []string{"fragmented-index"}, check: func(t *testing.T, d []MaintDue) {
			a := d[0].Action
			if a.Kind != tunnel.MaintMSRebuild || a.Options["resumable"] != "on" || a.Target.Index != "ix_customer" ||
				len(d[0].Also) != 1 || d[0].Also[0].Kind != tunnel.MaintMSReorganize {
				t.Errorf("action %+v also %+v", a, d[0].Also)
			}
		}},
		{name: "on Standard a rebuild locks the table, so reorganize is the fix and offline the choice", edit: func(s *tunnel.MSMaintSurvey) {
			s.Online, s.Resumable, s.Edition = false, false, "Standard Edition"
			s.Indexes = []tunnel.MSMaintIndex{ix("ix_customer", 50_000, 42)}
		}, rules: []string{"fragmented-index"}, check: func(t *testing.T, d []MaintDue) {
			if d[0].Action.Kind != tunnel.MaintMSReorganize || d[0].Also[0].Kind != tunnel.MaintMSRebuildOffline || d[0].Also[0].Weight != tunnel.MaintLocks {
				t.Errorf("%+v %+v", d[0].Action, d[0].Also)
			}
		}},
		{name: "between 5% and 30% it is reorganized", edit: func(s *tunnel.MSMaintSurvey) {
			s.Indexes = []tunnel.MSMaintIndex{ix("ix_customer", 50_000, 12)}
		}, rules: []string{"fragmented-index"}, check: func(t *testing.T, d []MaintDue) {
			if d[0].Action.Kind != tunnel.MaintMSReorganize || d[0].Severity != "low" {
				t.Errorf("%+v", d[0])
			}
		}},
		{name: "a small index's fragmentation costs nothing", edit: func(s *tunnel.MSMaintSurvey) {
			s.Indexes = []tunnel.MSMaintIndex{ix("ix_small", 400, 90)}
		}},
		{name: "a paused rebuild is resumed, not started again", edit: func(s *tunnel.MSMaintSurvey) {
			s.Indexes = []tunnel.MSMaintIndex{ix("ix_customer", 50_000, 42)}
			s.Paused = []tunnel.MSPausedRebuild{{Schema: "dbo", Table: "orders", Index: "ix_customer", Percent: 61, PausedAt: now.Add(-time.Hour)}}
		}, rules: []string{"resumable"}, check: func(t *testing.T, d []MaintDue) {
			if d[0].Action.Kind != tunnel.MaintMSResume || d[0].Also[0].Kind != tunnel.MaintMSAbort {
				t.Errorf("%+v", d[0])
			}
		}},
		{name: "statistics are one item per table", edit: func(s *tunnel.MSMaintSurvey) {
			s.Stats = []tunnel.MSMaintStat{
				{Schema: "dbo", Table: "orders", Name: "ix_customer", Rows: 100_000, Modifications: 60_000},
				{Schema: "dbo", Table: "orders", Name: "PK_orders", Rows: 100_000, Modifications: 30_000},
				{Schema: "dbo", Table: "orders", Name: "_WA_Sys_1", Rows: 100_000, Modifications: 900},
				{Schema: "dbo", Table: "tiny", Name: "PK_tiny", Rows: 100, Modifications: 900}}
		}, rules: []string{"stale-stats"}, check: func(t *testing.T, d []MaintDue) {
			if d[0].Action.Kind != tunnel.MaintMSStats || d[0].Action.Target.Index != "" || d[0].Severity != "medium" ||
				!strings.Contains(strings.Join(d[0].Evidence, " "), "2 of its statistics") {
				t.Errorf("%+v", d[0])
			}
		}},
		{name: "CHECKDB never run is high", edit: func(s *tunnel.MSMaintSurvey) { s.LastGoodCheckDB = nil },
			rules: []string{"checkdb"}, check: func(t *testing.T, d []MaintDue) {
				if d[0].Severity != "high" || d[0].Action.Kind != tunnel.MaintMSCheckDB || d[0].Action.Options != nil {
					t.Errorf("%+v", d[0])
				}
			}},
		{name: "a big database is checked pages only, the full check offered beside", edit: func(s *tunnel.MSMaintSurvey) {
			s.LastGoodCheckDB, s.DatabaseBytes = ago(9*24*time.Hour), 2<<40
		}, rules: []string{"checkdb"}, check: func(t *testing.T, d []MaintDue) {
			if d[0].Severity != "medium" || d[0].Action.Options["physicalOnly"] != "on" || d[0].Also[0].Options != nil {
				t.Errorf("%+v", d[0])
			}
		}},
		{name: "damaged pages come first, and point at the backups", edit: func(s *tunnel.MSMaintSurvey) {
			s.Indexes = []tunnel.MSMaintIndex{ix("ix_customer", 50_000, 12)}
			s.SuspectPages = []tunnel.MSSuspectPage{{File: 1, Page: 4711, Event: "bad checksum", Errors: 2, LastUpdate: now}}
		}, rules: []string{"suspect-pages", "fragmented-index"}, check: func(t *testing.T, d []MaintDue) {
			if !strings.Contains(d[0].Why, "backup") {
				t.Errorf("%+v", d[0])
			}
		}},
		{name: "msdb history and a long error log", edit: func(s *tunnel.MSMaintSurvey) {
			s.BackupHistoryRows, s.HistoryOldest = 300, ago(400*24*time.Hour)
			s.ErrorLogBytes = 300 << 20
		}, rules: []string{"msdb-history", "errorlog"}, check: func(t *testing.T, d []MaintDue) {
			if d[0].Action.Options["days"] != "90" || d[1].Action.Kind != tunnel.MaintMSErrorLog {
				t.Errorf("%+v %+v", d[0].Action, d[1].Action)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := base()
			c.edit(s)
			d := msMaintDue(s, now)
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

func TestMSMaintAlerts(t *testing.T) {
	now := time.Now()
	db := Database{ID: "d1", Name: "sales"}
	old := now.Add(-20 * 24 * time.Hour)
	got := msMaintAlertsFor(db, &tunnel.MSMaintSurvey{LastGoodCheckDB: &old,
		SuspectPages: []tunnel.MSSuspectPage{{File: 1, Page: 9}}}, now)
	if len(got) != 2 || got[0].Subject != "maint-checkdb:d1" || got[1].Severity != "critical" {
		t.Fatalf("%+v", got)
	}
	for _, w := range got {
		if maintAlertSubject("d1", w.Key) != w.Subject {
			t.Errorf("key %s closes %s, raised as %s", w.Key, maintAlertSubject("d1", w.Key), w.Subject)
		}
	}
	fresh := now.Add(-24 * time.Hour)
	if got := msMaintAlertsFor(db, &tunnel.MSMaintSurvey{LastGoodCheckDB: &fresh}, now); len(got) != 0 {
		t.Fatalf("a clean check yesterday: %+v", got)
	}
}

// SQL Server through the API and the scheduler: the panel offers SQL
// Server's kinds; a plan takes SQL Server's rules and refuses Postgres's;
// the survey is stored and read back as SQL Server's Due list; in the
// window a fragmented index is rebuilt resumably with a time limit that
// ends before the window does; a window that closes on it pauses it, and
// the next survey's Due offers to resume it; an offline rebuild, which
// locks the table, waits for approval even on staging.
func TestMaintenanceMSSQL(t *testing.T) {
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
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: tunnel.EngineMSSQL, Host: "127.0.0.1", Port: 1433,
		Name: "sales", Label: "staging"}, admin)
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
	kinds := map[string]bool{}
	for _, k := range v.Kinds {
		kinds[k.Kind] = true
		if tunnel.MaintEngine(k.Kind) != tunnel.EngineMSSQL {
			t.Errorf("a %s database offers %s", db.Engine, k.Kind)
		}
	}
	if !kinds[tunnel.MaintMSRebuild] || !kinds[tunnel.MaintMSCheckDB] {
		t.Fatalf("kinds: %+v", v.Kinds)
	}
	call(http.MethodPost, "/runs", `{"kind":"pg.analyze","target":{"schema":"public","table":"orders"}}`, http.StatusBadRequest)

	// The survey, as the agent sends it, read back as SQL Server's Due.
	f.msSurvey = &tunnel.MSMaintSurvey{Version: "16.0.4135.4", Edition: "Developer Edition", Online: true, Resumable: true,
		DatabaseBytes: 2 << 30, LastGoodCheckDB: new(time.Now().Add(-time.Hour)),
		Indexes: []tunnel.MSMaintIndex{{Schema: "dbo", Table: "orders", Name: "ix_customer", Pages: 80_000, Frag: 47}}}
	if ok, err := s.ClaimMaintSurvey(ctx, db.ID, 0, 0); err != nil || !ok {
		t.Fatal(ok, err)
	}
	a.SurveyMaint(ctx, db)
	v = view()
	if len(v.Due) != 1 || v.Due[0].Rule != "fragmented-index" || v.Due[0].Action.Kind != tunnel.MaintMSRebuild {
		t.Fatalf("due: %+v", v.Due)
	}

	// Plans take SQL Server's rules only.
	now := time.Now().UTC()
	from := (now.Hour()*60 + now.Minute() - 60 + 1440) % 1440
	spec := func(rule string) string {
		return `{"name":"Nightly","enabled":true,"windowDays":[0,1,2,3,4,5,6],"windowStart":` + strconv.Itoa(from) +
			`,"windowLen":180,"work":[{"rule":"` + rule + `"}]}`
	}
	call(http.MethodPost, "/plans", spec("dead-rows"), http.StatusBadRequest)
	call(http.MethodPost, "/plans", spec("fragmented-index"), http.StatusCreated)

	// In the window: the rebuild, resumable, limited to end before the
	// window does.
	f.mu.Lock()
	f.hold, f.busy = true, make(chan struct{})
	busy := f.busy
	f.mu.Unlock()
	a.TickMaintPlans(ctx, time.Now().UTC())
	<-busy
	f.mu.Lock()
	ran, opts := f.ran[len(f.ran)-1], f.options[len(f.options)-1]
	f.mu.Unlock()
	mins, _ := strconv.Atoi(opts["maxMinutes"])
	if !strings.Contains(ran, "RESUMABLE = ON, MAX_DURATION = ") || mins < 100 || mins > 115 {
		t.Fatalf("ran %q with %v; want a resumable rebuild ending about 5 minutes before the window does", ran, opts)
	}
	runs, _ := s.MaintRuns(ctx, db.ID, nil, 5)
	held := runs[0]

	// The window closes on it: paused, not lost.
	a.TickMaintPlans(ctx, held.WindowEnd.Add(time.Minute))
	idle()
	r, _ := s.MaintRun(ctx, held.ID)
	if r.State != "cancelled" || r.Stage != "paused" {
		t.Fatalf("closed on: %s at %s (%s)", r.State, r.Stage, r.Error)
	}

	// What locks the table waits for approval, even on staging.
	var off MaintRun
	_ = json.Unmarshal(call(http.MethodPost, "/runs", `{"kind":"ms.rebuild_offline","target":{"schema":"dbo","table":"orders","index":"ix_customer"}}`,
		http.StatusAccepted), &off)
	if off.State != "waiting" || off.Weight != tunnel.MaintLocks {
		t.Fatalf("offline rebuild: %+v", off)
	}
}
