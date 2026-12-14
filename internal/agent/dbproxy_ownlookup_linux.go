//go:build linux

package agent

import (
	"context"
	"fmt"

	"github.com/gsoultan/argus/internal/tunnel"
)

// ownLookup makes Argus's own lookup role on the Postgres at port and
// returns it with its new password, letting it answer for apps (every
// login role that is not a superuser with all). It runs in the pg-admin helper as the
// postgres account, outside the agent's sandbox (which cannot change user),
// signing in over the local socket; only the SCRAM verifier leaves the agent.
func ownLookup(admin func(context.Context, PGAdminRequest) PGAdminResult, socket func(port int) string) func(ctx context.Context, port int, apps []string, all bool) (ownLookupMade, error) {
	return func(ctx context.Context, port int, apps []string, all bool) (ownLookupMade, error) {
		l := tunnel.DBProxyLookup{Role: tunnel.DBProxyOwnLookupRole, Port: port, Database: "postgres"}
		pw, err := sessionPassword()
		if err != nil {
			return ownLookupMade{}, err
		}
		verifier, err := scramVerifier(pw)
		if err != nil {
			return ownLookupMade{}, err
		}
		res := admin(ctx, PGAdminRequest{Op: "pool-lookup", Database: "postgres", Socket: socket(port), Port: port,
			Verifier: verifier, Owner: "argus-dbproxy", Apps: apps, AllApps: all})
		if !res.OK {
			return ownLookupMade{}, fmt.Errorf("Argus could not set up its sign-in check as the postgres user on port %d: %s", port, res.Error)
		}
		return ownLookupMade{Lookup: l, Password: pw, Databases: res.Databases}, nil
	}
}

// ownLookupMade is Argus's own lookup as made: the role, its new password,
// and the databases its Postgres has, listed as postgres.
type ownLookupMade struct {
	Lookup    tunnel.DBProxyLookup
	Password  string
	Databases []string
}

// localSocketDir is the socket directory of this server's Postgres on
// port, as pgLocator finds it, or Debian's and Red Hat's default.
func localSocketDir(port int) string {
	for _, p := range (pgLocator{root: "/"}).locate().Places {
		if p.Port == port && !p.Container && len(p.Host) > 0 && p.Host[0] == '/' {
			return p.Host
		}
	}
	return "/var/run/postgresql"
}
