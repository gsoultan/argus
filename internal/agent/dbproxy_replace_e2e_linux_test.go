//go:build linux

package agent

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus/wire"
)

// TestReplacePgBouncerOnARealServer is Replace PgBouncer end to end, on a
// server as the agent sees it: real systemd, the installed
// /usr/bin/argus-agent and its helpers, PgBouncer's own service. Unit tests
// run the proxy in-process as root, so they could not see that a unit's
// DynamicUser was refused its own config under /etc/argus (0750): Replace
// failed on a real server with "stats.sock: no such file or directory".
//
// It runs only with ARGUS_E2E_PGBOUNCER set to PgBouncer's config file, on
// a throwaway machine with Postgres on 5432, PgBouncer on 6432 sending "*"
// there, and an application role app/apppw that owns the databases named in
// ARGUS_E2E_DATABASES. Run it under the agent's own sandbox:
//
//	systemd-run --wait --pipe --property=... (argus-agent.service's) agent.test -test.run ReplacePgBouncerOnARealServer
func TestReplacePgBouncerOnARealServer(t *testing.T) {
	config := os.Getenv("ARGUS_E2E_PGBOUNCER")
	if config == "" {
		t.Skip("ARGUS_E2E_PGBOUNCER not set")
	}
	databases := strings.Fields(os.Getenv("ARGUS_E2E_DATABASES"))
	h, refused := defaultDBProxyHost("/usr/bin/argus-agent")
	if refused.reason != "" {
		t.Fatalf("pooling refused here: %s", refused.why)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	do := func(op tunnel.DBProxyOp) tunnel.DBProxyResult {
		t.Helper()
		if err := op.Validate(); err != nil {
			t.Fatalf("%s: %v", op.Op, err)
		}
		res := h.hubDo(ctx, op, "e2e@corp.example", "")
		if !res.OK {
			t.Fatalf("%s: %s", op.Op, res.Error)
		}
		return res
	}
	reach := func(where string, port int) {
		t.Helper()
		for _, host := range []string{"127.0.0.1", "/var/run/postgresql"} {
			for _, db := range databases {
				if got := e2eQuery(t, host, port, db, "SELECT current_database()"); got != db {
					t.Errorf("%s: %s on %s:%d answered as %q", where, db, host, port, got)
				}
			}
		}
	}
	active := func(unit string) bool {
		return exec.CommandContext(ctx, "systemctl", "is-active", "--quiet", unit).Run() == nil
	}

	// Try it beside PgBouncer first, then stop the trial. With
	// ARGUS_E2E_FULL, PgBouncer holds every connection Postgres has for
	// anyone but a superuser, so nothing can sign in beside it: Replace
	// itself must still work.
	if os.Getenv("ARGUS_E2E_FULL") == "" {
		do(tunnel.DBProxyOp{Op: tunnel.PgBouncerRehearse, Bouncer: config, Port: 16432})
		for _, db := range databases {
			if got := e2eQuery(t, "127.0.0.1", 16432, db, "SELECT current_database()"); got != db {
				t.Errorf("rehearsal: %s answered as %q", db, got)
			}
		}
		reach("PgBouncer during the rehearsal", 6432)
		do(tunnel.DBProxyOp{Op: tunnel.DBProxyDelete, Port: 16432})
	}

	// Replace now: the one button.
	do(tunnel.DBProxyOp{Op: tunnel.PgBouncerReplace, Bouncer: config, Port: 16432})
	if active("pgbouncer.service") {
		t.Error("PgBouncer still runs after the replace")
	}
	if !active("argus-dbproxy-6432.service") {
		t.Error("the pool on 6432 is not running")
	}
	reach("the pool after the replace", 6432)
	if p := progressOf(config); p == nil || p.Error != "" || p.Finished == "" {
		t.Errorf("the replace's steps: %+v", p)
	} else {
		for _, st := range p.Steps {
			t.Logf("step %s: %s (%s)", st.ID, st.State, st.Detail)
			if st.State != "done" {
				t.Errorf("step %s ended %s", st.ID, st.State)
			}
		}
	}
	if got := e2eQuery(t, "127.0.0.1", 6432, databases[0], "SELECT application_name FROM pg_stat_activity WHERE pid = pg_backend_pid()"); got != "argus-dbproxy" {
		t.Errorf("6432 is not served by the pool: application_name %q", got)
	}

	// Roll back to PgBouncer, and PgBouncer serves again as before.
	do(tunnel.DBProxyOp{Op: tunnel.PgBouncerRollback, Bouncer: config})
	if !active("pgbouncer.service") {
		t.Error("PgBouncer is not back after the rollback")
	}
	reach("PgBouncer after the rollback", 6432)

	// Replace again and keep the pool: PgBouncer no longer starts on boot.
	do(tunnel.DBProxyOp{Op: tunnel.PgBouncerReplace, Bouncer: config, Port: 16432})
	do(tunnel.DBProxyOp{Op: tunnel.PgBouncerRetire, Bouncer: config})
	if exec.CommandContext(ctx, "systemctl", "is-enabled", "--quiet", "pgbouncer.service").Run() == nil {
		t.Error("PgBouncer still starts on boot after Keep the pool")
	}
	reach("the kept pool", 6432)
}

// e2eQuery is one value, signing in as the application through host:port.
func e2eQuery(t *testing.T, host string, port int, database, sql string) string {
	t.Helper()
	cfg, err := wire.ParseConfig("sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Host, cfg.Port, cfg.User, cfg.Password, cfg.Database = host, uint16(port), "app", "apppw", database
	c, err := pgConnectConfig(t.Context(), cfg)
	if err != nil {
		t.Errorf("signing in to %s through %s:%d: %v", database, host, port, err)
		return ""
	}
	defer c.Close(context.Background())
	return scalar(t, c, sql)
}
