//go:build !windows

package agent

import (
	"bufio"
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// A table of contents as pg_restore --list --verbose prints it, cut down
// from a dump of schema app with orders picked, its trigger function touch,
// and add; unused is in the schema but not picked.
const testTOC = `;
; Archive created at 2026-12-22 16:00:00 UTC
;
3426; 0 0 ENCODING - ENCODING
6; 2615 1113598 SCHEMA - app postgres
226; 1255 1113633 FUNCTION app add(integer, integer) postgres
;	depends on: 6
225; 1255 1113631 FUNCTION app touch() postgres
;	depends on: 6
227; 1255 1113634 FUNCTION app unused(text) postgres
;	depends on: 6
3430; 0 0 COMMENT app FUNCTION unused(t text) postgres
;	depends on: 227
220; 1259 1113610 TABLE app orders postgres
;	depends on: 6
219; 1259 1113609 SEQUENCE app orders_id_seq postgres
;	depends on: 6 220
3423; 0 1113610 TABLE DATA app orders postgres
;	depends on: 220
3275; 2620 1113632 TRIGGER app orders t postgres
;	depends on: 220 225
3274; 2606 1113617 FK CONSTRAINT app orders orders_customer_id_fkey postgres
;	depends on: 220 6
`

func TestKeepListLeavesOutWhatWasNotPicked(t *testing.T) {
	sel := &tunnel.BackupSelection{
		Tables:    []tunnel.BackupObject{{Schema: "app", Name: "orders"}},
		Functions: []tunnel.BackupObject{{Schema: "app", Name: "add(integer,integer)"}},
	}
	plan := selectionPlan{Schemas: []string{"app"},
		DropFKs: []tunnel.BackupObject{{Schema: "app", Name: "orders orders_customer_id_fkey"}}}
	keep, err := keepList([]byte(testTOC), sel, plan)
	if err != nil {
		t.Fatal(err)
	}
	// unused and its comment are not picked and nothing needs them; touch
	// was not picked but the trigger on orders needs it, so it stays. The
	// foreign key points at a table not in the backup.
	want := []int{3426, 6, 226, 225, 220, 219, 3423, 3275}
	if !slices.Equal(keep, want) {
		t.Fatalf("kept %v, want %v", keep, want)
	}
}

func TestKeepListIsEverythingForWholeSchemas(t *testing.T) {
	keep, err := keepList([]byte(testTOC), &tunnel.BackupSelection{Schemas: []string{"app"}}, selectionPlan{Schemas: []string{"app"}})
	if err != nil || keep != nil {
		t.Fatalf("a whole schema should restore everything: %v %v", keep, err)
	}
}

// A function that was picked but that the archive does not hold (its
// signature written another way) must fail the backup rather than leave
// the function out without a word.
func TestKeepListRefusesAPickedFunctionItCannotFind(t *testing.T) {
	sel := &tunnel.BackupSelection{Functions: []tunnel.BackupObject{{Schema: "app", Name: "add(int4, int4)"}}}
	if _, err := keepList([]byte(testTOC), sel, selectionPlan{Schemas: []string{"app"}}); err == nil {
		t.Fatal("a picked function missing from the archive was not reported")
	}
}

func TestSelectionArgsQuoteNames(t *testing.T) {
	got := selectionArgs([]string{"Sales"}, []tunnel.BackupObject{{Schema: "Sales", Name: `odd"name*`}}, nil)
	want := []string{`--schema="Sales"`, `--exclude-table="Sales"."odd""name*"`}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A selective dump against a real Postgres: what was picked comes back,
// with what it needs, and nothing else.
func TestSelectiveBackupRestoresWhatWasPicked(t *testing.T) {
	dsn, host, port, dbname := backupTest(t)
	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	n := time.Now().UnixNano() % 1000000
	app, rpt, other := fmt.Sprintf("sel_app_%d", n), fmt.Sprintf("Sel Rpt %d", n), fmt.Sprintf("sel_other_%d", n)
	q := func(s string) string { return `"` + s + `"` }
	t.Cleanup(func() {
		mustExec(t, dsn, "DROP SCHEMA IF EXISTS "+q(app)+" CASCADE; DROP SCHEMA IF EXISTS "+q(rpt)+" CASCADE; DROP SCHEMA IF EXISTS "+q(other)+" CASCADE")
	})
	mustExec(t, dsn, strings.NewReplacer("APP", q(app), "RPT", q(rpt), "OTHER", q(other)).Replace(`
		CREATE SCHEMA APP; CREATE SCHEMA RPT; CREATE SCHEMA OTHER;
		CREATE TABLE APP.customers (id serial PRIMARY KEY, name text);
		CREATE TABLE APP.orders (id bigint GENERATED ALWAYS AS IDENTITY,
			customer_id int REFERENCES APP.customers (id), total numeric, at date NOT NULL, PRIMARY KEY (id, at)) PARTITION BY RANGE (at);
		CREATE TABLE APP.orders_2026 PARTITION OF APP.orders FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
		CREATE TABLE APP.logs (id serial PRIMARY KEY, msg text);
		CREATE FUNCTION APP.touch() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RETURN NEW; END$$;
		CREATE TRIGGER t BEFORE INSERT ON APP.orders_2026 FOR EACH ROW EXECUTE FUNCTION APP.touch();
		CREATE FUNCTION APP.add(a integer, b integer) RETURNS integer LANGUAGE sql AS 'SELECT a + b';
		CREATE FUNCTION APP.unused(t text) RETURNS text LANGUAGE sql AS 'SELECT t';
		COMMENT ON FUNCTION APP.unused(text) IS 'not picked';
		CREATE VIEW APP.recent AS SELECT * FROM APP.logs;
		CREATE TABLE RPT."Daily" (d date, n int);
		CREATE FUNCTION RPT.total() RETURNS bigint LANGUAGE sql AS 'SELECT 7';
		CREATE TABLE OTHER.t (x int);
		INSERT INTO APP.customers (name) VALUES ('a'), ('b');
		INSERT INTO APP.orders (customer_id, total, at) VALUES (1, 10, '2026-05-01'), (2, 20, '2026-06-01');
		INSERT INTO APP.logs (msg) VALUES ('left out');
		INSERT INTO RPT."Daily" VALUES ('2026-05-01', 3);
		INSERT INTO OTHER.t VALUES (1);`))

	objs := runJob(t, svc, pub, key, backupGrant(tunnel.BackupJobObjects, host, port, dbname), nil)
	if !objs.answer.OK || !objs.result.OK || objs.result.Objects == nil {
		t.Fatalf("objects: %s %s", objs.answer.Error, objs.result.Error)
	}
	o := objs.result.Objects
	if !slices.Contains(o.Schemas, rpt) || !slices.Contains(o.Functions, tunnel.BackupObject{Schema: app, Name: "add(integer, integer)"}) ||
		!slices.Contains(o.Tables, tunnel.BackupObject{Schema: app, Name: "orders"}) ||
		slices.Contains(o.Tables, tunnel.BackupObject{Schema: app, Name: "orders_2026"}) {
		t.Fatalf("the listing is not what the database holds: %+v", o)
	}

	priv, _ := tunnel.DeriveBackupKey(testSecret, "default")
	g := backupGrant(tunnel.BackupJobDump, host, port, dbname)
	g.Backup.Destination = tunnel.BackupDestBoth
	g.Backup.PublicKey = tunnel.EncodeBackupPublicKey(priv.PublicKey())
	g.Backup.Selection = &tunnel.BackupSelection{
		Schemas:   []string{rpt},
		Tables:    []tunnel.BackupObject{{Schema: app, Name: "orders"}},
		Functions: []tunnel.BackupObject{{Schema: app, Name: "add(integer, integer)"}},
	}
	h := runJob(t, svc, pub, key, g, nil)
	if !h.answer.OK || !h.result.OK {
		t.Fatalf("dump: %s %s at %s", h.answer.Error, h.result.Error, h.result.Stage)
	}
	if !h.result.Selected || len(h.result.Keep) == 0 {
		t.Fatalf("the dump did not report its selection: %+v", h.result)
	}
	if !strings.Contains(h.result.Note, "orders_customer_id_fkey") {
		t.Fatalf("the note does not name the foreign key left out: %q", h.result.Note)
	}

	hdr, _, _ := tunnel.ReadDumpHeader(bufio.NewReader(bytes.NewReader(h.data.Bytes())))
	dk, err := tunnel.UnwrapBackupKey(priv, hdr)
	if err != nil {
		t.Fatal(err)
	}
	newName := fmt.Sprintf("%s_sel_%d", dbname, n)
	t.Cleanup(func() { mustExec(t, withDB(dsn, "postgres"), "DROP DATABASE IF EXISTS "+newName) })
	rg := restoreGrant(g, h.data.Bytes(), dk, tunnel.GrantRestore{Mode: tunnel.RestoreNew, NewName: newName, Source: "local"})
	rg.Backup.Keep = h.result.Keep
	r := runJob(t, svc, pub, key, rg, nil)
	if !r.answer.OK || !r.result.OK {
		t.Fatalf("restore: %s %s", r.answer.Error, r.result.Error)
	}
	if r.result.Warnings != 0 {
		t.Fatalf("the restore had %d warnings: %+v", r.result.Warnings, r.progress)
	}
	to := withDB(dsn, newName)
	for sql, want := range map[string]string{
		`SELECT count(*) FROM ` + q(app) + `.orders`:                                     "2",
		`SELECT n FROM ` + q(rpt) + `."Daily"`:                                           "3",
		`SELECT ` + q(app) + `.add(2, 3)`:                                                "5",
		`SELECT ` + q(rpt) + `.total()`:                                                  "7",
		`SELECT count(*) FROM pg_class WHERE relname = 'orders_2026'`:                    "1",
		`SELECT count(*) FROM pg_proc WHERE proname = 'touch'`:                           "1",
		`SELECT count(*) FROM pg_proc WHERE proname = 'unused'`:                          "0",
		`SELECT count(*) FROM pg_class WHERE relname IN ('customers', 'logs', 'recent')`: "0",
		`SELECT count(*) FROM pg_namespace WHERE nspname = '` + other + `'`:              "0",
	} {
		if got := queryOne(t, to, sql); got != want {
			t.Errorf("%s: got %q, want %q", sql, got, want)
		}
	}
	// The orders keep counting from where they were.
	mustExec(t, to, `INSERT INTO `+q(app)+`.orders (total, at) VALUES (1, '2026-07-01')`)
}

// A selection that names something the database does not have fails the
// backup, saying what.
func TestSelectiveBackupRefusesWhatIsNotThere(t *testing.T) {
	dsn, host, port, dbname := backupTest(t)
	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	priv, _ := tunnel.DeriveBackupKey(testSecret, "default")
	g := backupGrant(tunnel.BackupJobDump, host, port, dbname)
	g.Backup.Destination = tunnel.BackupDestServer
	g.Backup.PublicKey = tunnel.EncodeBackupPublicKey(priv.PublicKey())
	g.Backup.Selection = &tunnel.BackupSelection{Tables: []tunnel.BackupObject{{Schema: "public", Name: "no_such_table_here"}}}
	h := runJob(t, svc, pub, key, g, nil)
	if h.result.OK || h.result.Stage != "selection" || !strings.Contains(h.result.Error, "public.no_such_table_here") {
		t.Fatalf("got %+v", h.result)
	}
}

func TestSelectionArgsLeaveOutRows(t *testing.T) {
	got := selectionArgs(nil, []tunnel.BackupObject{{Schema: "app", Name: "logs"}}, []tunnel.BackupObject{{Schema: "app", Name: "Cache"}})
	want := []string{`--exclude-table="app"."logs"`, `--exclude-table-data="app"."Cache"`}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// Everything but some tables, against a real Postgres: a table left out
// takes its partitions, its sequence and the views built on it; a table
// kept without rows comes back empty; a foreign key to either is left out
// and named, so the restore has no errors; and a table that was dropped
// since is named, not refused.
func TestExceptBackupLeavesOutWhatWasExcluded(t *testing.T) {
	dsn, host, port, dbname := backupTest(t)
	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	n := time.Now().UnixNano() % 1000000
	app := fmt.Sprintf("exc_app_%d", n)
	q := func(s string) string { return `"` + s + `"` }
	t.Cleanup(func() { mustExec(t, dsn, "DROP SCHEMA IF EXISTS "+q(app)+" CASCADE") })
	mustExec(t, dsn, strings.NewReplacer("APP", q(app)).Replace(`
		CREATE SCHEMA APP;
		CREATE TABLE APP.customers (id serial PRIMARY KEY, name text);
		CREATE TABLE APP.events (id serial PRIMARY KEY, customer_id int REFERENCES APP.customers (id), at date NOT NULL);
		CREATE TABLE APP.audit (id bigint, at date NOT NULL) PARTITION BY RANGE (at);
		CREATE TABLE APP.audit_2026 PARTITION OF APP.audit FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
		CREATE VIEW APP.recent_audit AS SELECT * FROM APP.audit;
		CREATE VIEW APP.recent_audit_2 AS SELECT * FROM APP.recent_audit;
		CREATE TABLE APP."Session Cache" (id serial PRIMARY KEY, customer_id int REFERENCES APP.customers (id), v text);
		CREATE TABLE APP.notes (id serial PRIMARY KEY, session_id int REFERENCES APP."Session Cache" (id), body text);
		INSERT INTO APP.customers (name) VALUES ('a'), ('b');
		INSERT INTO APP.events (customer_id, at) VALUES (1, '2026-05-01');
		INSERT INTO APP.audit VALUES (1, '2026-05-01'), (2, '2026-06-01');
		INSERT INTO APP."Session Cache" (customer_id, v) VALUES (1, 'x'), (2, 'y');
		INSERT INTO APP.notes (session_id, body) VALUES (1, 'kept');`))

	priv, _ := tunnel.DeriveBackupKey(testSecret, "default")
	g := backupGrant(tunnel.BackupJobDump, host, port, dbname)
	g.Backup.Destination = tunnel.BackupDestBoth
	g.Backup.PublicKey = tunnel.EncodeBackupPublicKey(priv.PublicKey())
	g.Backup.Selection = &tunnel.BackupSelection{
		ExcludeTables: []tunnel.BackupObject{{Schema: app, Name: "audit"}, {Schema: app, Name: "dropped_long_ago"}},
		ExcludeData:   []tunnel.BackupObject{{Schema: app, Name: "Session Cache"}},
	}
	h := runJob(t, svc, pub, key, g, nil)
	if !h.answer.OK || !h.result.OK {
		t.Fatalf("dump: %s %s at %s", h.answer.Error, h.result.Error, h.result.Stage)
	}
	if !h.result.Selected {
		t.Fatalf("the dump did not report its selection: %+v", h.result)
	}
	for _, want := range []string{"notes_session_id_fkey", "recent_audit", "recent_audit_2", "dropped_long_ago"} {
		if !strings.Contains(h.result.Note, want) {
			t.Errorf("the note does not name %s: %q", want, h.result.Note)
		}
	}

	hdr, _, _ := tunnel.ReadDumpHeader(bufio.NewReader(bytes.NewReader(h.data.Bytes())))
	dk, err := tunnel.UnwrapBackupKey(priv, hdr)
	if err != nil {
		t.Fatal(err)
	}
	newName := fmt.Sprintf("%s_exc_%d", dbname, n)
	t.Cleanup(func() { mustExec(t, withDB(dsn, "postgres"), "DROP DATABASE IF EXISTS "+newName) })
	rg := restoreGrant(g, h.data.Bytes(), dk, tunnel.GrantRestore{Mode: tunnel.RestoreNew, NewName: newName, Source: "local"})
	rg.Backup.Keep = h.result.Keep
	r := runJob(t, svc, pub, key, rg, nil)
	if !r.answer.OK || !r.result.OK {
		t.Fatalf("restore: %s %s", r.answer.Error, r.result.Error)
	}
	if r.result.Warnings != 0 {
		t.Fatalf("the restore had %d warnings: %+v", r.result.Warnings, r.progress)
	}
	to := withDB(dsn, newName)
	for sql, want := range map[string]string{
		`SELECT count(*) FROM ` + q(app) + `.customers`:                    "2",
		`SELECT count(*) FROM ` + q(app) + `.events`:                       "1",
		`SELECT count(*) FROM ` + q(app) + `.notes`:                        "1",
		`SELECT count(*) FROM ` + q(app) + `."Session Cache"`:              "0",
		`SELECT count(*) FROM pg_class WHERE relname LIKE 'audit%'`:        "0",
		`SELECT count(*) FROM pg_class WHERE relname LIKE 'recent_audit%'`: "0",
		// The foreign key to a kept table survives.
		`SELECT count(*) FROM pg_constraint WHERE conname = 'events_customer_id_fkey'`: "1",
		`SELECT count(*) FROM pg_constraint WHERE conname = 'notes_session_id_fkey'`:   "0",
	} {
		if got := queryOne(t, to, sql); got != want {
			t.Errorf("%s: got %q, want %q", sql, got, want)
		}
	}
	// The emptied table's sequence still works.
	mustExec(t, to, `INSERT INTO `+q(app)+`."Session Cache" (v) VALUES ('z')`)

	// A test restore of it used to be refused outright. With the same
	// restore list it restores with no errors, and expects only the tables
	// the backup holds rows of: the table left out and the one kept without
	// rows are not reported missing.
	scratch := fmt.Sprintf("argus_test_%08x", time.Now().UnixNano()&0xffffffff)
	t.Cleanup(func() { mustExec(t, withDB(dsn, "postgres"), "DROP DATABASE IF EXISTS "+scratch) })
	tg := testGrant(g, h.data.Bytes(), dk, scratch, "local", nil)
	tg.Backup.Keep = h.result.Keep
	tr := runJob(t, svc, pub, key, tg, nil)
	if !tr.answer.OK || !tr.result.OK || tr.result.Test == nil || tr.result.Test.Data == nil {
		t.Fatalf("test restore: %s %s at %s", tr.answer.Error, tr.result.Error, tr.result.Stage)
	}
	res := tr.result.Test
	if res.Warnings != 0 || !res.Dropped {
		t.Fatalf("test restore: %d warnings, dropped %v: %+v", res.Warnings, res.Dropped, res.Steps)
	}
	expected := strings.Join(res.Expected, ",")
	if !strings.Contains(expected, app+".customers") || strings.Contains(expected, "audit") || strings.Contains(expected, "Session Cache") {
		t.Fatalf("expected: %v", res.Expected)
	}
	rows := map[string]int64{}
	for _, tb := range res.Data.Tables {
		rows[tb.Name] = tb.Rows
	}
	if rows[app+".customers"] != 2 || rows[app+".Session Cache"] != 0 {
		t.Fatalf("copy: %v", rows)
	}
	if _, ok := rows[app+".audit_2026"]; ok {
		t.Fatalf("the table left out is in the copy: %v", rows)
	}
}
