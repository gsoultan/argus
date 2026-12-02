//go:build linux

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// fakeStats answers a pool's stats socket in the host's runtime directory,
// with whatever the test last set.
type fakeStats struct {
	mu sync.Mutex
	st dbproxyStats
}

func (f *fakeStats) set(change func(*dbproxyStats)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(&f.st)
}

func serveFakeStats(t *testing.T, h dbproxyHost, port int, st dbproxyStats) *fakeStats {
	t.Helper()
	path := h.statsPath(port)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	f := &fakeStats{st: st}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			_ = json.NewEncoder(c).Encode(f.st)
			f.mu.Unlock()
			c.Close()
		}
	}()
	return f
}

// installedPool is a pool set up on h for poolDB, on port 6433, with 20
// server connections and 500 application connections.
func installedPool(t *testing.T, h dbproxyHost) {
	t.Helper()
	spec := tunnel.PGPoolSpec{Port: 6433, Role: "shop_app", Password: "old-pw", MaxConns: 20, MaxClients: 500}
	if err := h.setup(context.Background(), poolDB, spec, "dba@corp.example"); err != nil {
		t.Fatalf("setup: %v", err)
	}
}

func poolFileText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A new server connection count on a pool that can reload is applied live:
// the unit is reloaded, not restarted, so no application is disconnected,
// and the secrets are left as they were.
func TestDBProxyEditResizesLive(t *testing.T) {
	h, calls := fakePoolHost(t, func(int, string) error { return nil })
	installedPool(t, h)
	upstream := poolFileText(t, h.path(6433, ".upstream"))
	stats := serveFakeStats(t, h, 6433, dbproxyStats{Reloadable: true, MaxConns: 20, Reloads: 3})
	inner := h.Systemctl
	h.Systemctl = func(ctx context.Context, args ...string) error {
		if args[0] == "reload" {
			stats.set(func(s *dbproxyStats) { s.MaxConns, s.Reloads = 32, 4 })
		}
		return inner(ctx, args...)
	}
	*calls = nil

	tag, err := h.edit(context.Background(), poolDB, tunnel.PGPoolSpec{Port: 6433, MaxConns: 32})
	if err != nil || tag != "POOL RELOAD" {
		t.Fatalf("edit = %q, %v", tag, err)
	}
	if got := strings.Join(*calls, "; "); got != "daemon-reload; reload argus-dbproxy-6433.service" {
		t.Errorf("systemctl: %s", got)
	}
	c, _ := readDBProxyConfig(h.path(6433, ".json"))
	if c.MaxConns != 32 || c.MaxClients != 500 || c.CreatedBy != "dba@corp.example" {
		t.Errorf("config after the edit: %+v", c)
	}
	if !strings.Contains(poolFileText(t, h.unitPath(6433)), "ExecReload=/bin/kill -HUP $MAINPID") {
		t.Error("the unit cannot be reloaded")
	}
	if poolFileText(t, h.path(6433, ".upstream")) != upstream {
		t.Error("an edit without a password rewrote the upstream credential")
	}
}

// A pool started by an older agent dies of SIGHUP rather than reloading,
// and systemd does not restart a pool that exited on it. So it is
// restarted instead, never sent a reload it cannot take.
func TestDBProxyEditRestartsAPoolThatCannotReload(t *testing.T) {
	h, calls := fakePoolHost(t, func(int, string) error { return nil })
	installedPool(t, h)
	stats := serveFakeStats(t, h, 6433, dbproxyStats{})
	inner := h.Systemctl
	h.Systemctl = func(ctx context.Context, args ...string) error {
		if args[0] == "restart" {
			stats.set(func(s *dbproxyStats) { *s = dbproxyStats{Reloadable: true, MaxConns: 32} })
		}
		return inner(ctx, args...)
	}
	*calls = nil

	tag, err := h.edit(context.Background(), poolDB, tunnel.PGPoolSpec{Port: 6433, MaxConns: 32})
	if err != nil || tag != "POOL RESTART" {
		t.Fatalf("edit = %q, %v", tag, err)
	}
	if got := strings.Join(*calls, "; "); got != "daemon-reload; restart argus-dbproxy-6433.service" {
		t.Errorf("systemctl: %s", got)
	}
}

