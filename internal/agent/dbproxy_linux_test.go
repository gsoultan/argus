//go:build linux

package agent

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus"
	"github.com/gsoultan/caduceus/wire"
	"github.com/gsoultan/nextar/pkg/pgproxy"
)

/*
	ARGUS_TEST_PG_SUPER_DSN=postgres://argus:argus@127.0.0.1:5432/argus?sslmode=disable \
	  go test -run DBProxy ./internal/agent/
*/

// fakePoolHost is a server in a temporary directory, with systemctl recorded
// and the sign-ins answered by signIn.
func fakePoolHost(t *testing.T, signIn func(port int, pw string) error) (dbproxyHost, *[]string) {
	t.Helper()
	var calls []string
	h := dbproxyHost{Root: t.TempDir(), Runtime: t.TempDir(), Executable: "/usr/local/bin/argus-agent",
		Systemctl: func(_ context.Context, args ...string) error {
			calls = append(calls, strings.Join(args, " "))
			return nil
		},
		SignIn: func(_ context.Context, port int, _, pw, _ string, _ int) error { return signIn(port, pw) },
		Free:   func(int) bool { return true },
	}
	return h, &calls
}

var poolDB = tunnel.GrantDB{Name: "shop", Port: 5432, Host: "127.0.0.1"}

// Setup writes the pool's secrets readable by root alone, never puts the
// password in the config or the unit, and starts the service.
func TestDBProxySetupInstallsAndStarts(t *testing.T) {
	h, calls := fakePoolHost(t, func(int, string) error { return nil })
	spec := tunnel.PGPoolSpec{Port: 6433, Role: "shop_app", Password: "s3cret-pw", MaxConns: 20, MaxClients: 500}
	if err := h.setup(context.Background(), poolDB, spec, "dba@corp.example"); err != nil {
		t.Fatalf("setup: %v", err)
	}
	for ext, want := range map[string]os.FileMode{".upstream": 0o600, ".userlist": 0o600, ".json": 0o644} {
		fi, err := os.Stat(h.path(6433, ext))
		if err != nil {
			t.Fatalf("%s: %v", ext, err)
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s is %v, want %v", ext, fi.Mode().Perm(), want)
		}
	}
	for _, p := range []string{h.path(6433, ".json"), h.path(6433, ".userlist"), h.unitPath(6433)} {
		b, _ := os.ReadFile(p)
		if strings.Contains(string(b), "s3cret-pw") {
			t.Errorf("%s holds the password", filepath.Base(p))
		}
	}
	up, _ := os.ReadFile(h.path(6433, ".upstream"))
	if !strings.HasPrefix(string(up), "postgres://shop_app:s3cret-pw@127.0.0.1:5432/shop?") {
		t.Errorf("upstream is %q", up)
	}
	unit, _ := os.ReadFile(h.unitPath(6433))
	for _, want := range []string{"DynamicUser=yes", "LoadCredential=upstream:/etc/argus/dbproxy/6433.upstream",
		"ExecStart=/usr/local/bin/argus-agent dbproxy /etc/argus/dbproxy/6433.json", "ProtectSystem=strict", "LimitNOFILE=776"} {
		if !strings.Contains(string(unit), want) {
			t.Errorf("unit lacks %q", want)
		}
	}
	if got := strings.Join(*calls, "; "); got != "daemon-reload; enable --now argus-dbproxy-6433.service" {
		t.Errorf("systemctl: %s", got)
	}
	c, err := readDBProxyConfig(h.path(6433, ".json"))
	if err != nil || c.Role != "shop_app" || c.Database != "shop" || c.UpstreamPort != 5432 || c.CreatedBy != "dba@corp.example" {
		t.Fatalf("config: %+v %v", c, err)
	}
}

// A wrong password is refused before anything is written: a pool that
// cannot log in would only fail every application pointed at it.
func TestDBProxySetupRefusesAWrongPasswordFirst(t *testing.T) {
	h, calls := fakePoolHost(t, func(int, string) error { return errors.New("password authentication failed") })
	err := h.setup(context.Background(), poolDB, tunnel.PGPoolSpec{Port: 6433, Role: "shop_app", Password: "wrong", MaxConns: 5, MaxClients: 5}, "x")
	if err == nil || !strings.Contains(err.Error(), "refused shop_app") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(h.dir()); !errors.Is(err, os.ErrNotExist) {
		t.Error("files were written for a password Postgres refused")
	}
	if len(*calls) != 0 {
		t.Errorf("systemctl ran: %v", *calls)
	}
}

