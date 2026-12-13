//go:build linux

package agent

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gsoultan/caduceus/wire"
	"github.com/gsoultan/nextar/pkg/pgproxy"

	"github.com/gsoultan/argus/internal/tunnel"
)

func lookupOp(role string) tunnel.DBProxyOp {
	op := tunnel.DBProxyOp{Op: tunnel.DBProxyLookupSet, Port: 6432, Lookup: &tunnel.DBProxyLookup{Role: role}}
	if err := op.Validate(); err != nil {
		panic(err)
	}
	return op
}

func anyUserOp(name string) tunnel.DBProxyOp {
	op := tunnel.DBProxyOp{Op: tunnel.DBProxyRouteAdd, Port: 6432, Route: &tunnel.DBProxyRoute{
		Name: name, Host: "127.0.0.1", Database: name, AnyUser: true}}
	if err := op.Validate(); err != nil {
		panic(err)
	}
	return op
}

// An any-user database is refused until the proxy can check applications
// against Postgres: without the lookup nobody could sign in to it.
func TestHubAnyUserNeedsTheLookup(t *testing.T) {
	h, _ := fakeHubHost(t, ok, ok)
	var looked []string
	h.ProveLookup = func(_ context.Context, l tunnel.DBProxyLookup, pw string) error {
		looked = append(looked, l.Role+"@"+l.Database+":"+pw)
		return nil
	}
	h.Push = func(context.Context, string, hubSecrets) error { return nil }
	createHub(t, h, false)
	if _, err := h.hubRoute(context.Background(), anyUserOp("crm"), ""); err == nil || !strings.Contains(err.Error(), "lookup") {
		t.Fatalf("err = %v, want the lookup asked for", err)
	}
	if _, err := h.hubLookup(context.Background(), lookupOp("pool_lookup"), "look-pw"); err != nil {
		t.Fatalf("hubLookup: %v", err)
	}
	if strings.Join(looked, ",") != "pool_lookup@postgres:look-pw" {
		t.Errorf("proved %v, want the lookup role on postgres", looked)
	}
	if _, err := h.hubRoute(context.Background(), anyUserOp("crm"), ""); err != nil {
		t.Fatalf("hubRoute: %v", err)
	}
	if _, err := h.hubRoute(context.Background(), anyUserOp("tickets"), ""); err != nil {
		t.Fatalf("hubRoute: %v", err)
	}
	c, _ := readHubConfig(h.path(6432, ".json"))
	s, _ := readHubSecrets(h.path(6432, ".secrets"))
	if len(c.Routes) != 2 || !c.Routes[0].AnyUser || c.Routes[0].Role != "" || len(s.Passwords) != 0 {
		t.Errorf("routes = %+v, passwords = %v; want two any-user routes and no password", c.Routes, s.Passwords)
	}
	if s.Lookup != "look-pw" {
		t.Error("the lookup's password is not in the secrets")
	}
	b, _ := os.ReadFile(h.path(6432, ".json"))
	if strings.Contains(string(b), "look-pw") {
		t.Error("the config holds the lookup's password")
	}
	clear := tunnel.DBProxyOp{Op: tunnel.DBProxyLookupClear, Port: 6432}
	if _, err := h.hubLookup(context.Background(), clear, ""); err == nil {
		t.Error("the lookup was cleared while any-user databases still need it")
	}
}

// A lookup Postgres refuses is never written.
func TestHubLookupRefusedWritesNothing(t *testing.T) {
	h, _ := fakeHubHost(t, ok, ok)
	h.ProveLookup = func(context.Context, tunnel.DBProxyLookup, string) error { return errors.New("permission denied") }
	createHub(t, h, false)
	if _, err := h.hubLookup(context.Background(), lookupOp("pool_lookup"), "pw"); err == nil {
		t.Fatal("a refused lookup was accepted")
	}
	c, _ := readHubConfig(h.path(6432, ".json"))
	s, _ := readHubSecrets(h.path(6432, ".secrets"))
	if c.Lookup != nil || s.Lookup != "" {
		t.Errorf("lookup = %+v, %q after a refusal", c.Lookup, s.Lookup)
	}
}

