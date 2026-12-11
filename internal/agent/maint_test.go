//go:build !windows

package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus"
)

const maintTestRun = "0f8b2c1e-3a4d-4e5f-8a9b-0c1d2e3f4a5b"

func TestIsConcurrentCopy(t *testing.T) {
	for name, want := range map[string]bool{
		"public.orders_customer_idx_ccnew":    true,
		"public.orders_customer_idx_ccnew1":   true,
		`app."Orders_idx_ccold"`:              true,
		"public.orders_customer_idx":          false,
		"public.ccnew_but_not_at_the_end_idx": false,
	} {
		if got := isConcurrentCopy(name); got != want {
			t.Errorf("isConcurrentCopy(%q) = %v", name, got)
		}
	}
}

func TestReadMaintProgress(t *testing.T) {
	b := func(s ...string) [][]byte {
		out := make([][]byte, 19)
		for i, v := range s {
			if v != "\x00" {
				out[i] = []byte(v)
			}
		}
		return out
	}
	nul := "\x00"
	// A vacuum scanning the heap: blocks scanned of the total.
	p := readMaintProgress(b("4821", "", "", "scanning heap", "1000", "620", "0", "public.order_items",
		nul, "0", "0", "0", "0", "0", "0", nul, "0", "0", ""))
	if p.PID != 4821 || p.Phase != "scanning heap" || p.Done != 620 || p.Total != 1000 || p.Unit != "blocks" || p.Table != "public.order_items" {
		t.Fatalf("vacuum: %+v", p)
	}
	// A concurrent rebuild waiting for older transactions says how many.
	p = readMaintProgress(b("17", "Lock", "virtualxid", nul, "0", "0", "0", "",
		"waiting for old snapshots", "0", "0", "0", "0", "3", "1", nul, "0", "0", ""))
	if p.Phase != "waiting for old snapshots" || p.Waiting != "2 of 3 older transactions still to finish" {
		t.Fatalf("rebuild waiting: %+v", p)
	}
	// Loading tuples counts tuples, not blocks.
	p = readMaintProgress(b("17", "", "", nul, "0", "0", "0", "",
		"building index: loading tuples in tree", "0", "0", "800", "400", "0", "0", nul, "0", "0", ""))
	if p.Unit != "tuples" || p.Done != 400 || p.Total != 800 {
		t.Fatalf("rebuild loading: %+v", p)
	}
	// ANALYZE after VACUUM shows in the analyze view.
	p = readMaintProgress(b("9", "", "", nul, "0", "0", "0", "",
		nul, "0", "0", "0", "0", "0", "0", "acquiring sample rows", "50", "10", "public.payments"))
	if p.Phase != "analyzing: acquiring sample rows" || p.Done != 10 || p.Table != "public.payments" {
		t.Fatalf("analyze: %+v", p)
	}
	// Running, with no view that says how far: still a phase, never empty.
	p = readMaintProgress(b("9", "Lock", "relation", nul, "0", "0", "0", "", nul, "0", "0", "0", "0", "0", "0", nul, "0", "0", ""))
	if p.Phase != "running" || p.Waiting != "a lock (relation)" {
		t.Fatalf("plain: %+v", p)
	}
}

func TestMaintRoomRefusesARebuildThatWouldFillTheDisk(t *testing.T) {
	old := diskSpace
	t.Cleanup(func() { diskSpace = old })
	diskSpace = func(string) (int64, int64) { return 5 << 30, 100 << 30 }
	// A 4 GB index on a disk with 5 GB free and a 10 GB reserve: refused.
	if why := maintRoom(maintSize{Bytes: 4 << 30, DataDir: "/var/lib/postgresql"}, 0); !strings.Contains(why, "rebuilding needs") {
		t.Fatalf("a rebuild that would fill the disk was let through: %q", why)
	}
	// A small one fits.
	if why := maintRoom(maintSize{Bytes: 1 << 20, DataDir: "/var/lib/postgresql"}, 1<<30); why != "" {
		t.Fatalf("a small rebuild was refused: %s", why)
	}
	// A disk that cannot be measured is left to Postgres.
	diskSpace = func(string) (int64, int64) { return 0, 0 }
	if why := maintRoom(maintSize{Bytes: 4 << 30, DataDir: "/x"}, 0); why != "" {
		t.Fatalf("an unmeasured disk was refused: %s", why)
	}
}