// A pool that starts but cannot be signed in through is taken away again,
// so a failed setup leaves the server as it was.
func TestDBProxySetupUndoesAPoolThatDoesNotWork(t *testing.T) {
	h, calls := fakePoolHost(t, func(port int, _ string) error {
		if port == 6433 {
			return errors.New("connection refused")
		}
		return nil
	})
	err := h.setup(context.Background(), poolDB, tunnel.PGPoolSpec{Port: 6433, Role: "shop_app", Password: "pw", MaxConns: 5, MaxClients: 5}, "x")
	if err == nil || !strings.Contains(err.Error(), "removed again") {
		t.Fatalf("err = %v", err)
	}
	for _, p := range []string{h.unitPath(6433), h.path(6433, ".json"), h.path(6433, ".upstream"), h.path(6433, ".userlist")} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still there", p)
		}
	}
	if !strings.Contains(strings.Join(*calls, "; "), "disable --now argus-dbproxy-6433.service") {
		t.Errorf("the service was not stopped: %v", *calls)
	}
}

func TestDBProxySetupRefusesTakenPorts(t *testing.T) {
	h, _ := fakePoolHost(t, func(int, string) error { return nil })
	spec := tunnel.PGPoolSpec{Port: 5432, Role: "a", Password: "p", MaxConns: 1, MaxClients: 1}
	if err := h.setup(context.Background(), poolDB, spec, "x"); err == nil || !strings.Contains(err.Error(), "Postgres's own") {
		t.Errorf("Postgres's own port: %v", err)
	}
	h.Free = func(int) bool { return false }
	spec.Port = 6433
	if err := h.setup(context.Background(), poolDB, spec, "x"); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Errorf("a port in use: %v", err)
	}
}

// Remove of a pool that is not there succeeds, so a half-finished setup can
// always be undone from the console.
func TestDBProxyRemoveIsIdempotent(t *testing.T) {
	h, _ := fakePoolHost(t, func(int, string) error { return nil })
	if err := h.remove(context.Background(), 6499); err != nil {
		t.Fatalf("remove of nothing: %v", err)
	}
}

