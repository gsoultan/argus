//go:build linux

package agent

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gsoultan/caduceus"
	"github.com/gsoultan/caduceus/wire"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
	ARGUS_TEST_PG_SUPER_DSN=postgres://postgres:postgres@127.0.0.1:55432/postgres?sslmode=disable \
	ARGUS_TEST_PG_REPLICA_ADDR=127.0.0.1:55433 \
	  go test -run Hub ./internal/agent/
*/

// fakeHubHost is a server in a temporary directory whose systemctl is
// recorded and whose sign-ins are answered by prove and through.
func fakeHubHost(t *testing.T, prove func(server, pw string) error, through func(database, pw string) error) (dbproxyHost, *[]string) {
	t.Helper()
	h, calls := fakePoolHost(t, func(int, string) error { return nil })
	h.Prove = func(_ context.Context, _ hubRoute, server, pw, _ string) error { return prove(server, pw) }
	h.SignIn = func(_ context.Context, _ int, _, pw, database string, _ int) error { return through(database, pw) }
	h.Push = func(context.Context, string, hubSecrets) error { return errors.New("not running") }
	record := h.Systemctl
	h.Systemctl = func(ctx context.Context, args ...string) error {
		if args[0] == "restart" {
			fakeHubStats(t, h, 6432)
		}
		return record(ctx, args...)
	}
	return h, calls
}

// fakeHubStats answers on a proxy's stats socket as a started one would.
func fakeHubStats(t *testing.T, h dbproxyHost, port int) {
	t.Helper()
	path := h.statsPath(port)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte(`{"clients":0,"startedAt":"","routes":[]}` + "\n"))
			c.Close()
		}
	}()
}

func ok(string, string) error { return nil }

func addOp(name string) tunnel.DBProxyOp {
	op := tunnel.DBProxyOp{Op: tunnel.DBProxyRouteAdd, Port: 6432, Route: &tunnel.DBProxyRoute{
		Name: name, Host: "db1.internal", Database: "shop", Role: "shop_app", Replicas: []string{"db2.internal:5432"}}}
	if err := op.Validate(); err != nil {
		panic(err)
	}
	return op
}

func createHub(t *testing.T, h dbproxyHost, tls bool) {
	t.Helper()
	op := tunnel.DBProxyOp{Op: tunnel.DBProxyCreate, Port: 6432, ClientTLS: tls}
	if err := op.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := h.hubCreate(context.Background(), op, "admin@corp.example"); err != nil {
		t.Fatalf("hubCreate: %v", err)
	}
}

// A proxy is created with its secrets readable by root alone and nothing
// running: pgproxy has nothing to serve until the first database.
func TestHubCreateWritesFilesAndStartsNothing(t *testing.T) {
	h, calls := fakeHubHost(t, ok, ok)
	createHub(t, h, true)
	for ext, want := range map[string]os.FileMode{".json": 0o644, ".secrets": 0o600, ".tls.crt": 0o644, ".tls.key": 0o600} {
		fi, err := os.Stat(h.path(6432, ext))
		if err != nil {
			t.Fatalf("%s: %v", ext, err)
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s is %v, want %v", ext, fi.Mode().Perm(), want)
		}
	}
	unit, _ := os.ReadFile(h.unitPath(6432))
	for _, want := range []string{"DynamicUser=yes", "LoadCredential=secrets:/etc/argus/dbproxy/6432.secrets",
		"LoadCredential=tlskey:/etc/argus/dbproxy/6432.tls.key", "ProtectSystem=strict", "RuntimeDirectoryMode=0700"} {
		if !strings.Contains(string(unit), want) {
			t.Errorf("unit lacks %q", want)
		}
	}
	if got := strings.Join(*calls, "; "); got != "daemon-reload" {
		t.Errorf("systemctl: %s, want only a daemon-reload", got)
	}
	if err := h.hubCreate(context.Background(), tunnel.DBProxyOp{Op: tunnel.DBProxyCreate, Port: 6432, MaxClients: 5}, "x"); err == nil {
		t.Error("a second proxy on the same port was accepted")
	}
}