func mustConn(t *testing.T, dsn string) *caduceus.Conn {
	t.Helper()
	c, err := pgConnect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(context.Background()) })
	return c
}

func maintGrant(host string, port int, dbname, kind string, target tunnel.MaintTarget) tunnel.Grant {
	g := backupGrant(tunnel.BackupJobMaint, host, port, dbname)
	g.Backup.Maint = &tunnel.GrantMaint{RunID: maintTestRun, Kind: kind, Target: target, MinFreeBytes: 1}
	return g
}

func TestMaintVacuumRunsAndMeasures(t *testing.T) {
	dsn, host, port, dbname := pgTest(t)
	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	mustExec(t, dsn, `DROP TABLE IF EXISTS maint_probe; CREATE TABLE maint_probe (id int PRIMARY KEY, note text);
		INSERT INTO maint_probe SELECT g, repeat('x', 200) FROM generate_series(1, 20000) g;
		DELETE FROM maint_probe WHERE id % 2 = 0`)
	h := runJob(t, svc, pub, key, maintGrant(host, port, dbname, tunnel.MaintPGVacuum,
		tunnel.MaintTarget{Schema: "public", Table: "maint_probe"}), nil)
	if !h.answer.OK {
		t.Fatalf("refused: %s", h.answer.Error)
	}
	if !h.result.OK || h.result.Maint == nil {
		t.Fatalf("vacuum failed at %s: %s", h.result.Stage, h.result.Error)
	}
	m := h.result.Maint
	if m.Statement != "VACUUM (ANALYZE) public.maint_probe" || m.BytesBefore <= 0 || m.BytesAfter <= 0 {
		t.Fatalf("result: %+v", m)
	}
	// It did what it says: the dead rows are gone and statistics are fresh.
	if dead := queryOne(t, dsn, `SELECT n_dead_tup FROM pg_stat_user_tables WHERE relname = 'maint_probe'`); dead != "0" {
		t.Fatalf("%s dead rows left after VACUUM", dead)
	}
}

func TestMaintRefusesAMissingTarget(t *testing.T) {
	dsn, host, port, dbname := pgTest(t)
	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	h := runJob(t, svc, pub, key, maintGrant(host, port, dbname, tunnel.MaintPGAnalyze,
		tunnel.MaintTarget{Schema: "public", Table: "no_such_table_here"}), nil)
	if h.result.OK || h.result.Stage != "checking" || !strings.Contains(h.result.Error, "not in this database") {
		t.Fatalf("a missing table was not refused before running: %+v", h.result)
	}
}