// What an any-user database becomes in pgproxy: a ClientLogin route with no
// credentials of its own, and the lookup through argus_auth.
func TestHubProxyConfigAnyUser(t *testing.T) {
	dir := t.TempDir()
	cfg := hubConfig{Kind: dbproxyHubKind, Port: 6432, Listen: ":6432", MaxClients: 10,
		Socket: "/run/postgresql/.s.PGSQL.6432", Lookup: &tunnel.DBProxyLookup{Role: "pool_lookup", Port: 5432, Database: "postgres"},
		Routes: []hubRoute{
			{Name: "crm", Host: "127.0.0.1", Port: 5432, Database: "crm", AnyUser: true, SSLMode: "disable", MaxConns: 5},
			{Name: "shop", Host: "db1.internal", Port: 5432, Database: "shop", Role: "shop_app", SSLMode: "require", MaxConns: 5},
		}}
	s := hubSecrets{Passwords: map[string]string{"shop": "shop-pw"}, Lookup: "look-pw"}
	pc, err := hubProxyConfig(cfg, s, filepath.Join(dir, "6432.json"), dir, filepath.Join(dir, "userlist"))
	if err != nil {
		t.Fatal(err)
	}
	if pc.ListenUnix != cfg.Socket {
		t.Errorf("ListenUnix = %q", pc.ListenUnix)
	}
	if pc.AuthQuery != tunnel.PoolerAuthQuery || !strings.Contains(pc.AuthLookup, "pool_lookup:look-pw@127.0.0.1:5432/postgres") {
		t.Errorf("lookup = %q, %q", pc.AuthLookup, pc.AuthQuery)
	}
	crm := pc.Routes[0]
	if !crm.ClientLogin || crm.User != "" || strings.Contains(crm.Upstream, "@") {
		t.Errorf("crm route = %+v, want ClientLogin with no user in the upstream", crm)
	}
	list, _ := os.ReadFile(filepath.Join(dir, "userlist"))
	if strings.Count(string(list), "\n") != 1 || !strings.HasPrefix(string(list), "shop_app:") {
		t.Errorf("userlist = %q, want only shop_app", list)
	}
	p, err := pgproxy.New(pc)
	if err != nil {
		t.Errorf("pgproxy refuses the config: %v", err)
	} else {
		p.Close()
	}
	// With every route any-user the userlist names nobody, which pgproxy
	// refuses: it used to keep the proxy from starting at all.
	only := cfg
	only.Routes = cfg.Routes[:1]
	pc, err = hubProxyConfig(only, s, filepath.Join(dir, "6432.json"), dir, filepath.Join(dir, "userlist"))
	if err != nil || pc.Userlist != "" {
		t.Errorf("any-user only: userlist %q, %v", pc.Userlist, err)
	}
	if p, err := pgproxy.New(pc); err != nil {
		t.Errorf("pgproxy refuses an any-user-only config: %v", err)
	} else {
		p.Close()
	}
	s.Lookup = ""
	if _, err := hubProxyConfig(cfg, s, filepath.Join(dir, "6432.json"), dir, filepath.Join(dir, "userlist")); err == nil {
		t.Error("an any-user route ran with no lookup password")
	}
}

// The socket goes in Postgres's directory, and the unit may write there
// and nowhere else new.
func TestHubCreateWithSocket(t *testing.T) {
	h, _ := fakeHubHost(t, ok, ok)
	h.SocketDir = func([]string) (string, string, error) { return "/run/postgresql", "postgres", nil }
	op := tunnel.DBProxyOp{Op: tunnel.DBProxyCreate, Port: 6432, Socket: true}
	if err := op.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := h.hubCreate(context.Background(), op, "admin@corp.example"); err != nil {
		t.Fatal(err)
	}
	c, _ := readHubConfig(h.path(6432, ".json"))
	if c.Socket != "/run/postgresql/.s.PGSQL.6432" {
		t.Errorf("socket = %q", c.Socket)
	}
	unit, _ := os.ReadFile(h.unitPath(6432))
	for _, want := range []string{"ReadWritePaths=/run/postgresql\n", "SupplementaryGroups=postgres\n", "ProtectSystem=strict"} {
		if !strings.Contains(string(unit), want) {
			t.Errorf("unit lacks %q", want)
		}
	}
}

// A directory only its owner may write cannot take the proxy's socket.
func TestFindSocketDirNeedsGroupWrite(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := findSocketDir([]string{dir}); err == nil {
		t.Error("a directory its group cannot write was accepted")
	}
	if _, _, err := findSocketDir([]string{filepath.Join(dir, "none")}); err == nil {
		t.Error("a missing directory was accepted")
	}
}

// Any-user routes are for this server's Postgres only, and need no role.
func TestAnyUserRouteValidation(t *testing.T) {
	for _, r := range []tunnel.DBProxyRoute{
		{Name: "crm", Host: "db1.internal", Database: "crm", AnyUser: true},
		{Name: "crm", Host: "127.0.0.1", Database: "crm", AnyUser: true, Role: "crm_app"},
	} {
		op := tunnel.DBProxyOp{Op: tunnel.DBProxyRouteAdd, Port: 6432, Route: &r}
		if err := op.Validate(); err == nil {
			t.Errorf("%+v was accepted", r)
		}
	}
	op := anyUserOp("crm")
	if op.NeedsPassword() || op.Route.SSLMode != tunnel.SSLDisable {
		t.Errorf("any-user add: needs password %v, TLS %q", op.NeedsPassword(), op.Route.SSLMode)
	}
}

