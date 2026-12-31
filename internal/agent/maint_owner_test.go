//go:build !windows

package agent

import (
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

func asOwnerGrant(t *testing.T, host string, port int, dbname, schema, sql string) tunnel.Grant {
	t.Helper()
	s, err := tunnel.ParseOwnerStatement(sql)
	if err != nil {
		t.Fatalf("%q: %v", sql, err)
	}
	g := maintGrant(host, port, dbname, tunnel.MaintPGAsOwner, s.OwnerTarget(schema))
	g.Backup.Maint.Options = map[string]string{tunnel.MaintOwnerSQL: sql}
	return g
}

const ownerSetup = `
DO $$ BEGIN IF EXISTS (SELECT FROM pg_roles WHERE rolname = 'maint_ow_app') THEN REVOKE ALL ON SCHEMA public FROM maint_ow_app; END IF; END $$;
DROP SCHEMA IF EXISTS maint_ow_s CASCADE;
DROP TABLE IF EXISTS maint_ow_t, maint_ow_super;
DROP ROLE IF EXISTS maint_ow_app; DROP ROLE IF EXISTS maint_ow_app2; DROP ROLE IF EXISTS maint_ow_files;
DROP ROLE IF EXISTS maint_ow_level; DROP ROLE IF EXISTS maint_ow_reader;
CREATE ROLE maint_ow_app; CREATE ROLE maint_ow_app2; CREATE ROLE maint_ow_reader;
CREATE ROLE maint_ow_files IN ROLE pg_read_server_files;
CREATE ROLE maint_ow_level; COMMENT ON ROLE maint_ow_level IS 'argus-managed level dba';
CREATE TABLE maint_ow_t (id int); ALTER TABLE maint_ow_t OWNER TO maint_ow_app; GRANT CREATE ON SCHEMA public TO maint_ow_app;
CREATE SCHEMA maint_ow_s AUTHORIZATION maint_ow_app2;
CREATE TABLE maint_ow_s.maint_ow_t (id int); ALTER TABLE maint_ow_s.maint_ow_t OWNER TO maint_ow_app2;
CREATE TABLE maint_ow_super (id int);`

// The reason the kind exists: ALTER TABLE, GRANT and the like are the
// owner's, and an application's objects belong to the application's role.
// Argus runs the statement as that role, and only as that role: it does
// what the owner could, and nothing the owner could not.
func TestMaintRunsAStatementAsItsObjectsOwner(t *testing.T) {
	dsn, host, port, dbname := pgTest(t)
	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	mustExec(t, dsn, ownerSetup)

	h := runJob(t, svc, pub, key, asOwnerGrant(t, host, port, dbname, "public", "ALTER TABLE maint_ow_t ADD COLUMN note text;"), nil)
	if !h.answer.OK {
		t.Fatalf("refused: %s", h.answer.Error)
	}
	if !h.result.OK || h.result.Maint == nil {
		t.Fatalf("failed at %s: %s", h.result.Stage, h.result.Error)
	}
	if m := h.result.Maint; m.Statement != "ALTER TABLE maint_ow_t ADD COLUMN note text" || m.RanAs != "maint_ow_app" {
		t.Fatalf("ran %q as %q", m.Statement, m.RanAs)
	}
	if n := queryOne(t, dsn, `SELECT count(*) FROM pg_attribute WHERE attrelid = 'public.maint_ow_t'::regclass AND attname = 'note'`); n != "1" {
		t.Fatal("the column was not added")
	}

	// A partial index, which the structured index form does not build,
	// goes this way: concurrently, as the owner, over the extended
	// protocol, which Postgres allows outside a transaction block.
	ix := runJob(t, svc, pub, key, asOwnerGrant(t, host, port, dbname, "public",
		"CREATE INDEX CONCURRENTLY maint_ow_t_note ON maint_ow_t (lower(note)) WHERE note IS NOT NULL"), nil)
	if !ix.result.OK {
		t.Fatalf("partial index: %s", ix.result.Error)
	}
	if got := queryOne(t, dsn, `SELECT x.indisvalid::text || ' ' || pg_get_userbyid(c.relowner) FROM pg_index x
		JOIN pg_class c ON c.oid = x.indexrelid WHERE c.relname = 'maint_ow_t_note'`); got != "true maint_ow_app" {
		t.Fatalf("the index is %q", got)
	}
	in := runJob(t, svc, pub, key, asOwnerGrant(t, host, port, dbname, "public", "ALTER ROLE maint_ow_app IN DATABASE "+dbname+" SET search_path = app, public"), nil)
	if !in.result.OK {
		t.Fatalf("ALTER ROLE … IN DATABASE: %s", in.result.Error)
	}

	// A name left to the search path is the one in the schema the owner
	// was read for: here the other table of the same name, and its owner.
	other := runJob(t, svc, pub, key, asOwnerGrant(t, host, port, dbname, "maint_ow_s", "COMMENT ON TABLE maint_ow_t IS 'the other one'"), nil)
	if !other.result.OK || other.result.Maint.RanAs != "maint_ow_app2" {
		t.Fatalf("the unqualified name: %+v", other.result)
	}
	if c := queryOne(t, dsn, `SELECT coalesce(obj_description('maint_ow_s.maint_ow_t'::regclass), '') || '|' || coalesce(obj_description('public.maint_ow_t'::regclass), '')`); c != "the other one|" {
		t.Fatalf("comments %q; want only maint_ow_s.maint_ow_t's set", c)
	}

	// A schema's grant runs as the schema's owner.
	gr := runJob(t, svc, pub, key, asOwnerGrant(t, host, port, dbname, "public", "GRANT USAGE ON SCHEMA maint_ow_s TO maint_ow_reader"), nil)
	if !gr.result.OK || gr.result.Maint.RanAs != "maint_ow_app2" {
		t.Fatalf("the schema grant: %+v", gr.result)
	}
	if ok := queryOne(t, dsn, `SELECT has_schema_privilege('maint_ow_reader', 'maint_ow_s', 'USAGE')::text`); ok != "true" {
		t.Fatal("the grant did not land")
	}

	// A new table is made as the owner of its schema, so it is the
	// application's from the start, not Argus's level's.
	ct := runJob(t, svc, pub, key, asOwnerGrant(t, host, port, dbname, "public",
		"CREATE TABLE maint_ow_s.made (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, note text);"), nil)
	if !ct.result.OK || ct.result.Maint.RanAs != "maint_ow_app2" {
		t.Fatalf("CREATE TABLE: %+v", ct.result)
	}
	if o := queryOne(t, dsn, `SELECT pg_get_userbyid(relowner) FROM pg_class WHERE oid = 'maint_ow_s.made'::regclass`); o != "maint_ow_app2" {
		t.Fatalf("the new table belongs to %q", o)
	}

	// public belongs to pg_database_owner from Postgres 15 on, which acts
	// for whoever owns the database: an application's database, then,
	// gets its new public tables as the application's role.
	if queryOne(t, dsn, `SELECT (current_setting('server_version_num')::int >= 150000)::text`) == "true" {
		mustExec(t, dsn, `ALTER DATABASE `+tunnel.PGIdent(dbname)+` OWNER TO maint_ow_app`)
		t.Cleanup(func() { mustExec(t, dsn, `ALTER DATABASE `+tunnel.PGIdent(dbname)+` OWNER TO CURRENT_USER`) })
		inPublic := runJob(t, svc, pub, key, asOwnerGrant(t, host, port, dbname, "public", "CREATE TABLE public.maint_ow_made (id int)"), nil)
		if !inPublic.result.OK || inPublic.result.Maint.RanAs != "maint_ow_app" {
			t.Fatalf("CREATE TABLE in public: %+v", inPublic.result)
		}
		mustExec(t, dsn, `DROP TABLE public.maint_ow_made; ALTER DATABASE `+tunnel.PGIdent(dbname)+` OWNER TO CURRENT_USER`)
	}

	// ALTER ROLE … SET runs as the role itself, which Postgres lets set
	// its own defaults; that is all it lets it set.
	set := runJob(t, svc, pub, key, asOwnerGrant(t, host, port, dbname, "public", "ALTER ROLE maint_ow_app SET work_mem = '64MB'"), nil)
	if !set.result.OK || set.result.Maint.RanAs != "maint_ow_app" {
		t.Fatalf("ALTER ROLE … SET: %+v", set.result)
	}
	if c := queryOne(t, dsn, `SELECT array_to_string(setconfig, ',') FROM pg_db_role_setting s JOIN pg_roles r ON r.oid = s.setrole
		WHERE r.rolname = 'maint_ow_app' AND s.setdatabase = 0`); c != "work_mem=64MB" {
		t.Fatalf("role settings %q", c)
	}
	super := runJob(t, svc, pub, key, asOwnerGrant(t, host, port, dbname, "public", "ALTER ROLE maint_ow_app SET log_statement = 'all'"), nil)
	if super.result.OK || !strings.Contains(super.result.Error, "permission denied") || super.result.Maint.RanAs != "maint_ow_app" {
		t.Fatalf("a superuser's setting was not refused by Postgres: %+v", super.result)
	}
}

// What the statement runs is checked as the owner's: a DEFAULT that reads
// a server file would run as a superuser if Argus ran it as one.
func TestMaintAsOwnerCannotDoWhatTheOwnerCannot(t *testing.T) {
	dsn, host, port, dbname := pgTest(t)
	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	mustExec(t, dsn, ownerSetup)

	h := runJob(t, svc, pub, key, asOwnerGrant(t, host, port, dbname, "public",
		"ALTER TABLE maint_ow_t ADD COLUMN conf text DEFAULT pg_read_file('postgresql.conf')"), nil)
	if h.result.OK || !strings.Contains(h.result.Error, "permission denied") {
		t.Fatalf("the server file was read: %+v", h.result)
	}
	if n := queryOne(t, dsn, `SELECT count(*) FROM pg_attribute WHERE attrelid = 'public.maint_ow_t'::regclass AND attname = 'conf'`); n != "0" {
		t.Fatal("the column was added")
	}
	// And the role is set back, whatever happened: nothing after it in
	// the helper runs as the owner.
	if h.result.Maint.RanAs != "maint_ow_app" {
		t.Fatalf("ran as %q", h.result.Maint.RanAs)
	}
}

// Owners Argus will not act as are refused before anything runs, saying
// why.
func TestMaintAsOwnerRefusesOwnersWithMoreThanOwnersRights(t *testing.T) {
	dsn, host, port, dbname := pgTest(t)
	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	mustExec(t, dsn, ownerSetup)
	cases := []struct{ sql, says string }{
		{"ALTER TABLE maint_ow_super ADD COLUMN x int", "a superuser"},
		{"ALTER ROLE maint_ow_files SET work_mem = '1MB'", "server's files"},
		{"ALTER ROLE maint_ow_level SET work_mem = '1MB'", "Argus's own roles"},
		{"ALTER ROLE pg_monitor SET work_mem = '1MB'", "Postgres's own roles"},
		{"ALTER TABLE maint_ow_gone ADD COLUMN x int", "not in this database"},
		// public belongs to pg_database_owner on Postgres 15 and later, which
		// is the database's owner, here the superuser; before 15 to the
		// superuser itself. Argus acts as neither.
		{"CREATE TABLE public.maint_ow_new (id int)", "public belongs to postgres, a superuser"},
		{"CREATE TABLE maint_ow_gone.t (id int)", "not in this database"},
	}
	for _, c := range cases {
		h := runJob(t, svc, pub, key, asOwnerGrant(t, host, port, dbname, "public", c.sql), nil)
		if h.result.OK || h.result.Stage != "checking" || !strings.Contains(h.result.Error, c.says) {
			t.Errorf("%q: %+v; want refused while checking, saying %q", c.sql, h.result, c.says)
		}
	}
	if n := queryOne(t, dsn, `SELECT count(*) FROM pg_attribute WHERE attrelid = 'public.maint_ow_super'::regclass AND attname = 'x'`); n != "0" {
		t.Fatal("the superuser's table was changed")
	}
}

// The parser refuses a second statement; the extended protocol the
// statement goes over refuses it too, should text ever reach it.
func TestMaintAsOwnerSendsOneStatement(t *testing.T) {
	dsn, _, _, _ := pgTest(t)
	conn, err := pgConnect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(t.Context())
	if res := pgRead(t.Context(), conn, "SELECT 1; SELECT 2", nil); res.Err == nil || !strings.Contains(res.Err.Error(), "multiple commands") {
		t.Fatalf("two statements went over the extended protocol: %v", res.Err)
	}
}