// Application connections are the listener's, and the password reaches the
// pool only at start, so either is a restart even on a pool that reloads.
// A new password is proved against Postgres before anything is written, and
// through the pool after.
func TestDBProxyEditRestartsForClientsAndPassword(t *testing.T) {
	var signIns []int
	h, calls := fakePoolHost(t, func(port int, pw string) error {
		signIns = append(signIns, port)
		if pw != "new-pw" && pw != "old-pw" {
			return errors.New("password authentication failed")
		}
		return nil
	})
	installedPool(t, h)
	stats := serveFakeStats(t, h, 6433, dbproxyStats{Reloadable: true, MaxConns: 20})
	inner := h.Systemctl
	h.Systemctl = func(ctx context.Context, args ...string) error {
		if args[0] == "restart" {
			stats.set(func(s *dbproxyStats) { s.Reloads = 0 })
		}
		return inner(ctx, args...)
	}

	*calls, signIns = nil, nil
	if _, err := h.edit(context.Background(), poolDB, tunnel.PGPoolSpec{Port: 6433, Password: "wrong"}); err == nil || !strings.Contains(err.Error(), "refused shop_app") {
		t.Fatalf("a wrong password: %v", err)
	}
	if len(*calls) != 0 || strings.Contains(poolFileText(t, h.path(6433, ".upstream")), "wrong") {
		t.Fatalf("a refused password changed the pool: %v", *calls)
	}

	tag, err := h.edit(context.Background(), poolDB, tunnel.PGPoolSpec{Port: 6433, MaxClients: 900, Password: "new-pw"})
	if err != nil || tag != "POOL RESTART" {
		t.Fatalf("edit = %q, %v", tag, err)
	}
	if !strings.Contains(poolFileText(t, h.path(6433, ".upstream")), "shop_app:new-pw@") {
		t.Error("the upstream credential still has the old password")
	}
	if !strings.Contains(poolFileText(t, h.unitPath(6433)), "LimitNOFILE=1176") {
		t.Error("the unit's descriptor limit does not follow the new application connection count")
	}
	if len(signIns) < 2 || signIns[len(signIns)-1] != 6433 {
		t.Errorf("sign-ins: %v; want Postgres first, then the pool's port", signIns)
	}
}

// A pool that does not take the change is put back as it was: the old
// config, and a restart on it.
func TestDBProxyEditPutsBackWhatFailed(t *testing.T) {
	h, calls := fakePoolHost(t, func(int, string) error { return nil })
	installedPool(t, h)
	before := poolFileText(t, h.path(6433, ".json"))
	stats := serveFakeStats(t, h, 6433, dbproxyStats{Reloadable: true, MaxConns: 20, Reloads: 1})
	inner := h.Systemctl
	h.Systemctl = func(ctx context.Context, args ...string) error {
		if args[0] == "reload" {
			stats.set(func(s *dbproxyStats) { s.Reloads, s.ReloadError = 2, "pgproxy: no" })
		}
		return inner(ctx, args...)
	}
	*calls = nil

	_, err := h.edit(context.Background(), poolDB, tunnel.PGPoolSpec{Port: 6433, MaxConns: 40})
	if err == nil || !strings.Contains(err.Error(), "pgproxy: no") || !strings.Contains(err.Error(), "put back") {
		t.Fatalf("err = %v", err)
	}
	if poolFileText(t, h.path(6433, ".json")) != before {
		t.Error("the config was not put back")
	}
	if got := strings.Join(*calls, "; "); !strings.HasSuffix(got, "daemon-reload; restart argus-dbproxy-6433.service") {
		t.Errorf("systemctl: %s", got)
	}
}

