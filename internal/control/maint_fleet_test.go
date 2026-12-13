package control

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

func TestPlanWindows(t *testing.T) {
	// Monday 14 December 2026.
	mon := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	every := []int{0, 1, 2, 3, 4, 5, 6}
	plan := func(days []int, start, length int) MaintPlan {
		return MaintPlan{ID: "p", MaintPlanSpec: MaintPlanSpec{Name: "Nightly", Enabled: true, WindowDays: days,
			WindowStart: start, WindowLen: length, Work: []MaintPlanWork{{Rule: "stale-stats"}}}}
	}
	at := func(day, h, m int) time.Time { return mon.AddDate(0, 0, day).Add(time.Duration(h*60+m) * time.Minute) }
	cases := []struct {
		name   string
		plan   MaintPlan
		from   time.Time
		offset int
		want   []time.Time
	}{
		{"every night, from after one", plan(every, 180, 60), at(0, 4, 0), 0,
			[]time.Time{at(1, 3, 0), at(2, 3, 0), at(3, 3, 0), at(4, 3, 0), at(5, 3, 0), at(6, 3, 0), at(7, 3, 0)}},
		// The one open at from is on the week, from when it opened; it used
		// to be dropped, and the week then showed nothing running now.
		{"every night, from inside one", plan(every, 180, 60), at(0, 3, 30), 0,
			[]time.Time{at(0, 3, 0), at(1, 3, 0), at(2, 3, 0), at(3, 3, 0), at(4, 3, 0), at(5, 3, 0), at(6, 3, 0), at(7, 3, 0)}},
		{"Mondays only", plan([]int{1}, 180, 60), at(0, 4, 0), 0, []time.Time{at(7, 3, 0)}},
		// 03:00 on a server an hour ahead of UTC is 02:00 UTC.
		{"a server an hour ahead", plan([]int{2}, 180, 60), at(0, 4, 0), 60, []time.Time{at(1, 2, 0)}},
		// A window across midnight, open at from, is listed from the evening
		// it opened; the next Sunday's opens before the week ends.
		{"across midnight", plan([]int{0}, 23*60, 180), at(0, 1, 0), 0, []time.Time{at(-1, 23, 0), at(6, 23, 0)}},
		{"none in the week", plan(nil, 180, 60), at(0, 4, 0), 0, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := planWindows(c.plan, c.from, c.from.Add(7*24*time.Hour), c.offset)
			if len(got) != len(c.want) {
				t.Fatalf("%d windows %+v, want %d", len(got), got, len(c.want))
			}
			for i, w := range got {
				if !w.Start.Equal(c.want[i]) || w.End.Sub(w.Start) != time.Duration(c.plan.WindowLen)*time.Minute {
					t.Errorf("window %d: %s to %s, want from %s", i, w.Start, w.End, c.want[i])
				}
				if w.PlanID != "p" || w.Plan != "Nightly" || !slices.Equal(w.Work, []string{"stale-stats"}) {
					t.Errorf("window %d: %+v", i, w)
				}
			}
		})
	}
}

