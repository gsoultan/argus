//go:build !windows

package agent

import (
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// A DBA builds in a database it does not own: the database belongs to an
// application's role, as do its schemas and tables, and public is
// pg_database_owner's. Schemas, tables and indexes all have to work at
// DBA without anyone handing Argus the database.
//
// The one table a DBA session cannot index is one a role that can create
// roles owns: Argus never makes a level a member of such a role, since
// that is a way to more than an owner's rights. That index goes to Argus
// as the table's owner, approved (pg.as_owner), which does not need the
// membership.
func TestPostgresDBACreatesInADatabaseItDoesNotOwn(t *testing.T) {
	dsn, host, port, dbname := pgTest(t)
	db := tunnel.PGIdent(dbname)
	drop := []string{
		"DROP SCHEMA IF EXISTS argus_t_app, argus_t_new CASCADE",
		"DROP TABLE IF EXISTS public.argus_t_here, argus_t_cr_orders CASCADE",
		"ALTER DATABASE " + db + " OWNER TO CURRENT_USER",
		"DROP OWNED BY argus_t_appown", "DROP ROLE IF EXISTS argus_t_appown",
		"REVOKE CREATE ON SCHEMA public FROM argus_t_cr", "DROP OWNED BY argus_t_cr", "DROP ROLE IF EXISTS argus_t_cr",
	}
	superTry(t, dsn, drop...)
	superExec(t, dsn,
		"CREATE ROLE argus_t_appown LOGIN",
		"CREATE ROLE argus_t_cr LOGIN CREATEROLE",
		"ALTER DATABASE "+db+" OWNER TO argus_t_appown",
		"CREATE SCHEMA argus_t_app AUTHORIZATION argus_t_appown",
		"CREATE TABLE argus_t_app.orders (id int, total numeric)",
		"ALTER TABLE argus_t_app.orders OWNER TO argus_t_appown",
		// A role that can create roles owns this one: the owner level is
		// never made a member of such a role.
		"CREATE TABLE argus_t_cr_orders (id int)",
		"ALTER TABLE argus_t_cr_orders OWNER TO argus_t_cr",
		// Postgres asks an index's maker for CREATE on the schema, as it
		// would have asked the application when it made the table there.
		"GRANT CREATE ON SCHEMA public TO argus_t_cr")
	t.Cleanup(func() { superTry(t, dsn, drop...) })

	h := openPG(t, tunnel.LevelDBA, nil)
	for i, s := range []string{
		"CREATE SCHEMA argus_t_new",
		"CREATE TABLE argus_t_new.t (id int)",
		"CREATE TABLE public.argus_t_here (id int)",
		"CREATE TABLE argus_t_app.made (id int)",
		"CREATE INDEX ON argus_t_app.orders (total)",
		"ALTER TABLE argus_t_app.orders ADD COLUMN note text",
	} {
		if _, _, final := h.run(uint32(10+i), s, 0); final.Type != "done" {
			t.Errorf("DBA: %s: %+v", s, final)
		}
	}
	const crIndex = "CREATE INDEX argus_t_cr_orders_id ON argus_t_cr_orders (id)"
	_, _, final := h.run(30, crIndex, 0)
	h.close()
	if final.Type != "error" || final.Code != "42501" || !strings.Contains(final.Hint, "can create roles") {
		t.Fatalf("a CREATEROLE role's table: %+v", final)
	}

	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	ix := runJob(t, svc, pub, key, asOwnerGrant(t, host, port, dbname, "public", crIndex), nil)
	if !ix.result.OK || ix.result.Maint.RanAs != "argus_t_cr" {
		t.Fatalf("as the owner: %+v", ix.result)
	}
}