func TestDBProxyEditRefuses(t *testing.T) {
	h, calls := fakePoolHost(t, func(int, string) error { return nil })
	installedPool(t, h)
	*calls = nil
	cases := []struct {
		name string
		db   tunnel.GrantDB
		spec tunnel.PGPoolSpec
		want string
	}{
		{"no pool on the port", poolDB, tunnel.PGPoolSpec{Port: 6499, MaxConns: 5}, "no pool listens"},
		{"another database's pool", tunnel.GrantDB{Name: "billing", Port: 5432}, tunnel.PGPoolSpec{Port: 6433, MaxConns: 5}, "for shop, not billing"},
		{"the sizes it has", poolDB, tunnel.PGPoolSpec{Port: 6433, MaxConns: 20, MaxClients: 500}, "nothing to change"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := h.edit(context.Background(), c.db, c.spec); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
	if len(*calls) != 0 {
		t.Errorf("a refused edit ran systemctl: %v", *calls)
	}
}

func TestPGPoolEditValidationAndText(t *testing.T) {
	op := tunnel.PGAdminOp{Kind: tunnel.AdminPoolingEdit, Pool: &tunnel.PGPoolSpec{Port: 6433, MaxConns: 24, Password: "s3cret"}}
	if err := tunnel.ValidatePGPool(&op); err != nil {
		t.Fatal(err)
	}
	text := tunnel.PGPoolText(op, "shop")
	if strings.Contains(text, "s3cret") || text != "-- argus-dbproxy: change the pool on port 6433 to up to 24 server connections, the role's new password" {
		t.Errorf("text: %s", text)
	}
	for _, bad := range []tunnel.PGPoolSpec{{Port: 6433}, {Port: 6433, MaxConns: 501}, {Port: 6433, MaxClients: -1}, {Port: 22, MaxConns: 5}} {
		o := tunnel.PGAdminOp{Kind: tunnel.AdminPoolingEdit, Pool: &bad}
		if tunnel.ValidatePGPool(&o) == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

// A reload's outcome is visible by the time its count is.
func TestDBProxyStateRecordsReloads(t *testing.T) {
	var s dbproxyState
	s.maxConns.Store(20)
	s.reloaded(dbproxyConfig{MaxConns: 32}, nil)
	if s.maxConns.Load() != 32 || s.reloads.Load() != 1 || s.reloadError() != "" {
		t.Fatalf("after a reload: %d, %d, %q", s.maxConns.Load(), s.reloads.Load(), s.reloadError())
	}
	s.reloaded(dbproxyConfig{MaxConns: 99}, errors.New("refused"))
	if s.maxConns.Load() != 32 || s.reloads.Load() != 2 || s.reloadError() != "refused" {
		t.Fatalf("after a failed reload: %d, %d, %q", s.maxConns.Load(), s.reloads.Load(), s.reloadError())
	}
}

func init() { awaitTimeout = 3 * time.Second }

// The sizes a pool is suggested from are read without privileges beyond a
// login, and reserved_connections, which Postgres 15 and older lack, is
// read as none.
func TestPoolSizingReadsAPostgres(t *testing.T) {
	dsn := os.Getenv("ARGUS_TEST_PG_SUPER_DSN")
	if dsn == "" {
		t.Skip("ARGUS_TEST_PG_SUPER_DSN is not set")
	}
	conn, err := pgConnect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.WithoutCancel(t.Context()))
	got := (&pgSession{conn: conn}).poolSizing(t.Context())
	if got == nil {
		t.Fatal("no sizing")
	}
	if got.CPUs < 1 || got.MaxConnections < 1 || got.Reserved < 0 || got.InUse < 1 || got.OnDatabase < 1 || got.OnDatabase > got.InUse {
		t.Errorf("sizing: %+v", got)
	}
}
