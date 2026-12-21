//go:build !windows

package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

func createIndexGrant(host string, port int, dbname, table, index string, s tunnel.MaintIndexSpec) tunnel.Grant {
	g := maintGrant(host, port, dbname, tunnel.MaintPGCreateIndex, tunnel.MaintTarget{Schema: "public", Table: table, Index: index})
	g.Backup.Maint.Options = tunnel.MaintIndexOptions(s)
	return g
}

// The reason these kinds exist: an application's table belongs to the
// application's role, and nothing a DBA logs in as may index it. The run
// goes as the server's admin account, so it can, and the index belongs to
// the table's owner, as one the owner made would.
func TestMaintCreatesAnIndexOnATableItsDBACannotIndex(t *testing.T) {
	dsn, host, port, dbname := pgTest(t)
	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	mustExec(t, dsn, `DROP TABLE IF EXISTS maint_app_orders; DROP ROLE IF EXISTS maint_app_owner; CREATE ROLE maint_app_owner;
		CREATE TABLE maint_app_orders (id int PRIMARY KEY, customer int, placed timestamptz, note text);
		INSERT INTO maint_app_orders SELECT g, g % 50, now(), 'n' FROM generate_series(1, 2000) g;
		ALTER TABLE maint_app_orders OWNER TO maint_app_owner`)
	h := runJob(t, svc, pub, key, createIndexGrant(host, port, dbname, "maint_app_orders", "maint_app_orders_customer_placed_idx",
		tunnel.MaintIndexSpec{Columns: []tunnel.MaintIndexColumn{{Name: "customer"}, {Name: "placed", Desc: true}}, Include: []string{"note"}}), nil)
	if !h.answer.OK {
		t.Fatalf("refused: %s", h.answer.Error)
	}
	if !h.result.OK || h.result.Maint == nil {
		t.Fatalf("create failed at %s: %s", h.result.Stage, h.result.Error)
	}
	m := h.result.Maint
	if m.Statement != "CREATE INDEX CONCURRENTLY maint_app_orders_customer_placed_idx ON public.maint_app_orders USING btree (customer, placed DESC) INCLUDE (note)" {
		t.Fatalf("statement: %s", m.Statement)
	}
	if m.BytesBefore != 0 || m.BytesAfter <= 0 {
		t.Fatalf("sizes: %d before, %d after; want 0 and the new index's size", m.BytesBefore, m.BytesAfter)
	}
	got := queryOne(t, dsn, `SELECT x.indisvalid::text || ' ' || pg_get_userbyid(c.relowner) FROM pg_index x
		JOIN pg_class c ON c.oid = x.indexrelid WHERE c.relname = 'maint_app_orders_customer_placed_idx'`)
	if got != "true maint_app_owner" {
		t.Fatalf("the index is %q; want valid and owned by the table's owner", got)
	}

	// The same name again is refused before anything runs.
	again := runJob(t, svc, pub, key, createIndexGrant(host, port, dbname, "maint_app_orders", "maint_app_orders_customer_placed_idx",
		tunnel.MaintIndexSpec{Columns: []tunnel.MaintIndexColumn{{Name: "id"}}}), nil)
	if again.result.OK || !strings.Contains(again.result.Error, "already exists") {
		t.Fatalf("a taken name was not refused: %+v", again.result)
	}

	// And it can be dropped the same way.
	drop := runJob(t, svc, pub, key, maintGrant(host, port, dbname, tunnel.MaintPGDropIndex,
		tunnel.MaintTarget{Schema: "public", Index: "maint_app_orders_customer_placed_idx"}), nil)
	if !drop.result.OK {
		t.Fatalf("drop failed at %s: %s", drop.result.Stage, drop.result.Error)
	}
	if n := queryOne(t, dsn, `SELECT count(*) FROM pg_class WHERE relname = 'maint_app_orders_customer_placed_idx'`); n != "0" {
		t.Fatal("the index is still there after the drop")
	}
	// A primary key's index is the constraint's, and is not dropped from
	// under it.
	pk := runJob(t, svc, pub, key, maintGrant(host, port, dbname, tunnel.MaintPGDropIndex,
		tunnel.MaintTarget{Schema: "public", Index: "maint_app_orders_pkey"}), nil)
	if pk.result.OK || !strings.Contains(pk.result.Error, "backs the constraint maint_app_orders_pkey") {
		t.Fatalf("a primary key's index was not refused: %+v", pk.result)
	}
}

