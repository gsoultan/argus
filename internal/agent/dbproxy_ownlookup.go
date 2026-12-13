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
// own that may run it, whose password becomes verifier. Every statement is
// safe to run again; the password changes each time.
func ownLookupStatements(verifier string) []string {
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
	)
}

// ownLookupSQL is ownLookupStatements as one script.
func ownLookupSQL(verifier string) string {
	return strings.Join(ownLookupStatements(verifier), ";\n") + ";\n"
}

// pgPoolLookup is the pg-admin pool-lookup operation: Argus's own lookup
// role, with req.Verifier as its password. Only a SCRAM verifier is taken.
func pgPoolLookup(ctx context.Context, conn *caduceus.Conn, req PGAdminRequest) PGAdminResult {
	if !strings.HasPrefix(req.Verifier, "SCRAM-SHA-256$") {
		return PGAdminResult{Error: "the lookup role's password must be a SCRAM verifier"}
	}
	if err := execAll(ctx, conn, ownLookupStatements(req.Verifier)...); err != nil {
		return PGAdminResult{Error: err.Error()}
	}
	return PGAdminResult{OK: true}
}
