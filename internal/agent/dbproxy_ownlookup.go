package agent

import (
	"context"
	"fmt"
	"strings"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus"
)

// ownLookupStatements make what a pool checks applications through, in the
// database they run in: Argus's lookup function, and a login role of its
// own that may run it, whose password becomes verifier, and the
// applications it answers for (ownLookupApps). Every statement is safe to
// run again; the password changes each time.
func ownLookupStatements(verifier string, apps []string, all bool) []string {
	role := pgx(tunnel.DBProxyOwnLookupRole)
	stmts := []string{
		// The lookup asks pg_has_role(.., 'argus_people', ..), which fails
		// where the role does not exist yet.
		fmt.Sprintf("DO $argus$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = %s) THEN "+
			"CREATE ROLE %s NOLOGIN; COMMENT ON ROLE %s IS %s; END IF; END $argus$",
			quoteLiteral(peopleRole), pgx(peopleRole), pgx(peopleRole), quoteLiteral(roleMarker+" level")),
	}
	stmts = append(stmts, tunnel.PoolerAppsSetupSQL()...)
	stmts = append(stmts, tunnel.PoolerAuthSetupSQL()...)
	return append(stmts,
		fmt.Sprintf("DO $argus$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = %s) THEN "+
			"CREATE ROLE %s LOGIN; COMMENT ON ROLE %s IS %s; END IF; END $argus$",
			quoteLiteral(tunnel.DBProxyOwnLookupRole), role, role, quoteLiteral(roleMarker+" pool lookup")),
		"ALTER ROLE "+role+" LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD "+quoteLiteral(verifier),
		"GRANT "+pgx(tunnel.PoolerAuthRole)+" TO "+role,
		ownLookupApps(apps, all),
	)
}

// ownLookupApps lets the lookup answer for the roles PgBouncer let in: the
// lookup function answers only for Argus's people and members of
// PoolerAppsRole, so without this every application PgBouncer served was
// refused once the pool took its port. Superusers are left out, as the
// lookup never answers for them; so is the lookup role itself.
func ownLookupApps(apps []string, all bool) string {
	names := make([]string, len(apps))
	for i, a := range apps {
		names[i] = quoteLiteral(a)
	}
	return fmt.Sprintf("DO $argus$ DECLARE r record; BEGIN FOR r IN SELECT rolname FROM pg_roles "+
		"WHERE rolcanlogin AND NOT rolsuper AND rolname <> %s AND (%t OR rolname = ANY (ARRAY[%s]::text[])) "+
		"LOOP EXECUTE format('GRANT %%I TO %%I', %s, r.rolname); END LOOP; END $argus$",
		quoteLiteral(tunnel.DBProxyOwnLookupRole), all, strings.Join(names, ", "), quoteLiteral(tunnel.PoolerAppsRole))
}

// ownLookupSQL is ownLookupStatements as one script.
func ownLookupSQL(verifier string, apps []string, all bool) string {
	return strings.Join(ownLookupStatements(verifier, apps, all), ";\n") + ";\n"
}

// ownLookupDatabasesSQL lists the databases applications can connect to.
const ownLookupDatabasesSQL = `SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate ORDER BY datname`

// pgPoolLookup is the pg-admin pool-lookup operation: Argus's own lookup
// role, with req.Verifier as its password. Only a SCRAM verifier is taken.
func pgPoolLookup(ctx context.Context, conn *caduceus.Conn, req PGAdminRequest) PGAdminResult {
	if !strings.HasPrefix(req.Verifier, "SCRAM-SHA-256$") {
		return PGAdminResult{Error: "the lookup role's password must be a SCRAM verifier"}
	}
	if err := execAll(ctx, conn, ownLookupStatements(req.Verifier, req.Apps, req.AllApps)...); err != nil {
		return PGAdminResult{Error: err.Error()}
	}
	// The databases a "*" reaches are listed here too, as postgres: on a
	// server at max_connections only a superuser's reserved slot is free,
	// and the lookup role was refused it ("remaining connection slots are
	// reserved for roles with the SUPERUSER attribute").
	res := pgRead(ctx, conn, ownLookupDatabasesSQL, nil)
	if res.Err != nil {
		return PGAdminResult{Error: res.Err.Error()}
	}
	out := PGAdminResult{OK: true, Databases: []string{}}
	for _, row := range res.Rows {
		out.Databases = append(out.Databases, string(row[0]))
	}
	return out
}
