package control

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Verifying backups and checking live databases for corruption, on the
control plane: how a result is judged and the rows the scheduler and the
console read. The agent side runs against real servers in internal/agent.
*/

// A test restore of an engine whose archive has no table of contents
// (SQL Server) used to fail "Every table is there" with nothing expected;
// it says why it cannot compare instead.
func TestEvaluateTestWithoutATableOfContents(t *testing.T) {
	r := okTest(map[string]int64{"dbo.orders": 10}, nil)
	state, rep, why := evaluateTest(r, nil, nil)
	if state != "passed" || why != "" {
		t.Fatalf("no table of contents: %s (%s)", state, why)
	}
	if checkState(rep, "Every table is there") != "ok" {
		t.Fatalf("checks: %+v", rep.Checks)
	}
	// No indexes counted and nothing invalid: the check is left out rather
	// than claim 0 of 0 is fine.
	r.Test.Data.Indexes = 0
	r.Test.Live = []tunnel.TableRows{{Name: "dbo.orders", Rows: 12}}
	if _, rep, _ := evaluateTest(r, nil, nil); checkState(rep, "Indexes are valid") != "" {
		t.Fatalf("an index check with no indexes: %+v", rep.Checks)
	}
}

func TestEvaluateTestCorruptionCheckOfTheCopy(t *testing.T) {
	r := okTest(map[string]int64{"public.orders": 10}, []string{"public.orders"})
	r.Test.Data.Checker = &tunnel.IntegrityResult{Tool: "pg_amcheck", Checked: 14}
	if state, rep, _ := evaluateTest(r, nil, nil); state != "passed" || checkState(rep, "No corruption") != "ok" {
		t.Fatalf("a clean copy: %s %+v", state, rep.Checks)
	}
	r.Test.Data.Checker.Problems = []string{`btree index "shop.public.orders_pkey": mismatch between parent key and child high key`}
	state, rep, why := evaluateTest(r, nil, nil)
	if state != "failed" || checkState(rep, "No corruption") != "fail" || !strings.Contains(why, "pg_amcheck found 1 problems") {
		t.Fatalf("a corrupt copy: %s (%s)", state, why)
	}
	// The checker could not run: a warning, not a pass and not a failure.
	r.Test.Data.Checker = nil
	r.Test.Steps = append(r.Test.Steps, tunnel.TestStep{Name: "Corruption check", OK: false, Detail: "pg_amcheck is not installed"})
	if state, rep, _ := evaluateTest(r, nil, nil); state != "warned" || checkState(rep, "No corruption") != "warn" {
		t.Fatalf("a checker that did not run: %s %+v", state, rep.Checks)
	}
}

func TestEvaluateTestAgainstTheLiveDatabase(t *testing.T) {
	r := okTest(map[string]int64{"orders": 900_000, "customers": 100}, []string{"orders", "customers"})
	r.Test.Live = []tunnel.TableRows{{Name: "orders", Rows: 950_000}, {Name: "customers", Rows: 120}}
	if state, rep, _ := evaluateTest(r, nil, nil); state != "passed" || checkState(rep, "Against the live database") != "ok" {
		t.Fatalf("close to live: %s %+v", state, rep.Checks)
	}
	// A copy far below the live estimate, and a table the live database has
	// and the copy lacks, are warnings: the backup is older than now.
	r.Test.Live = []tunnel.TableRows{{Name: "orders", Rows: 4_000_000}, {Name: "customers", Rows: 120}, {Name: "invoices", Rows: 5}}
	state, rep, why := evaluateTest(r, nil, nil)
	if state != "warned" || checkState(rep, "Against the live database") != "warn" {
		t.Fatalf("far below live: %s %+v (%s)", state, rep.Checks, why)
	}
	for _, c := range rep.Checks {
		if c.Name == "Against the live database" && (!strings.Contains(c.Value, "orders") || !strings.Contains(c.Value, "invoices")) {
			t.Fatalf("value: %s", c.Value)
		}
	}
}