// A database is proved on every one of its servers before anything is
// written, and the password lands in the root-only file alone.
func TestHubAddProvesEveryServerAndKeepsThePasswordSecret(t *testing.T) {
	var proved []string
	h, calls := fakeHubHost(t, func(server, _ string) error { proved = append(proved, server); return nil }, ok)
	createHub(t, h, false)
	*calls = nil
	applied, err := h.hubRoute(context.Background(), addOp("shop"), "s3cret-pw")
	if err != nil {
		t.Fatalf("hubRoute: %v", err)
	}
	if applied != "restart" {
		t.Errorf("applied %q, want the proxy started for its first database", applied)
	}
	if strings.Join(proved, ",") != "db1.internal:5432,db2.internal:5432" {
		t.Errorf("proved %v, want the primary and the replica", proved)
	}
	for _, p := range []string{h.path(6432, ".json"), h.unitPath(6432)} {
		b, _ := os.ReadFile(p)
		if strings.Contains(string(b), "s3cret-pw") {
			t.Errorf("%s holds the password", filepath.Base(p))
		}
	}
	s, _ := readHubSecrets(h.path(6432, ".secrets"))
	if s.Passwords["shop"] != "s3cret-pw" {
		t.Errorf("secrets = %v", s)
	}
	c, _ := readHubConfig(h.path(6432, ".json"))
	if len(c.Routes) != 1 || c.Routes[0].ReadName != "shop_ro" || c.Routes[0].ReadMaxConns != tunnel.PoolMaxConnsDefault {
		t.Errorf("routes = %+v, want shop with a read name shop_ro", c.Routes)
	}
	if got := strings.Join(*calls, "; "); got != "daemon-reload; enable argus-dbproxy-6432.service; restart argus-dbproxy-6432.service" {
		t.Errorf("systemctl: %s", got)
	}
}

// A server that refuses the password stops the add before anything is
// written, and names the server.
func TestHubAddRefusedUpstreamWritesNothing(t *testing.T) {
	h, _ := fakeHubHost(t, func(server, _ string) error {
		if server == "db2.internal:5432" {
			return errors.New("password authentication failed")
		}
		return nil
	}, ok)
	createHub(t, h, false)
	before, _ := os.ReadFile(h.path(6432, ".json"))
	_, err := h.hubRoute(context.Background(), addOp("shop"), "pw")
	if err == nil || !strings.Contains(err.Error(), "db2.internal:5432") {
		t.Fatalf("err = %v, want the replica named", err)
	}
	after, _ := os.ReadFile(h.path(6432, ".json"))
	if string(before) != string(after) {
		t.Error("the config changed for a database whose replica refused the password")
	}
	s, _ := readHubSecrets(h.path(6432, ".secrets"))
	if len(s.Passwords) != 0 {
		t.Errorf("a refused password was kept: %v", s.Passwords)
	}
}

// A proxy that starts but cannot be signed in through is put back.
func TestHubAddPutsBackWhatDoesNotWork(t *testing.T) {
	h, calls := fakeHubHost(t, ok, func(string, string) error { return errors.New("connection refused") })
	createHub(t, h, false)
	_, err := h.hubRoute(context.Background(), addOp("shop"), "pw")
	if err == nil || !strings.Contains(err.Error(), "put back") {
		t.Fatalf("err = %v", err)
	}
	c, _ := readHubConfig(h.path(6432, ".json"))
	if len(c.Routes) != 0 {
		t.Errorf("routes = %+v after a failed add", c.Routes)
	}
	if last := (*calls)[len(*calls)-1]; last != "disable --now argus-dbproxy-6432.service" {
		t.Errorf("last systemctl = %q, want the empty proxy stopped again", last)
	}
}

