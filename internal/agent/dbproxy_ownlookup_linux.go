//go:build linux

package agent

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// ownLookupSQL makes what a pool checks applications through, in the
// postgres database: Argus's lookup function, and a login role of its own
// that may run it, whose password becomes verifier. Every statement is
// safe to run again; the password changes each time.
func ownLookupSQL(verifier string) string {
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
	stmts = append(stmts,
		fmt.Sprintf("DO $argus$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = %s) THEN "+
			"CREATE ROLE %s LOGIN; COMMENT ON ROLE %s IS %s; END IF; END $argus$",
			quoteLiteral(tunnel.DBProxyOwnLookupRole), role, role, quoteLiteral(roleMarker+" pool lookup")),
		"ALTER ROLE "+role+" LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD "+quoteLiteral(verifier),
		"GRANT "+pgx(tunnel.PoolerAuthRole)+" TO "+role,
	)
	return strings.Join(stmts, ";\n") + ";\n"
}

// ownLookup makes Argus's own lookup role on the Postgres at port, as the
// postgres user over its local socket, and returns it with its new
// password. Only the SCRAM verifier reaches Postgres, on psql's stdin.
func ownLookup(ctx context.Context, port int) (tunnel.DBProxyLookup, string, error) {
	l := tunnel.DBProxyLookup{Role: tunnel.DBProxyOwnLookupRole, Port: port, Database: "postgres"}
	pw, err := sessionPassword()
	if err != nil {
		return l, "", err
	}
	verifier, err := scramVerifier(pw)
	if err != nil {
		return l, "", err
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "runuser", "-u", "postgres", "--", "psql", "-X", "-q", "-v", "ON_ERROR_STOP=1",
		"-p", strconv.Itoa(port), "-d", "postgres")
	cmd.Stdin = strings.NewReader(ownLookupSQL(verifier))
	if out, err := cmd.CombinedOutput(); err != nil {
		return l, "", fmt.Errorf("Argus could not set up its sign-in lookup as the postgres user on port %d: %s",
			port, strings.TrimSpace(tail(out, 300)))
	}
	return l, pw, nil
}
