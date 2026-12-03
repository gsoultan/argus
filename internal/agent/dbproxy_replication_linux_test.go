//go:build linux

package agent

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus/wire"
)

func replicationOf(n int) *int { return &n }

// A pool used to refuse every replication connection, because the proxy's
// MaxReplicationClients was never set and zero means refuse. A CDC consumer
// such as Hermod, which can never go through a transaction pooler, then had
// no way through the pool either. Replication is still off unless asked for:
// every client reaches Postgres as the pool's one role, so passing it
// through is a decision.
func TestDBProxySetupPassesReplicationThroughOnlyWhenAsked(t *testing.T) {
	h, _ := fakePoolHost(t, func(int, string) error { return nil })
	spec := tunnel.PGPoolSpec{Port: 6433, Role: "shop_app", Password: "pw", MaxConns: 20, MaxClients: 500}
	if err := h.setup(context.Background(), poolDB, spec, "x"); err != nil {
		t.Fatalf("setup: %v", err)
	}
	c, err := readDBProxyConfig(h.path(6433, ".json"))
	if err != nil {
		t.Fatal(err)
	}
	if got := dbproxyProxyConfig(c, "postgres://x", "/creds").MaxReplicationClients; got != 0 {
		t.Errorf("a pool set up without replication passes %d replication clients, want 0", got)
	}

	if err := h.remove(context.Background(), 6433); err != nil {
		t.Fatal(err)
	}
	spec.Replication = replicationOf(2)
	if err := h.setup(context.Background(), poolDB, spec, "x"); err != nil {
		t.Fatalf("setup with replication: %v", err)
	}
	if c, err = readDBProxyConfig(h.path(6433, ".json")); err != nil {
		t.Fatal(err)
	}
	if got := dbproxyProxyConfig(c, "postgres://x", "/creds").MaxReplicationClients; got != 2 {
		t.Errorf("MaxReplicationClients = %d, want 2", got)
	}
	if pools := h.list(context.Background(), "shop"); len(pools) != 1 || pools[0].Replication != 2 {
		t.Errorf("list: %+v, want replication 2", pools)
	}
}

// The proxy fixes its replication limit at start, so changing it is a
// restart even on a pool that reloads. Turning it off has to be expressible,
// which is why an edit's replication is a pointer: zero is a value, absent is
// no change.
func TestDBProxyEditReplicationRestarts(t *testing.T) {
	h, calls := fakePoolHost(t, func(int, string) error { return nil })
	installedPool(t, h)
	stats := serveFakeStats(t, h, 6433, dbproxyStats{Reloadable: true, MaxConns: 20})
	inner := h.Systemctl
	h.Systemctl = func(ctx context.Context, args ...string) error {
		if args[0] == "restart" {
			stats.set(func(s *dbproxyStats) { s.Reloads = 0 })
		}
		return inner(ctx, args...)
	}

	*calls = nil
	tag, err := h.edit(context.Background(), poolDB, tunnel.PGPoolSpec{Port: 6433, Replication: replicationOf(1)})
	if err != nil || tag != "POOL RESTART" {
		t.Fatalf("enable: %q, %v", tag, err)
	}
	if c, _ := readDBProxyConfig(h.path(6433, ".json")); c.Replication != 1 {
		t.Errorf("config replication = %d, want 1", c.Replication)
	}
	if !strings.Contains(strings.Join(*calls, "; "), "restart argus-dbproxy-6433.service") {
		t.Errorf("systemctl: %v; want a restart", *calls)
	}

	if _, err := h.edit(context.Background(), poolDB, tunnel.PGPoolSpec{Port: 6433, Replication: replicationOf(1)}); err == nil {
		t.Error("an edit to the replication the pool already has was accepted")
	}
	if _, err := h.edit(context.Background(), poolDB, tunnel.PGPoolSpec{Port: 6433, Replication: replicationOf(0)}); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if c, _ := readDBProxyConfig(h.path(6433, ".json")); c.Replication != 0 {
		t.Errorf("config replication = %d after turning it off", c.Replication)
	}
}

func TestPGPoolReplicationValidationAndText(t *testing.T) {
	setup := tunnel.PGAdminOp{Kind: tunnel.AdminPoolingSetup, Pool: &tunnel.PGPoolSpec{Port: 6433, Role: "r", Password: "p", Replication: replicationOf(2)}}
	if err := tunnel.ValidatePGPool(&setup); err != nil {
		t.Fatal(err)
	}
	if text := tunnel.PGPoolText(setup, "shop"); !strings.HasSuffix(text, ", and 2 replication connections") {
		t.Errorf("setup text: %s", text)
	}
	edit := tunnel.PGAdminOp{Kind: tunnel.AdminPoolingEdit, Pool: &tunnel.PGPoolSpec{Port: 6433, Replication: replicationOf(0)}}
	if err := tunnel.ValidatePGPool(&edit); err != nil {
		t.Fatalf("an edit that only turns replication off: %v", err)
	}
	if text := tunnel.PGPoolText(edit, "shop"); text != "-- argus-dbproxy: change the pool on port 6433 to no replication connections" {
		t.Errorf("edit text: %s", text)
	}
	for _, n := range []int{-1, tunnel.PoolReplicationLimit + 1} {
		for _, kind := range []string{tunnel.AdminPoolingSetup, tunnel.AdminPoolingEdit} {
			o := tunnel.PGAdminOp{Kind: kind, Pool: &tunnel.PGPoolSpec{Port: 6433, Role: "r", Password: "p", Replication: replicationOf(n)}}
			if tunnel.ValidatePGPool(&o) == nil {
				t.Errorf("%s accepted %d replication connections", kind, n)
			}
		}
	}
}