func TestPlanHubRoute(t *testing.T) {
	base := hubConfig{Kind: dbproxyHubKind, Port: 6432, Listen: ":6432", MaxClients: 10, Routes: []hubRoute{
		{Name: "shop", Host: "db1", Port: 5432, Database: "shop", Role: "app", SSLMode: "require", MaxConns: 10,
			Replicas: []string{"db2:5432"}, ReadName: "shop_ro", ReadMaxConns: 10},
		{Name: "billing", Host: "db3", Port: 5432, Database: "billing", Role: "app", SSLMode: "require", MaxConns: 10},
	}}
	secrets := hubSecrets{Passwords: map[string]string{"shop": "pw1", "billing": "pw1"}}
	add := func(name, role, readName string) tunnel.DBProxyOp {
		op := tunnel.DBProxyOp{Op: tunnel.DBProxyRouteAdd, Port: 6432, Route: &tunnel.DBProxyRoute{Name: name, Host: "db9", Database: "x",
			Role: role, ReadName: readName, Replicas: []string{"db8:5432"}}}
		if err := op.Validate(); err != nil {
			t.Fatal(err)
		}
		return op
	}
	for _, tc := range []struct {
		name string
		op   tunnel.DBProxyOp
		pw   string
		want string
	}{
		{"a name taken", add("shop", "other", ""), "pw", "already has a database shop"},
		{"a read name taken by a name", add("x", "other", "billing"), "pw", "already reach billing"},
		{"a name taken by a read name", add("shop_ro", "other", ""), "pw", "already reach shop_ro"},
		{"a second password for a role", add("new", "app", ""), "pw2", "one password per role"},
		{"no password", add("new", "other", ""), "", "password is needed"},
		{"a line break", add("new", "other", ""), "a\nb", "line break"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := planHubRoute(base, secrets, tc.op, tc.pw); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}

	t.Run("the same password for a role", func(t *testing.T) {
		next, s, prove, err := planHubRoute(base, secrets, add("new", "app", ""), "pw1")
		if err != nil || len(next.Routes) != 3 || s.Passwords["new"] != "pw1" || strings.Join(prove, ",") != "new" {
			t.Fatalf("%v %+v %v %v", err, next.Routes, s, prove)
		}
	})
	t.Run("a new password reaches every route of the role", func(t *testing.T) {
		op := tunnel.DBProxyOp{Op: tunnel.DBProxyRouteEdit, Port: 6432, NewPassword: true, Route: &tunnel.DBProxyRoute{Name: "shop"}}
		_, s, prove, err := planHubRoute(base, secrets, op, "pw2")
		if err != nil || s.Passwords["shop"] != "pw2" || s.Passwords["billing"] != "pw2" || len(prove) != 2 {
			t.Fatalf("%v %v %v", err, s, prove)
		}
	})
	t.Run("removing the replicas removes the read name", func(t *testing.T) {
		op := tunnel.DBProxyOp{Op: tunnel.DBProxyRouteEdit, Port: 6432, Route: &tunnel.DBProxyRoute{Name: "shop", ReplicasSet: true}}
		next, _, prove, err := planHubRoute(base, secrets, op, "")
		if err != nil || next.Routes[0].ReadName != "" || len(next.Routes[0].Replicas) != 0 || len(prove) != 1 {
			t.Fatalf("%v %+v %v", err, next.Routes[0], prove)
		}
	})
	t.Run("a size alone is not proved", func(t *testing.T) {
		op := tunnel.DBProxyOp{Op: tunnel.DBProxyRouteEdit, Port: 6432, Route: &tunnel.DBProxyRoute{Name: "shop", MaxConns: 30}}
		next, _, prove, err := planHubRoute(base, secrets, op, "")
		if err != nil || next.Routes[0].MaxConns != 30 || len(prove) != 0 {
			t.Fatalf("%v %+v %v", err, next.Routes[0], prove)
		}
	})
	t.Run("removing", func(t *testing.T) {
		op := tunnel.DBProxyOp{Op: tunnel.DBProxyRouteRemove, Port: 6432, Route: &tunnel.DBProxyRoute{Name: "billing"}}
		next, s, _, err := planHubRoute(base, secrets, op, "")
		if err != nil || len(next.Routes) != 1 || s.Passwords["billing"] != "" {
			t.Fatalf("%v %+v %v", err, next.Routes, s)
		}
		if len(base.Routes) != 2 {
			t.Error("planning changed the config it was given")
		}
	})
}

// A pool's port is not a proxy's: deleting one from the server tab must
// not take a database's pool away.
func TestHubDeleteRefusesAPool(t *testing.T) {
	h, _ := fakeHubHost(t, ok, ok)
	if err := h.setup(context.Background(), poolDB, tunnel.PGPoolSpec{Port: 6433, Role: "app", Password: "pw", MaxConns: 2, MaxClients: 2}, "x"); err != nil {
		t.Fatal(err)
	}
	if err := h.hubDelete(context.Background(), 6433); err == nil || !strings.Contains(err.Error(), "Pooling panel") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(h.path(6433, ".json")); err != nil {
		t.Error("the pool's files were removed")
	}
}

// liveHub is a fake systemd that runs the real proxy in-process.
type liveHub struct {
	t      *testing.T
	h      *dbproxyHost
	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan error
}

func (l *liveHub) systemctl(_ context.Context, args ...string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case args[0] == "restart":
		l.stopLocked()
		port, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(args[1], "argus-dbproxy-"), ".service"))
		creds := l.t.TempDir()
		b, err := os.ReadFile(l.h.path(port, ".secrets"))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(creds, "secrets"), b, 0o600); err != nil {
			return err
		}
		if key, err := os.ReadFile(l.h.path(port, ".tls.key")); err == nil {
			if err := os.WriteFile(filepath.Join(creds, "tlskey"), key, 0o600); err != nil {
				return err
			}
		}
		runtime := filepath.Join(l.h.Runtime, "argus-dbproxy-"+strconv.Itoa(port))
		if err := os.MkdirAll(runtime, 0o700); err != nil {
			return err
		}
		ctx, cancel := context.WithCancel(context.Background())
		l.cancel, l.done = cancel, make(chan error, 1)
		go func() { l.done <- runHub(ctx, l.h.path(port, ".json"), creds, runtime) }()
	case args[0] == "disable" || args[0] == "stop":
		l.stopLocked()
	}
	return nil
}