// The recorded text names what changes and never carries the password; the
// redacted operation does not either.
func TestPGPoolTextAndRedaction(t *testing.T) {
	op := tunnel.PGAdminOp{Kind: tunnel.AdminPoolingSetup, Pool: &tunnel.PGPoolSpec{Port: 6433, Role: "shop_app", Password: "s3cret"}}
	if err := tunnel.ValidatePGPool(&op); err != nil {
		t.Fatal(err)
	}
	if op.Pool.MaxConns != tunnel.PoolMaxConnsDefault || op.Pool.MaxClients != tunnel.PoolMaxClientsDefault {
		t.Errorf("defaults not filled: %+v", op.Pool)
	}
	text := tunnel.PGPoolText(op, "shop")
	if strings.Contains(text, "s3cret") || !strings.Contains(text, "shop as shop_app on port 6433") {
		t.Errorf("text: %s", text)
	}
	if r := op.Redacted(); r.Pool.Password != "[redacted]" || op.Pool.Password != "s3cret" {
		t.Errorf("redaction: %+v (original %+v)", r.Pool, op.Pool)
	}
	for _, bad := range []tunnel.PGPoolSpec{{Port: 80, Role: "a", Password: "p"}, {Port: 6433, Role: "a;drop", Password: "p"},
		{Port: 6433, Role: "a"}, {Port: 6433, Role: "a", Password: "p", MaxConns: 9999}} {
		o := tunnel.PGAdminOp{Kind: tunnel.AdminPoolingSetup, Pool: &bad}
		if tunnel.ValidatePGPool(&o) == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

// The whole pool against a real Postgres: argus-dbproxy's own run loop
// with credentials as systemd hands them over, an application signing in
// through it with the role's password and reaching Postgres as that role,
// and the list reading its counts from the stats socket.
func TestDBProxyPoolsARealPostgres(t *testing.T) {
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
	scfg, _ := wire.ParseConfig(dsn)
	role := "argus_pool_test_" + strconv.FormatInt(time.Now().UnixNano()%1_000_000, 10)
	const pw = "pool-test-pw"
	if _, err := super.Exec(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD '"+pw+"'"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = super.Exec(context.WithoutCancel(ctx), "DROP ROLE IF EXISTS "+role) })

	port := freePort(t)
	cfg := dbproxyConfig{Database: scfg.Database, Role: role, Port: port, Listen: "127.0.0.1:" + strconv.Itoa(port),
		UpstreamPort: int(scfg.Port), MaxConns: 2, MaxClients: 20}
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
		`,"listen":"` + cfg.Listen + `","upstreamPort":` + strconv.Itoa(cfg.UpstreamPort) + `,"maxConns":2,"maxClients":20}`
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

	// Five applications at once, on a pool of two server connections.
	var who string
	err = pgSignIn(ctx, port, role, pw, cfg.Database, 20)
	if err != nil {
		t.Fatalf("sign in through the pool: %v", err)
	}
	ccfg, _ := wire.ParseConfig("host=127.0.0.1 sslmode=disable")
	ccfg.Port, ccfg.User, ccfg.Password, ccfg.Database = uint16(port), role, pw, cfg.Database
	conns := make([]*caduceus.Conn, 0, 5)
	for range 5 {
		c, err := pgConnectConfig(ctx, ccfg)
		if err != nil {
			t.Fatalf("connect %d: %v", len(conns), err)
		}
		conns = append(conns, c)
		if err := c.QueryRow(ctx, "SELECT current_user").Scan(&who); err != nil {
			t.Fatalf("query: %v", err)
		}
	}
	if who != role {
		t.Errorf("reached Postgres as %q, want the application's own role %q", who, role)
	}
	pools := h.list(ctx, cfg.Database)
	if len(pools) != 1 || !pools[0].Running {
		t.Fatalf("list: %+v", pools)
	}
	if p := pools[0]; p.Clients != 5 || p.Total > 2 || p.Total < 1 {
		t.Errorf("5 applications on at most 2 server connections; the pool says %d clients, %d server connections", p.Clients, p.Total)
	}
	var backends int
	if err := super.QueryRow(ctx, "SELECT count(*) FROM pg_stat_activity WHERE usename = $1", role).Scan(&backends); err != nil {
		t.Fatal(err)
	}
	if backends > 2 {
		t.Errorf("Postgres sees %d connections for the role; the pool allows 2", backends)
	}

	// An edit of the server connections alone is a reload: SIGHUP, as
	// systemctl reload sends it, and the applications stay connected.
	if err := os.WriteFile(h.path(port, ".json"), []byte(strings.Replace(conf, `"maxConns":2`, `"maxConns":3`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if err := h.await(ctx, dbproxyConfig{Port: port, MaxConns: 3}, 0); err != nil {
		t.Fatalf("the reload: %v", err)
	}
	for i, c := range conns {
		if err := c.QueryRow(ctx, "SELECT current_user").Scan(&who); err != nil {
			t.Fatalf("application %d after the reload: %v", i, err)
		}
	}

	// Pinning is on by default: a session advisory lock keeps its client on
	// its server connection, and the list says who and why.
	if _, err := conns[0].Exec(ctx, "SELECT pg_advisory_lock(4711)"); err != nil {
		t.Fatal(err)
	}
	p := awaitPinned(t, h, cfg.Database, 1)
	if !p.PinningKnown || p.MaxPinned != 1 || len(p.PinnedClients) != 1 ||
		!slices.Contains(p.PinnedClients[0].Reasons, "advisory lock") || p.PinnedClients[0].User != role || p.PinnedClients[0].BackendPID == 0 {
		t.Errorf("pinning as listed: %+v", p)
	}
	if _, err := conns[0].Exec(ctx, "SELECT pg_advisory_unlock(4711)"); err != nil {
		t.Fatal(err)
	}
	awaitPinned(t, h, cfg.Database, 0)

	// Turning it off is a reload too.
	if err := os.WriteFile(h.path(port, ".json"), []byte(strings.NewReplacer(`"maxConns":2`, `"maxConns":3`, `"maxClients":20}`, `"maxClients":20,"pinning":{"off":true}}`).Replace(conf)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if err := h.await(ctx, dbproxyConfig{Port: port, MaxConns: 3}, 1); err != nil {
		t.Fatalf("the reload: %v", err)
	}
	if _, err := conns[1].Exec(ctx, "SELECT pg_advisory_lock(4712); SELECT pg_advisory_unlock(4712)"); err != nil {
		t.Fatal(err)
	}
	if p := h.list(ctx, cfg.Database)[0]; p.Pinned != 0 || !p.Pinning.Off {
		t.Errorf("with pinning off: %+v", p)
	}
	for _, c := range conns {
		_ = c.Close(context.WithoutCancel(ctx))
	}
}

// awaitPinned waits for a pool to report n pinned clients: an unpin lands at
// the boundary after the statement that cleared the state.
func awaitPinned(t *testing.T, h dbproxyHost, database string, n int) tunnel.PGPool {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		pools := h.list(t.Context(), database)
		if len(pools) == 1 && pools[0].Pinned == n {
			return pools[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiting for %d pinned: %+v", n, pools)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func mustHash(t *testing.T, pw string) string {
	t.Helper()
	v, err := pgproxy.HashPassword(pw)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}