func TestMaintFleet(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	asset, _ := enrolledAsset(t, s, h)
	mk := func(d Database) Database {
		t.Helper()
		d.AssetID = asset.ID
		db, err := s.CreateDatabase(ctx, d, admin)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	pg := mk(Database{Engine: tunnel.EnginePostgres, Host: "127.0.0.1", Port: 5432, Name: "orders", AdminUser: "postgres", Label: "production"})
	rd := mk(Database{Engine: tunnel.EngineRedis, Host: "127.0.0.1", Port: 6379, Name: "0", Label: "staging", ConfigPath: "/etc/redis/redis.conf"})
	// RabbitMQ has no maintenance, so it is not on the page.
	mq := mk(Database{Engine: tunnel.EngineRabbitMQ, Host: "127.0.0.1", Port: 15672, Name: "/", AdminUser: "admin", Label: "staging"})

	// Redis's survey says its memory is fragmented.
	const mib = 1 << 20
	if ok, err := s.ClaimMaintSurvey(ctx, rd.ID, 0, 0); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := s.PutMaintSurvey(ctx, rd.ID, &tunnel.RdMaintSurvey{Version: "7.4.2", Role: "master", Allocator: "jemalloc-5.3.0",
		UsedMemory: 1000 * mib, RSS: 1700 * mib, FragRatio: 1.7, FragBytes: 700 * mib, AllocatorFragRatio: 1.45,
		AllocatorFragBytes: 450 * mib, DefragIgnoreBytes: 100 * mib, DefragLower: 10, AutoRewritePct: 100}, ""); err != nil {
		t.Fatal(err)
	}
	// Postgres has a nightly plan, one turned off and one waiting for
	// approval; only the first has windows.
	night := MaintPlanSpec{Name: "Nightly", Enabled: true, WindowDays: []int{0, 1, 2, 3, 4, 5, 6}, WindowStart: 120, WindowLen: 60,
		Work: []MaintPlanWork{{Rule: "stale-stats"}}}
	if _, err := s.CreateMaintPlan(ctx, pg.ID, night, admin, false); err != nil {
		t.Fatal(err)
	}
	off := night
	off.Name, off.Enabled = "Off", false
	if _, err := s.CreateMaintPlan(ctx, pg.ID, off, admin, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateMaintPlan(ctx, pg.ID, night, admin, true); err != nil {
		t.Fatal(err)
	}
	// One run on each.
	for _, r := range []MaintRun{
		{DatabaseID: pg.ID, Kind: tunnel.MaintPGAnalyze, Statement: "ANALYZE", Weight: tunnel.MaintLight, State: "waiting", RequestedBy: admin},
		{DatabaseID: rd.ID, Kind: tunnel.MaintRDMemoryPurge, Statement: "MEMORY PURGE", Weight: tunnel.MaintLight, State: "waiting", RequestedBy: admin},
	} {
		if _, err := s.CreateMaintRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	read := func(token string) maintFleet {
		t.Helper()
		w := do(t, h, http.MethodGet, "/api/v1/maintenance", token, "")
		if w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		var v maintFleet
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	byID := func(v maintFleet) map[string]maintFleetDB {
		m := map[string]maintFleetDB{}
		for _, d := range v.Databases {
			m[d.ID] = d
		}
		return m
	}

	v := read("admin-token")
	if got := v.To.Sub(v.From); got != 7*24*time.Hour {
		t.Fatalf("the week is %s", got)
	}
	// The store is shared with other tests, so the admin's page has their
	// databases too; these are the ones that matter.
	dbs := byID(v)
	if _, ok := dbs[mq.ID]; ok {
		t.Fatal("RabbitMQ is on the maintenance page")
	}
	p, r := dbs[pg.ID], dbs[rd.ID]
	if p.Plans != 1 || len(p.Windows) < 7 || len(p.Windows) > 8 || p.Windows[0].Plan != "Nightly" || p.Level != tunnel.LevelDBA {
		t.Fatalf("postgres: %+v", p)
	}
	if len(p.Due) != 0 || p.SurveyedAt != nil {
		t.Fatalf("postgres has no survey: %+v", p)
	}
	if r.Engine != tunnel.EngineRedis || r.SurveyedAt == nil || len(r.Due) == 0 || r.Due[0].Rule != "fragmentation" || len(r.Windows) != 0 {
		t.Fatalf("redis: %+v", r)
	}
	mine := 0
	for _, run := range v.Runs {
		if run.DatabaseID == pg.ID || run.DatabaseID == rd.ID {
			mine++
		}
	}
	if mine != 2 {
		t.Fatalf("runs %+v", v.Runs)
	}

	// An operator reads only what they are assigned: the Redis, and its run.
	op, _ := newAccount(t, s, "operator")
	a.UserTokens["operator-token"] = op
	if v := read("operator-token"); len(v.Databases) != 0 || len(v.Runs) != 0 {
		t.Fatalf("unassigned: %+v", v)
	}
	if err := s.SetDBAssignment(ctx, DBAssignment{DatabaseID: rd.ID, UserEmail: &op, Level: tunnel.LevelRead}, admin); err != nil {
		t.Fatal(err)
	}
	// One they could only ask for is not theirs to read yet.
	if err := s.SetDBAssignment(ctx, DBAssignment{DatabaseID: pg.ID, UserEmail: &op, Level: tunnel.LevelRead, NeedsApproval: true}, admin); err != nil {
		t.Fatal(err)
	}
	v = read("operator-token")
	if len(v.Databases) != 1 || v.Databases[0].ID != rd.ID || v.Databases[0].Level != tunnel.LevelRead {
		t.Fatalf("assigned: %+v", v.Databases)
	}
	if len(v.Runs) != 1 || v.Runs[0].DatabaseID != rd.ID {
		t.Fatalf("assigned runs: %+v", v.Runs)
	}

	if w := do(t, h, http.MethodGet, "/api/v1/maintenance?from=tomorrow", "admin-token", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("a bad from: %d", w.Code)
	}
	if w := do(t, h, http.MethodGet, "/api/v1/maintenance", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("signed out: %d", w.Code)
	}
}