// A per-database pool used to send every client to its own database
// whatever name the client asked for, because it pooled one Upstream for
// AnyDatabase: an application pointed at the wrong port got the wrong
// database under the right name. It now serves its database's name only.
func TestDBProxyPoolServesItsOwnDatabaseOnly(t *testing.T) {
	pc := dbproxyProxyConfig(dbproxyConfig{Database: "tickets", Role: "tickets_app", Listen: ":6433", MaxConns: 5, MaxClients: 10},
		"postgres://tickets_app:pw@127.0.0.1:5432/tickets", t.TempDir())
	if pc.Upstream != "" || len(pc.Routes) != 1 || pc.Routes[0].Database != "tickets" {
		t.Fatalf("routes = %+v, upstream %q; want one route for tickets", pc.Routes, pc.Upstream)
	}
	if pc.Routes[0].Database == pgproxy.AnyDatabase {
		t.Error("the pool still answers for any database")
	}
}

// TestHubAnyUserSignsInAsTheApplication is the server pool against a real
// Postgres: the proxy checks each application against Postgres through
// argus_auth.pgbouncer_lookup and signs in upstream as that same role, over
// TCP and over its unix socket, and refuses a role the lookup does not
// answer for.
func TestHubAnyUserSignsInAsTheApplication(t *testing.T) {
	dsn := os.Getenv("ARGUS_TEST_PG_SUPER_DSN")
	if dsn == "" {
		t.Skip("ARGUS_TEST_PG_SUPER_DSN not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	pgPort := mustPort(u.Host)
	super, err := wire.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := pgConnectConfig(t.Context(), super)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	setup := append([]string{
		`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'argus_people') THEN CREATE ROLE argus_people NOLOGIN; END IF; END $$`,
	}, tunnel.PoolerAppsSetupSQL()...)
	setup = append(setup, tunnel.PoolerAuthSetupSQL()...)
	setup = append(setup,
		`DROP DATABASE IF EXISTS anyuser_crm`, `DROP ROLE IF EXISTS anyuser_app`, `DROP ROLE IF EXISTS anyuser_other`, `DROP ROLE IF EXISTS anyuser_lookup`,
		`SET password_encryption = 'scram-sha-256'`,
		`CREATE ROLE anyuser_app LOGIN PASSWORD 'app-pw'`, `GRANT `+tunnel.PoolerAppsRole+` TO anyuser_app`,
		`CREATE ROLE anyuser_other LOGIN PASSWORD 'other-pw'`,
		`CREATE ROLE anyuser_lookup LOGIN PASSWORD 'look-pw'`, `GRANT `+tunnel.PoolerAuthRole+` TO anyuser_lookup`,
		`CREATE DATABASE anyuser_crm OWNER anyuser_app`)
	for _, q := range setup {
		if _, err := pgExec(t.Context(), admin, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxyPort := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	sockDir, err := os.MkdirTemp("", "pgsock")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)

	h := dbproxyHost{Root: t.TempDir(), Runtime: t.TempDir(), Executable: "/x", SignIn: pgSignIn, Free: portFree,
		Prove: proveServer, Push: pushHubSecrets, ProveLookup: proveLookup, SocketAnswers: socketAnswers,
		SocketDir: func([]string) (string, string, error) { return sockDir, "postgres", nil }}
	live := &liveHub{t: t, h: &h}
	h.Systemctl = live.systemctl
	t.Cleanup(func() { live.mu.Lock(); live.stopLocked(); live.mu.Unlock() })
	ctx := t.Context()
	do := func(op tunnel.DBProxyOp, pw string) tunnel.DBProxyResult {
		t.Helper()
		if err := op.Validate(); err != nil {
			t.Fatal(err)
		}
		return h.hubDo(ctx, op, "admin@corp.example", pw)
	}

	if res := do(tunnel.DBProxyOp{Op: tunnel.DBProxyCreate, Port: proxyPort, ClientTLS: true, Socket: true}, ""); !res.OK {
		t.Fatalf("create: %s", res.Error)
	}
	bad := tunnel.DBProxyOp{Op: tunnel.DBProxyLookupSet, Port: proxyPort,
		Lookup: &tunnel.DBProxyLookup{Role: "anyuser_other", Port: pgPort}}
	if res := do(bad, "other-pw"); res.OK || !strings.Contains(res.Error, "GRANT "+tunnel.PoolerAuthRole) {
		t.Errorf("a lookup role outside %s: %+v", tunnel.PoolerAuthRole, res)
	}
	set := tunnel.DBProxyOp{Op: tunnel.DBProxyLookupSet, Port: proxyPort,
		Lookup: &tunnel.DBProxyLookup{Role: "anyuser_lookup", Port: pgPort}}
	if res := do(set, "look-pw"); !res.OK {
		t.Fatalf("lookup: %s", res.Error)
	}
	add := tunnel.DBProxyOp{Op: tunnel.DBProxyRouteAdd, Port: proxyPort, Route: &tunnel.DBProxyRoute{
		Name: "crm", Host: "127.0.0.1", Port: pgPort, Database: "anyuser_crm", AnyUser: true, MaxConns: 2}}
	if res := do(add, ""); !res.OK {
		t.Fatalf("add: %s", res.Error)
	}

	app := hubConn(t, proxyPort, "anyuser_app", "app-pw", "crm")
	if got := scalar(t, app, "SELECT current_user || '@' || current_database()"); got != "anyuser_app@anyuser_crm" {
		t.Errorf("signed in upstream as %s, want the application's own role", got)
	}
	cfg, err := wire.ParseConfig("host=" + sockDir + " sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Port, cfg.User, cfg.Password, cfg.Database = uint16(proxyPort), "anyuser_app", "app-pw", "crm"
	viaSocket, err := pgConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("over the proxy's unix socket: %v", err)
	}
	defer viaSocket.Close(context.Background())
	if got := scalar(t, viaSocket, "SELECT current_user"); got != "anyuser_app" {
		t.Errorf("over the socket: %s", got)
	}

	for _, c := range []struct{ user, pw string }{{"anyuser_app", "wrong"}, {"anyuser_other", "other-pw"}} {
		cfg, _ := wire.ParseConfig("host=127.0.0.1 sslmode=require")
		cfg.Port, cfg.User, cfg.Password, cfg.Database = uint16(proxyPort), c.user, c.pw, "crm"
		if conn, err := pgConnectConfig(ctx, cfg); err == nil {
			conn.Close(context.Background())
			t.Errorf("%s with %q signed in", c.user, c.pw)
		}
	}

	list := do(tunnel.DBProxyOp{Op: tunnel.DBProxyList}, "")
	if len(list.Proxies) != 1 || list.Proxies[0].Lookup == nil || list.Proxies[0].Socket == "" {
		t.Fatalf("list: %+v", list)
	}
	if r := list.Proxies[0].Routes[0]; !r.AnyUser || r.Users != 1 || r.Total < 1 {
		t.Errorf("route as listed: %+v", r)
	}
	if res := do(tunnel.DBProxyOp{Op: tunnel.DBProxyLookupClear, Port: proxyPort}, ""); res.OK {
		t.Error("the lookup was cleared under an any-user database")
	}
}

// The databases a PgBouncer "*" reaches are read as the lookup role, which
// needs no grant for pg_database; templates and closed databases are left out.
func TestLookupDatabasesListsWhatApplicationsCanReach(t *testing.T) {
	dsn := os.Getenv("ARGUS_TEST_PG_SUPER_DSN")
	if dsn == "" {
		t.Skip("ARGUS_TEST_PG_SUPER_DSN not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := u.User.Password()
	names, err := lookupDatabases(t.Context(), tunnel.DBProxyLookup{Role: u.User.Username(), Port: mustPort(u.Host), Database: "postgres"}, pw, mustPort(u.Host))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(names, "postgres") || slices.Contains(names, "template0") || slices.Contains(names, "template1") {
		t.Errorf("databases = %v", names)
	}
	if _, err := lookupDatabases(t.Context(), tunnel.DBProxyLookup{Role: u.User.Username(), Port: mustPort(u.Host), Database: "postgres"}, "wrong", mustPort(u.Host)); err == nil {
		t.Error("a wrong password listed the databases")
	}
}

// Argus's own lookup: the SQL makes a role that signs in with the new
// password and may run the lookup, in a database that had none of it, and
// running it again only changes the password.
func TestOwnLookupSQLMakesARoleThatCanLookUp(t *testing.T) {
	dsn := os.Getenv("ARGUS_TEST_PG_SUPER_DSN")
	if dsn == "" {
		t.Skip("ARGUS_TEST_PG_SUPER_DSN not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	superPW, _ := u.User.Password()
	psql := func(sql string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-h", u.Hostname(), "-p", u.Port(),
			"-U", u.User.Username(), "-d", "postgres")
		cmd.Env = append(os.Environ(), "PGPASSWORD="+superPW)
		cmd.Stdin = strings.NewReader(sql)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("psql: %v: %s", err, out)
		}
	}
	for range 2 {
		pw, _ := sessionPassword()
		v, err := scramVerifier(pw)
		if err != nil {
			t.Fatal(err)
		}
		psql(ownLookupSQL(v))
		l := tunnel.DBProxyLookup{Role: tunnel.DBProxyOwnLookupRole, Port: mustPort(u.Host), Database: "postgres"}
		if err := proveLookup(t.Context(), l, pw); err != nil {
			t.Fatal(err)
		}
	}
}
