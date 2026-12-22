//go:build !windows

package agent

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus/wire"
)

// ALTER … OWNER TO used to fail through the run-as-owner flow on every
// application table: run as the owner, Postgres answers "must be able to SET
// ROLE" unless the owner is a member of the role it gives the table to, and a
// table a superuser made was refused outright. A hand-over runs Argus's own
// text on the admin connection instead, with the role it goes to checked.
func TestMaintHandsATableToAnotherRole(t *testing.T) {
	dsn, host, port, dbname := pgTest(t)
	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	mustExec(t, dsn, ownerSetup)
	mustExec(t, dsn, `GRANT CREATE ON SCHEMA public TO maint_ow_app2; CREATE SEQUENCE maint_ow_seq;
		ALTER SEQUENCE maint_ow_seq OWNER TO maint_ow_app; ALTER SEQUENCE maint_ow_seq OWNED BY maint_ow_t.id`)
	t.Cleanup(func() { mustExec(t, dsn, "REVOKE CREATE ON SCHEMA public FROM maint_ow_app2") })

	owner := func(rel string) string {
		return queryOne(t, dsn, fmt.Sprintf(`SELECT pg_get_userbyid(relowner) FROM pg_class WHERE oid = '%s'::regclass`, rel))
	}
	h := runJob(t, svc, pub, key, asOwnerGrant(t, host, port, dbname, "public", "ALTER TABLE maint_ow_t OWNER TO maint_ow_app2"), nil)
	if !h.result.OK {
		t.Fatalf("failed at %s: %s", h.result.Stage, h.result.Error)
	}
	m := h.result.Maint
	if m.Statement != `ALTER TABLE "public".maint_ow_t OWNER TO maint_ow_app2` || m.HandedFrom != "maint_ow_app" || m.RanAs == "" {
		t.Fatalf("ran %q as %q, from %q", m.Statement, m.RanAs, m.HandedFrom)
	}
	if o := owner("public.maint_ow_t"); o != "maint_ow_app2" {
		t.Fatalf("the table belongs to %s", o)
	}
	// What the table owns goes with it, as Postgres does it.
	if o := owner("public.maint_ow_seq"); o != "maint_ow_app2" {
		t.Fatalf("its sequence belongs to %s", o)
	}

	// A table a superuser made, which no run as its owner can touch.
	sup := runJob(t, svc, pub, key, asOwnerGrant(t, host, port, dbname, "public", "alter table maint_ow_super owner to maint_ow_app"), nil)
	if !sup.result.OK || owner("public.maint_ow_super") != "maint_ow_app" {
		t.Fatalf("the superuser's table: %+v", sup.result)
	}

	// A schema.
	sch := runJob(t, svc, pub, key, asOwnerGrant(t, host, port, dbname, "public", "ALTER SCHEMA maint_ow_s OWNER TO maint_ow_app"), nil)
	if !sch.result.OK || queryOne(t, dsn, `SELECT pg_get_userbyid(nspowner) FROM pg_namespace WHERE nspname = 'maint_ow_s'`) != "maint_ow_app" {
		t.Fatalf("the schema: %+v", sch.result)
	}
}

// The role an object goes to is held to what Argus holds an owner to, and
// must be able to create in the schema; Postgres's own objects stay its own.
// All of it is refused while checking, before anything runs.
func TestMaintHandOverRefuses(t *testing.T) {
	dsn, host, port, dbname := pgTest(t)
	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	mustExec(t, dsn, ownerSetup)
	super := queryOne(t, dsn, `SELECT current_user`)
	cases := []struct{ schema, sql, says string }{
		{"public", "ALTER TABLE maint_ow_t OWNER TO " + tunnel.PGIdent(super), "a superuser"},
		{"public", "ALTER TABLE maint_ow_t OWNER TO maint_ow_files", "server's files"},
		{"public", "ALTER TABLE maint_ow_t OWNER TO maint_ow_level", "Argus's own roles"},
		{"public", "ALTER TABLE maint_ow_t OWNER TO pg_monitor", "Postgres's own roles"},
		{"public", "ALTER TABLE maint_ow_t OWNER TO maint_ow_nobody", "no role maint_ow_nobody"},
		{"public", "ALTER TABLE maint_ow_t OWNER TO maint_ow_reader", "GRANT CREATE ON SCHEMA"},
		{"public", "ALTER TABLE pg_catalog.pg_class OWNER TO maint_ow_app", "Postgres's own"},
		{"public", "ALTER SCHEMA information_schema OWNER TO maint_ow_app", "Postgres's own"},
		{"public", "ALTER TABLE maint_ow_gone OWNER TO maint_ow_app", "not in this database"},
	}
	for _, c := range cases {
		h := runJob(t, svc, pub, key, asOwnerGrant(t, host, port, dbname, c.schema, c.sql), nil)
		if h.result.OK || h.result.Stage != "checking" || !strings.Contains(h.result.Error, c.says) {
			t.Errorf("%q: %+v; want refused while checking, saying %q", c.sql, h.result, c.says)
		}
	}
	if o := queryOne(t, dsn, `SELECT pg_get_userbyid(relowner) FROM pg_class WHERE oid = 'public.maint_ow_t'::regclass`); o != "maint_ow_app" {
		t.Fatalf("the table went to %s", o)
	}
}