// Through a real pool, a replication connection reaches a walsender and
// keeps working beside pooled ones. Postgres must run wal_level=logical.
func TestDBProxyPassesReplicationToARealPostgres(t *testing.T) {
	dsn := os.Getenv("ARGUS_TEST_PG_SUPER_DSN")
	if dsn == "" {
		t.Skip("ARGUS_TEST_PG_SUPER_DSN is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	super, err := pgConnect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer super.Close(context.WithoutCancel(ctx))
	var level string
	if err := super.QueryRow(ctx, "SHOW wal_level").Scan(&level); err != nil || level != "logical" {
		t.Skipf("wal_level is %q, not logical", level)
	}
	scfg, _ := wire.ParseConfig(dsn)
	role := "argus_repl_test_" + strconv.FormatInt(time.Now().UnixNano()%1_000_000, 10)
	const pw = "repl-test-pw"
	if _, err := super.Exec(ctx, "CREATE ROLE "+role+" LOGIN REPLICATION PASSWORD '"+pw+"'"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = super.Exec(context.WithoutCancel(ctx), "DROP ROLE IF EXISTS "+role) })

	port := freePort(t)
	cfg := dbproxyConfig{Database: scfg.Database, Role: role, Port: port, Listen: "127.0.0.1:" + strconv.Itoa(port),
		UpstreamPort: int(scfg.Port), MaxConns: 1, MaxClients: 20, Replication: 1}
	creds, runtime := t.TempDir(), t.TempDir()
	h := dbproxyHost{Root: t.TempDir(), Runtime: runtime}
	if err := writeExact(filepath.Join(creds, "upstream"), []byte(upstreamURL(cfg, pw)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeExact(filepath.Join(creds, "userlist"), []byte(role+":"+mustHash(t, pw)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(h.dir(), 0o755); err != nil {
		t.Fatal(err)
	}
	conf := `{"database":"` + cfg.Database + `","role":"` + role + `","port":` + strconv.Itoa(port) +
		`,"listen":"` + cfg.Listen + `","upstreamPort":` + strconv.Itoa(cfg.UpstreamPort) + `,"maxConns":1,"maxClients":20,"replication":1}`
	if err := os.WriteFile(h.path(port, ".json"), []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	rdir := filepath.Join(runtime, "argus-dbproxy-"+strconv.Itoa(port))
	if err := os.MkdirAll(rdir, 0o700); err != nil {
		t.Fatal(err)
	}
	pctx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- runDBProxy(pctx, h.path(port, ".json"), creds, rdir) }()
	t.Cleanup(func() {
		stop()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("the pool did not stop")
		}
	})
	if err := pgSignIn(ctx, port, role, pw, cfg.Database, 20); err != nil {
		t.Fatalf("sign in through the pool: %v", err)
	}

	rcfg, _ := wire.ParseConfig("host=127.0.0.1 sslmode=disable")
	rcfg.Port, rcfg.User, rcfg.Password, rcfg.Database = uint16(port), role, pw, cfg.Database
	rcfg.RuntimeParams = map[string]string{"replication": "database", "application_name": "argus-repl-test"}
	repl, err := wire.Connect(ctx, rcfg)
	if err != nil {
		t.Fatalf("replication connection through the pool: %v", err)
	}
	defer repl.Close(context.WithoutCancel(ctx))
	if _, err := repl.Exec(ctx, "IDENTIFY_SYSTEM"); err != nil {
		t.Fatalf("IDENTIFY_SYSTEM: %v", err)
	}

	// The one pooled server connection is still free for applications.
	app, err := pgConnectConfig(ctx, func() *wire.Config {
		c, _ := wire.ParseConfig("host=127.0.0.1 sslmode=disable")
		c.Port, c.User, c.Password, c.Database = uint16(port), role, pw, cfg.Database
		return c
	}())
	if err != nil {
		t.Fatalf("an application beside the stream: %v", err)
	}
	defer app.Close(context.WithoutCancel(ctx))
	var one int
	if err := app.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		t.Fatalf("query beside the stream: %v", err)
	}
	var senders int
	if err := super.QueryRow(ctx, "SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'walsender' AND usename = $1 AND application_name = 'argus-repl-test'", role).Scan(&senders); err != nil {
		t.Fatal(err)
	}
	if senders != 1 {
		// nextar v1.2.2 carries the client's application_name onto the
		// walsender, which is how Hermod recognises its own slot holder.
		t.Errorf("walsenders for the role named argus-repl-test = %d, want 1", senders)
	}
}