func TestJudgeVerify(t *testing.T) {
	step := func(name string, ok bool) tunnel.TestStep { return tunnel.TestStep{Name: name, OK: ok, Detail: "d"} }
	rep := func(s ...tunnel.TestStep) TestReport { return TestReport{Steps: s} }
	for _, c := range []struct {
		name      string
		rep       TestReport
		agentRan  bool
		cancelled bool
		want      string
	}{
		{"all good", rep(step("Copy in s3", true), step("Hash", true), step("Readable", true)), true, false, "passed"},
		{"a changed copy", rep(step("Copy in s3", false), step("Readable", true)), true, false, "failed"},
		{"unreadable", rep(step("Hash", true), step("Readable", false)), true, false, "failed"},
		{"agent away, copy fine", rep(step("Copy in s3", true), step("Readable", false)), false, false, "warned"},
		{"agent away, copy changed", rep(step("Copy in s3", false), step("Readable", false)), false, false, "failed"},
		{"agent away, nothing else", rep(step("Readable", false)), false, false, "skipped"},
		{"cancelled", rep(step("Copy in s3", true)), true, true, "skipped"},
		{"nothing ran", rep(), true, false, "failed"},
	} {
		if got, _ := judgeVerify(c.rep, c.agentRan, c.cancelled); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestVerifyRowsAndCorruptionChecks(t *testing.T) {
	_, s, _, db, admin := dbFixture(t)
	ctx := context.Background()
	now := time.Now()
	var ids []string
	for i := 0; i < 3; i++ {
		ids = append(ids, finishedBackup(t, s, db.ID, admin, now.Add(-time.Duration(i)*24*time.Hour), false).ID)
	}

	// Never verified: every kept backup, oldest first.
	todo, err := s.BackupsToVerify(ctx, db.ID, now.Add(-7*24*time.Hour), 10)
	if err != nil || len(todo) != 3 || todo[0].ID != ids[2] {
		t.Fatalf("to verify: %+v %v", todo, err)
	}
	// A verify runs beside a test restore: they are different kinds.
	tr, err := s.StartBackupTest(ctx, db.ID, ids[0], admin, "argus_test_0000abcd")
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.StartBackupVerify(ctx, db.ID, ids[2], admin)
	if err != nil || v.Kind != "verify" || !v.ScratchDropped {
		t.Fatalf("verify beside a test: %+v %v", v, err)
	}
	if _, err := s.StartBackupVerify(ctx, db.ID, ids[1], admin); err != ErrVerifyRunning {
		t.Fatalf("a second verify started: %v", err)
	}
	if _, err := s.StartBackupVerify(ctx, db.ID, "not-a-uuid", admin); err != ErrBackupNotFound {
		t.Fatalf("a verify of nothing: %v", err)
	}
	// A running verify does not make the server busy for backups, and is
	// not a test running on it.
	if running, _ := s.RunningTestsOnHost(ctx, db.AssetID); len(running) != 1 || running[0].ID != tr.ID {
		t.Fatalf("running on host: %+v", running)
	}
	v.State, v.Report = "passed", TestReport{Steps: []tunnel.TestStep{{Name: "Hash", OK: true}}}
	if _, err := s.FinishBackupTest(ctx, v); err != nil {
		t.Fatal(err)
	}
	// A passed verify is not a passed test restore: no last known good.
	if good, err := s.LastGoodTest(ctx, db.ID); err != nil || good != nil {
		t.Fatalf("a verify became the last known good: %+v %v", good, err)
	}
	// Nor does it count as tested.
	tr.State, tr.ScratchDropped = "failed", true
	if _, err := s.FinishBackupTest(ctx, tr); err != nil {
		t.Fatal(err)
	}
	if b, _ := s.UntestedBackup(ctx, db.ID); b.ID != ids[1] {
		t.Fatalf("untested: %s, want %s (the verified one is still untested)", b.ID, ids[1])
	}
	todo, _ = s.BackupsToVerify(ctx, db.ID, now.Add(-7*24*time.Hour), 10)
	if len(todo) != 2 || containsBackup(todo, ids[2]) {
		t.Fatalf("to verify after one: %+v", todo)
	}

	// Corruption checks: one at a time, progress, a finish that keeps what
	// the checker said, and a stale one failed.
	c, err := s.StartIntegrityCheck(ctx, db.ID, admin)
	if err != nil || c.State != "running" {
		t.Fatalf("start: %+v %v", c, err)
	}
	if _, err := s.StartIntegrityCheck(ctx, db.ID, admin); err != ErrIntegrityRunning {
		t.Fatalf("a second check started: %v", err)
	}
	if err := s.IntegrityProgress(ctx, c.ID, "checking", "public.orders"); err != nil {
		t.Fatal(err)
	}
	c.State, c.Tool, c.What, c.Checked, c.MS = "failed", "pg_amcheck", "relations", 14, 4200
	c.Problems = []string{`heap table "shop.public.orders", block 12: xmin precedes freeze threshold`}
	c, err = s.FinishIntegrityCheck(ctx, c)
	if err != nil || c.State != "failed" || len(c.Problems) != 1 || c.Skipped == nil || c.FinishedAt == nil {
		t.Fatalf("finish: %+v %v", c, err)
	}
	c2, _ := s.StartIntegrityCheck(ctx, db.ID, "schedule:"+db.ID)
	if _, err := s.db(ctx).Exec(ctx, `UPDATE database_integrity_checks SET reported_at = now() - interval '2 hours' WHERE id = $1::uuid`, c2.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := s.FailStaleIntegrity(ctx, time.Hour); err != nil || n != 1 {
		t.Fatalf("stale: %d %v", n, err)
	}
	list, err := s.IntegrityChecks(ctx, db.ID, 10)
	if err != nil || len(list) != 2 || list[0].ID != c2.ID || list[0].State != "failed" || list[1].Problems[0] != c.Problems[0] {
		t.Fatalf("list: %+v %v", list, err)
	}
	if got, err := s.IntegrityCheckByID(ctx, c.ID); err != nil || got.Checked != 14 {
		t.Fatalf("by id: %+v %v", got, err)
	}
}

func TestScheduleKeepsVerifyAndCorruptionCheck(t *testing.T) {
	_, s, _, db, admin := dbFixture(t)
	ctx := context.Background()
	got, err := s.BackupSchedule(ctx, db.ID)
	if err != nil || !got.VerifyAll || got.Integrity {
		t.Fatalf("defaults: verifyAll %v integrity %v %v", got.VerifyAll, got.Integrity, err)
	}
	in := DefaultBackupSchedule(db.ID)
	in.Enabled, in.TestEvery, in.VerifyAll, in.Integrity = true, "weekly", false, true
	if _, err := s.SetBackupSchedule(ctx, in, admin); err != nil {
		t.Fatal(err)
	}
	got, _ = s.BackupSchedule(ctx, db.ID)
	if got.VerifyAll || !got.Integrity {
		t.Fatalf("round trip: verifyAll %v integrity %v", got.VerifyAll, got.Integrity)
	}
}