// A database whose Postgres is on another server, reached through this
// server's PgBouncer, used to fail every maintenance run: the job dialled
// the entry's socket on this server, where no Postgres runs, or refused the
// other server's address outright. It now goes where PgBouncer sends the
// database, signed in with a password PgBouncer has, as a session does.
func TestMaintBehindPgBouncer(t *testing.T) {
	dsn, _, _, dbname := pgTest(t)
	pc, err := wire.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if pc.Password == "" {
		t.Skip("ARGUS_TEST_PG_SUPER_DSN has no password to put in userlist.txt")
	}
	mustExec(t, dsn, ownerSetup)
	mustExec(t, dsn, "GRANT CREATE ON SCHEMA public TO maint_ow_app2")
	t.Cleanup(func() { mustExec(t, dsn, "REVOKE CREATE ON SCHEMA public FROM maint_ow_app2") })
	// 127.0.0.2 is this machine, but not a name the agent treats as local.
	host := "127.0.0.2"
	f := newPGFakeHost(t)
	f.file("/etc/pgbouncer/pgbouncer.ini", fmt.Sprintf("[databases]\n%s = host=%s port=%d\n[pgbouncer]\nlisten_port = 6432\nauth_file = /etc/pgbouncer/userlist.txt\n",
		dbname, host, pc.Port))
	f.file("/etc/pgbouncer/userlist.txt", fmt.Sprintf("%q %q\n", pc.User, pc.Password))

	bkey, _ := tunnel.GrantKeyFromSecret(testSecret)
	bpub := bkey.Public().(ed25519.PublicKey)
	svc := Backup(BackupConfig{Verifier: &tunnel.GrantVerifier{Host: "db-01"}, Dir: t.TempDir(), PGRoot: f.root, AdminUser: pc.User,
		Admin: withPooledRemote(f.root, func(_ context.Context, r PGAdminRequest) PGAdminResult {
			return PGAdminResult{Error: "the local helper was asked for " + r.Socket + "; no Postgres runs on this server"}
		})})

	for _, where := range []string{host, "/var/run/postgresql"} {
		mustExec(t, dsn, "ALTER TABLE maint_ow_t OWNER TO maint_ow_app")
		// The entry names the other server, or kept this server's default
		// socket while PgBouncer here sends the database elsewhere.
		g := asOwnerGrant(t, where, int(pc.Port), dbname, "public", "ALTER TABLE maint_ow_t OWNER TO maint_ow_app2")
		g.Backup.AdminUser = pc.User
		h := runJob(t, svc, bpub, bkey, g, nil)
		if !h.answer.OK {
			t.Fatalf("%s: refused: %s", where, h.answer.Error)
		}
		if !h.result.OK {
			t.Fatalf("%s: failed at %s: %s", where, h.result.Stage, h.result.Error)
		}
		if o := queryOne(t, dsn, `SELECT pg_get_userbyid(relowner) FROM pg_class WHERE oid = 'public.maint_ow_t'::regclass`); o != "maint_ow_app2" {
			t.Fatalf("%s: the table belongs to %s", where, o)
		}
		// And one that runs as the owner, the other kind of pg.as_owner run.
		c := asOwnerGrant(t, where, int(pc.Port), dbname, "public", "COMMENT ON TABLE maint_ow_t IS 'behind PgBouncer'")
		c.Backup.AdminUser = pc.User
		if h := runJob(t, svc, bpub, bkey, c, nil); !h.result.OK || h.result.Maint.RanAs != "maint_ow_app2" {
			t.Fatalf("%s: as the owner: %+v", where, h.result)
		}
	}
	// The Due list's survey, and a plain VACUUM, go the same way.
	sv := backupGrant(tunnel.BackupJobMaintSurvey, host, int(pc.Port), dbname)
	sv.Backup.AdminUser = pc.User
	if h := runJob(t, svc, bpub, bkey, sv, nil); !h.result.OK || h.result.MaintSurvey == nil {
		t.Fatalf("the survey: %+v", h.result)
	}
	vac := maintGrant(host, int(pc.Port), dbname, tunnel.MaintPGVacuum, tunnel.MaintTarget{Schema: "public", Table: "maint_ow_t"})
	vac.Backup.AdminUser = pc.User
	if h := runJob(t, svc, bpub, bkey, vac, nil); !h.result.OK {
		t.Fatalf("VACUUM: %+v", h.result)
	}

	// Any other server is still out of reach.
	g := asOwnerGrant(t, "127.0.0.3", int(pc.Port), dbname, "public", "COMMENT ON TABLE maint_ow_t IS 'x'")
	if h := runJob(t, svc, bpub, bkey, g, nil); h.result.OK || !strings.Contains(h.result.Error, "not one this server's PgBouncer sends to") {
		t.Fatalf("another server was reached: %+v", h.result)
	}
}
