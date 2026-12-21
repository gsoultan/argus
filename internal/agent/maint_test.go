//go:build !windows

package agent

import (
	"context"
	"slices"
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
	if got := maintError(tunnel.MaintPGVacuumFull, "canceling statement due to lock timeout"); !strings.Contains(got, "lock limit") {
		t.Fatalf("a lock timeout is not explained: %s", got)
	}
}

func TestMaintSurveyReadsWhatTheDueListNeeds(t *testing.T) {
	dsn, host, port, dbname := pgTest(t)
	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	// A table with dead rows and statistics, an invalid index (a unique
	// build that failed on duplicates), and an int column filled by a
	// bigint sequence that is past half of what the column holds.
	mustExec(t, dsn, `DROP TABLE IF EXISTS maint_sv CASCADE; DROP SEQUENCE IF EXISTS maint_sv_seq;
		CREATE TABLE maint_sv (id int, v int) WITH (fillfactor = 80, autovacuum_vacuum_scale_factor = 0.05);
		INSERT INTO maint_sv SELECT g, g % 10 FROM generate_series(1, 20000) g;
		INSERT INTO maint_sv VALUES (1, 1);
		CREATE INDEX maint_sv_v ON maint_sv (v);
		ANALYZE maint_sv;
		DELETE FROM maint_sv WHERE id % 3 = 0;
		CREATE SEQUENCE maint_sv_seq AS bigint OWNED BY maint_sv.id;
		ALTER TABLE maint_sv ALTER COLUMN id SET DEFAULT nextval('maint_sv_seq');
		SELECT setval('maint_sv_seq', 1800000000)`)
	mustExecFails(t, dsn, `CREATE UNIQUE INDEX CONCURRENTLY maint_sv_id ON maint_sv (id)`)

	g := backupGrant(tunnel.BackupJobMaintSurvey, host, port, dbname)
	h := runJob(t, svc, pub, key, g, nil)
	if !h.answer.OK || !h.result.OK || h.result.MaintSurvey == nil {
		t.Fatalf("survey: %+v / %+v", h.answer, h.result)
	}
	s := h.result.MaintSurvey
	if s.VersionNum < 130000 || s.BlockSize != 8192 || s.DatabaseXIDAge <= 0 || s.FreezeMaxAge <= 0 || s.AutovacuumWorkers <= 0 {
		t.Fatalf("head: %+v", s)
	}
	var tb *tunnel.PGMaintTable
	for i := range s.Tables {
		if s.Tables[i].Name == "maint_sv" {
			tb = &s.Tables[i]
		}
	}
	if tb == nil {
		t.Fatalf("maint_sv not in the survey's %d tables", len(s.Tables))
	}
	if tb.Schema != "public" || tb.Dead < 6000 || tb.RowWidth != 8 || tb.FillFactor != 80 || tb.Pages <= 0 || tb.XIDAge <= 0 ||
		tb.LastAnalyze == nil || !slices.Contains(tb.Options, "autovacuum_vacuum_scale_factor=0.05") {
		t.Fatalf("table: %+v", *tb)
	}
	var invalid, plain *tunnel.PGMaintIndex
	for i := range s.Indexes {
		switch s.Indexes[i].Name {
		case "maint_sv_id":
			invalid = &s.Indexes[i]
		case "maint_sv_v":
			plain = &s.Indexes[i]
		}
	}
	if invalid == nil || invalid.Valid || !invalid.Unique || invalid.Table != "maint_sv" {
		t.Fatalf("invalid index: %+v", invalid)
	}
	if plain == nil || !plain.Valid || plain.Method != "btree" || plain.KeyWidth != 4 || plain.FillFactor != 90 || plain.Bytes <= 0 {
		t.Fatalf("plain index: %+v", plain)
	}
	var seq *tunnel.PGMaintSequence
	for i := range s.Sequences {
		if s.Sequences[i].Name == "maint_sv_seq" {
			seq = &s.Sequences[i]
		}
	}
	// The sequence's own limit is 9.2e18; the int column runs out at 2^31.
	if seq == nil || seq.Last != 1800000000 || seq.Max != 2147483647 || seq.Column != "maint_sv.id" || seq.ColumnType != "integer" {
		t.Fatalf("sequence: %+v", seq)
	}
	if s.DataFreeBytes <= 0 {
		t.Fatal("free space on the data directory's disk was not read")
	}
}