func (l *liveHub) stopLocked() {
	if l.cancel == nil {
		return
	}
	l.cancel()
	select {
	case err := <-l.done:
		if err != nil {
			l.t.Errorf("the proxy ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		l.t.Error("the proxy did not stop within 10s")
	}
	l.cancel = nil
}

// TestHubRunsAPrimaryAndItsReplica is the whole loop against a real primary
// and a streaming replica: create, add a database with its replica, write
// through its name, read through its read name from the replica, change it
// live without dropping a client, remove it.
func TestHubRunsAPrimaryAndItsReplica(t *testing.T) {
	dsn, replica := os.Getenv("ARGUS_TEST_PG_SUPER_DSN"), os.Getenv("ARGUS_TEST_PG_REPLICA_ADDR")
	if dsn == "" || replica == "" {
		t.Skip("ARGUS_TEST_PG_SUPER_DSN and ARGUS_TEST_PG_REPLICA_ADDR not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := u.User.Password()
	host, portText, _ := net.SplitHostPort(u.Host)
	port, _ := strconv.Atoi(portText)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxyPort := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	h := dbproxyHost{Root: t.TempDir(), Runtime: t.TempDir(), Executable: "/x", SignIn: pgSignIn, Free: portFree,
		Prove: proveServer, Push: pushHubSecrets}
	live := &liveHub{t: t, h: &h}
	h.Systemctl = live.systemctl
	t.Cleanup(func() { live.mu.Lock(); live.stopLocked(); live.mu.Unlock() })
	ctx := t.Context()

	create := tunnel.DBProxyOp{Op: tunnel.DBProxyCreate, Port: proxyPort, ClientTLS: true}
	if err := create.Validate(); err != nil {
		t.Fatal(err)
	}
	if res := h.hubDo(ctx, create, "admin@corp.example", ""); !res.OK {
		t.Fatalf("create: %s", res.Error)
	}
	add := tunnel.DBProxyOp{Op: tunnel.DBProxyRouteAdd, Port: proxyPort, Route: &tunnel.DBProxyRoute{Name: "shop",
		Host: replica[:strings.LastIndex(replica, ":")], Port: mustPort(replica), Database: strings.TrimPrefix(u.Path, "/"),
		Role: u.User.Username(), SSLMode: tunnel.SSLDisable, MaxConns: 3, Replicas: []string{net.JoinHostPort(host, strconv.Itoa(port))}}}
	if err := add.Validate(); err != nil {
		t.Fatal(err)
	}
	res := h.hubDo(ctx, add, "admin@corp.example", pw)
	if !res.OK {
		t.Fatalf("add: %s", res.Error)
	}

	writer := hubConn(t, proxyPort, u.User.Username(), pw, "shop")
	reader := hubConn(t, proxyPort, u.User.Username(), pw, "shop_ro")
	if got := scalar(t, writer, "SELECT pg_is_in_recovery()::text"); got != "false" {
		t.Errorf("shop reached a server in recovery: %s", got)
	}
	if got := scalar(t, reader, "SELECT pg_is_in_recovery()::text"); got != "true" {
		t.Errorf("shop_ro reached the primary: %s", got)
	}

	// A size change is live: the clients already connected keep working.
	edit := tunnel.DBProxyOp{Op: tunnel.DBProxyRouteEdit, Port: proxyPort, Route: &tunnel.DBProxyRoute{Name: "shop", MaxConns: 5}}
	if err := edit.Validate(); err != nil {
		t.Fatal(err)
	}
	if res := h.hubDo(ctx, edit, "admin@corp.example", ""); !res.OK || res.Applied != "live" {
		t.Fatalf("edit: %+v", res)
	}
	if got := scalar(t, writer, "SELECT 'still here'"); got != "still here" {
		t.Errorf("a connected client was dropped by a live change: %s", got)
	}

	list := h.hubDo(ctx, tunnel.DBProxyOp{Op: tunnel.DBProxyList}, "", "")
	if len(list.Proxies) != 1 || !list.Proxies[0].Running || len(list.Proxies[0].Routes) != 1 {
		t.Fatalf("list: %+v", list)
	}
	r := list.Proxies[0].Routes[0]
	if r.MaxConns != 5 || r.Read == nil || len(r.Servers) != 2 {
		t.Errorf("route as listed: %+v", r)
	}
	for _, s := range r.Servers {
		if s.Address == replica && s.Role != "standby" {
			t.Errorf("the replica is listed as %q", s.Role)
		}
	}

	remove := tunnel.DBProxyOp{Op: tunnel.DBProxyRouteRemove, Port: proxyPort, Route: &tunnel.DBProxyRoute{Name: "shop"}}
	if res := h.hubDo(ctx, remove, "admin@corp.example", ""); !res.OK || res.Applied != "stopped" {
		t.Fatalf("remove: %+v", res)
	}
	if res := h.hubDo(ctx, tunnel.DBProxyOp{Op: tunnel.DBProxyDelete, Port: proxyPort}, "admin@corp.example", ""); !res.OK || len(res.Proxies) != 0 {
		t.Fatalf("delete: %+v", res)
	}
}

func mustPort(address string) int {
	_, p, _ := net.SplitHostPort(address)
	n, _ := strconv.Atoi(p)
	return n
}

// hubConn is an application's connection through the proxy, over its TLS.
func hubConn(t *testing.T, port int, user, pw, database string) *caduceus.Conn {
	t.Helper()
	cfg, err := wire.ParseConfig("host=127.0.0.1 sslmode=require")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Port, cfg.User, cfg.Password, cfg.Database = uint16(port), user, pw, database
	c, err := pgConnectConfig(t.Context(), cfg)
	if err != nil {
		t.Fatalf("connecting through the proxy to %s: %v", database, err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func scalar(t *testing.T, c *caduceus.Conn, sql string) string {
	t.Helper()
	var s string
	if err := c.QueryRow(t.Context(), sql).Scan(&s); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return s
}