// A concurrent unique build that finds duplicates fails and leaves an
// invalid index under the requested name, which every write then keeps up
// to date. The run drops it, says why it failed in words, and leaves an
// invalid index someone else left alone.
func TestMaintFailedUniqueBuildIsCleanedUp(t *testing.T) {
	dsn, host, port, dbname := pgTest(t)
	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	mustExec(t, dsn, `DROP TABLE IF EXISTS maint_dup; CREATE TABLE maint_dup (id int, email text);
		INSERT INTO maint_dup VALUES (1, 'a'), (2, 'a'), (3, 'b')`)
	// Someone else's failed build: an invalid index the run must leave alone.
	mustExecFails(t, dsn, `CREATE UNIQUE INDEX CONCURRENTLY maint_dup_theirs2 ON maint_dup (email)`)

	h := runJob(t, svc, pub, key, createIndexGrant(host, port, dbname, "maint_dup", "maint_dup_email_key",
		tunnel.MaintIndexSpec{Columns: []tunnel.MaintIndexColumn{{Name: "email"}}, Unique: true}), nil)
	if h.result.OK || h.result.Maint == nil {
		t.Fatalf("a unique build over duplicates succeeded: %+v", h.result)
	}
	if !strings.Contains(h.result.Error, "rows with the same key") {
		t.Fatalf("error does not say why: %s", h.result.Error)
	}
	if c := h.result.Maint.CleanedUp; len(c) != 1 || c[0] != "public.maint_dup_email_key" {
		t.Fatalf("cleaned up %v; want the failed build's own index", c)
	}
	if n := queryOne(t, dsn, `SELECT count(*) FROM pg_class WHERE relname = 'maint_dup_email_key'`); n != "0" {
		t.Fatal("the failed build's invalid index is still there")
	}
	if v := queryOne(t, dsn, `SELECT x.indisvalid FROM pg_index x JOIN pg_class c ON c.oid = x.indexrelid WHERE c.relname = 'maint_dup_theirs2'`); v != "f" {
		t.Fatalf("someone else's invalid index was touched: %q", v)
	}

	// An invalid index already under the name asked for is named, with
	// what to do, before anything runs.
	taken := runJob(t, svc, pub, key, createIndexGrant(host, port, dbname, "maint_dup", "maint_dup_theirs2",
		tunnel.MaintIndexSpec{Columns: []tunnel.MaintIndexColumn{{Name: "id"}}}), nil)
	if taken.result.OK || !strings.Contains(taken.result.Error, "Drop invalid index") {
		t.Fatalf("an invalid index under the name was not explained: %+v", taken.result)
	}
}

func TestMaintRefusesToIndexAPartitionedTableConcurrently(t *testing.T) {
	dsn, host, port, dbname := pgTest(t)
	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	mustExec(t, dsn, `DROP TABLE IF EXISTS maint_parted; CREATE TABLE maint_parted (id int, at date) PARTITION BY RANGE (at)`)
	h := runJob(t, svc, pub, key, createIndexGrant(host, port, dbname, "maint_parted", "maint_parted_id_idx",
		tunnel.MaintIndexSpec{Columns: []tunnel.MaintIndexColumn{{Name: "id"}}}), nil)
	if h.result.OK || !strings.Contains(h.result.Error, "partitioned") {
		t.Fatalf("a partitioned table was not refused: %+v", h.result)
	}
}

// A cancel while the build waits for older transactions stops it in
// Postgres and drops the invalid index it had begun.
func TestMaintCancelledBuildStopsAndCleansUp(t *testing.T) {
	dsn, host, port, dbname := pgTest(t)
	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	mustExec(t, dsn, `DROP TABLE IF EXISTS maint_cb; CREATE TABLE maint_cb (id int PRIMARY KEY, v int);
		INSERT INTO maint_cb SELECT g, g FROM generate_series(1, 5000) g`)
	ctx := context.Background()
	holder, err := pgConnect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close(ctx)
	if err := pgRun(ctx, holder, `BEGIN ISOLATION LEVEL REPEATABLE READ; SELECT count(*) FROM maint_cb`); err != nil {
		t.Fatal(err)
	}
	h := runJob(t, svc, pub, key, createIndexGrant(host, port, dbname, "maint_cb", "maint_cb_v_idx",
		tunnel.MaintIndexSpec{Columns: []tunnel.MaintIndexColumn{{Name: "v"}}}), func(h *backupHarness) {
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			if queryOne(t, dsn, `SELECT count(*) FROM pg_stat_progress_create_index c JOIN pg_stat_activity a USING (pid)
				WHERE a.application_name = '`+tunnel.MaintRunTag(maintTestRun)+`' AND c.phase LIKE 'waiting%'`) == "1" {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		_ = tunnel.WriteFrame(h.stream, tunnel.FrameBackupRequest, tunnel.EncodeBackupMessage(tunnel.BackupRequest{Op: "cancel"}))
		time.Sleep(time.Second)
		_ = pgRun(ctx, holder, `COMMIT`)
	})
	if h.result.OK || h.result.Maint == nil || !h.result.Maint.Cancelled {
		t.Fatalf("the build was not reported cancelled: %+v", h.result)
	}
	if n := queryOne(t, dsn, `SELECT count(*) FROM pg_class WHERE relname = 'maint_cb_v_idx'`); n != "0" {
		t.Fatalf("the cancelled build's index is still there (cleaned %v, error %q)", h.result.Maint.CleanedUp, h.result.Maint.CleanupError)
	}
}