// The survey that offers to drop an invalid index may be hours old; by the
// time it runs, a rebuild may have made an index of that name valid, and
// then it must not be dropped.
func TestMaintDropsOnlyAnIndexThatIsStillInvalid(t *testing.T) {
	dsn, host, port, dbname := pgTest(t)
	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	mustExec(t, dsn, `DROP TABLE IF EXISTS maint_di; CREATE TABLE maint_di (id int);
		INSERT INTO maint_di VALUES (1), (1), (2); CREATE INDEX maint_di_ok ON maint_di (id)`)
	mustExecFails(t, dsn, `CREATE UNIQUE INDEX CONCURRENTLY maint_di_bad ON maint_di (id)`)
	valid := runJob(t, svc, pub, key, maintGrant(host, port, dbname, tunnel.MaintPGDropInvalid,
		tunnel.MaintTarget{Schema: "public", Index: "maint_di_ok"}), nil)
	if valid.result.OK || !strings.Contains(valid.result.Error, "is valid now") {
		t.Fatalf("a valid index was not refused: %+v", valid.result)
	}
	bad := runJob(t, svc, pub, key, maintGrant(host, port, dbname, tunnel.MaintPGDropInvalid,
		tunnel.MaintTarget{Schema: "public", Index: "maint_di_bad"}), nil)
	if !bad.result.OK {
		t.Fatalf("drop: %s %s", bad.result.Stage, bad.result.Error)
	}
	if n := queryOne(t, dsn, `SELECT count(*) FROM pg_class WHERE relname IN ('maint_di_ok', 'maint_di_bad')`); n != "1" {
		t.Fatalf("%s of the two indexes left; want only the valid one", n)
	}
}

func TestMaintVacuumFullAndAutovacuumSettings(t *testing.T) {
	dsn, host, port, dbname := pgTest(t)
	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	mustExec(t, dsn, `DROP TABLE IF EXISTS maint_vf; CREATE TABLE maint_vf (id int, note text) WITH (autovacuum_enabled = false);
		INSERT INTO maint_vf SELECT g, repeat('x', 300) FROM generate_series(1, 20000) g;
		DELETE FROM maint_vf WHERE id > 2000`)
	full := runJob(t, svc, pub, key, maintGrant(host, port, dbname, tunnel.MaintPGVacuumFull,
		tunnel.MaintTarget{Schema: "public", Table: "maint_vf"}), nil)
	if !full.result.OK || full.result.Maint == nil {
		t.Fatalf("vacuum full: %s %s", full.result.Stage, full.result.Error)
	}
	// It gave the space back to the disk, which a plain VACUUM does not.
	if m := full.result.Maint; m.BytesAfter*4 > m.BytesBefore {
		t.Fatalf("VACUUM FULL left %d of %d bytes", m.BytesAfter, m.BytesBefore)
	}

	g := maintGrant(host, port, dbname, tunnel.MaintPGAutovacuum, tunnel.MaintTarget{Schema: "public", Table: "maint_vf"})
	g.Backup.Maint.Options = map[string]string{"autovacuum_vacuum_scale_factor": "0.02", "autovacuum_vacuum_threshold": "500"}
	set := runJob(t, svc, pub, key, g, nil)
	if !set.result.OK {
		t.Fatalf("set: %s %s", set.result.Stage, set.result.Error)
	}
	opts := queryOne(t, dsn, `SELECT array_to_string(reloptions, ',') FROM pg_class WHERE relname = 'maint_vf'`)
	if opts != "autovacuum_enabled=false,autovacuum_vacuum_scale_factor=0.02,autovacuum_vacuum_threshold=500" {
		t.Fatalf("options after set: %s", opts)
	}
	// The run says what it changed from, which is the undo: neither was set.
	if b := set.result.Maint.Before; len(b) != 2 || b["autovacuum_vacuum_scale_factor"] != "" || b["autovacuum_vacuum_threshold"] != "" {
		t.Fatalf("before: %v", b)
	}
	// Undo: one reset, one put back as it was.
	// A grant is good once, so the undo is a run of its own.
	g = maintGrant(host, port, dbname, tunnel.MaintPGAutovacuum, tunnel.MaintTarget{Schema: "public", Table: "maint_vf"})
	g.Backup.Maint.Options = map[string]string{"autovacuum_vacuum_scale_factor": "", "autovacuum_vacuum_threshold": "50"}
	undo := runJob(t, svc, pub, key, g, nil)
	if !undo.result.OK {
		t.Fatalf("undo: %s %s", undo.result.Stage, undo.result.Error)
	}
	if b := undo.result.Maint.Before; b["autovacuum_vacuum_scale_factor"] != "0.02" || b["autovacuum_vacuum_threshold"] != "500" {
		t.Fatalf("before the undo: %v", b)
	}
	if opts := queryOne(t, dsn, `SELECT array_to_string(reloptions, ',') FROM pg_class WHERE relname = 'maint_vf'`); opts != "autovacuum_enabled=false,autovacuum_vacuum_threshold=50" {
		t.Fatalf("options after undo: %s", opts)
	}
}

// mustExecFails runs sql that is meant to fail, such as a unique index
// built concurrently over duplicates, which leaves the index invalid.
func mustExecFails(t *testing.T, dsn, sql string) {
	t.Helper()
	if err := pgRun(context.Background(), mustConn(t, dsn), sql); err == nil {
		t.Fatalf("%s: succeeded, and the test needs it to fail", sql)
	}
}