// A cancelled concurrent rebuild used to be the trap here: killing the
// helper alone leaves the backend running REINDEX until it finishes, and
// when it is cancelled Postgres leaves an invalid ..._ccnew copy that every
// write keeps up to date. The run must cancel the statement in Postgres,
// say where it was while it waited, and drop the copy it made, and only
// that copy.
func TestMaintCancelledRebuildStopsAndCleansUp(t *testing.T) {
	dsn, host, port, dbname := pgTest(t)
	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	mustExec(t, dsn, `DROP TABLE IF EXISTS maint_rb; CREATE TABLE maint_rb (id int PRIMARY KEY, v int);
		INSERT INTO maint_rb SELECT g, g FROM generate_series(1, 5000) g;
		CREATE INDEX maint_rb_v_idx ON maint_rb (v)`)
	// An invalid index that was there before the run, named like a copy:
	// someone else's, which the clean-up must leave alone.
	if err := pgRun(context.Background(), mustConn(t, dsn), `CREATE UNIQUE INDEX CONCURRENTLY maint_rb_v_idx_ccnew9 ON maint_rb ((v % 10))`); err == nil {
		t.Fatal("the duplicate unique index was built")
	}

	// An open snapshot: REINDEX CONCURRENTLY waits for it before it can
	// finish, which holds the run still long enough to watch and cancel.
	ctx := context.Background()
	holder, err := pgConnect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close(ctx)
	if err := pgRun(ctx, holder, `BEGIN ISOLATION LEVEL REPEATABLE READ; SELECT count(*) FROM maint_rb`); err != nil {
		t.Fatal(err)
	}

	h := runJob(t, svc, pub, key, maintGrant(host, port, dbname, tunnel.MaintPGReindex,
		tunnel.MaintTarget{Schema: "public", Table: "maint_rb", Index: "maint_rb_v_idx"}), func(h *backupHarness) {
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			if queryOne(t, dsn, `SELECT count(*) FROM pg_stat_progress_create_index c JOIN pg_stat_activity a USING (pid)
				WHERE a.application_name = '`+tunnel.MaintRunTag(maintTestRun)+`' AND c.phase LIKE 'waiting%'`) == "1" {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		// Long enough for a progress sample to be taken while it waits.
		time.Sleep(maintSample + 2*time.Second)
		_ = tunnel.WriteFrame(h.stream, tunnel.FrameBackupRequest, tunnel.EncodeBackupMessage(tunnel.BackupRequest{Op: "cancel"}))
		// The clean-up's concurrent drop waits for the snapshot too; it
		// ends a moment after the cancel, as a real one eventually does.
		time.Sleep(time.Second)
		_ = pgRun(ctx, holder, `COMMIT`)
	})
	if h.result.OK || h.result.Maint == nil || !h.result.Maint.Cancelled {
		t.Fatalf("the rebuild was not reported cancelled: %+v", h.result)
	}
	sawWait := false
	for _, p := range h.progress {
		if p.Maint != nil && strings.HasPrefix(p.Maint.Phase, "waiting") && p.Maint.PID > 0 {
			sawWait = true
		}
	}
	if !sawWait {
		t.Fatalf("no progress said the rebuild was waiting: %+v", h.progress)
	}
	// Stopped in Postgres, not just in the agent.
	if n := queryOne(t, dsn, `SELECT count(*) FROM pg_stat_activity WHERE application_name = '`+tunnel.MaintRunTag(maintTestRun)+`'`); n != "0" {
		t.Fatalf("the REINDEX is still running in Postgres after the cancel (%s backends)", n)
	}
	// Its copy is gone, and the original is still there and valid.
	if len(h.result.Maint.CleanedUp) != 1 || !strings.HasSuffix(h.result.Maint.CleanedUp[0], "_ccnew") {
		t.Fatalf("cleaned up %v; want the one _ccnew copy", h.result.Maint.CleanedUp)
	}
	if left := queryOne(t, dsn, `SELECT string_agg(c.relname, ',') FROM pg_index x JOIN pg_class c ON c.oid = x.indexrelid
		WHERE c.relname LIKE 'maint_rb%' AND NOT x.indisvalid`); left != "maint_rb_v_idx_ccnew9" {
		t.Fatalf("invalid indexes left on the table: %q; want only the one that was there before", left)
	}
	if ok := queryOne(t, dsn, `SELECT x.indisvalid FROM pg_index x JOIN pg_class c ON c.oid = x.indexrelid WHERE c.relname = 'maint_rb_v_idx'`); ok != "t" {
		t.Fatalf("the original index is not valid any more: %q", ok)
	}
}

func TestMaintErrorExplainsALockTimeout(t *testing.T) {
	if got := maintError("canceling statement due to lock timeout"); !strings.Contains(got, "lock limit") {
		t.Fatalf("a lock timeout is not explained: %s", got)
	}
}
