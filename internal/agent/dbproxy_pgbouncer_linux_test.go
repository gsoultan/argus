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
	"sync"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// bouncerHost is a server with a PgBouncer on 6432 run by pgbouncer.service,
// whose systemctl starts and stops it, and the pools, as a server would.
type bouncerHost struct {
	h     dbproxyHost
	mu    sync.Mutex
	up    bool // PgBouncer listens on 6432
	calls []string
	stats map[int]net.Listener
	// failStart makes a pool's restart start nothing.
	failStart bool
	// busy is a transaction PgBouncer waits for: SIGINT, its safe
	// shutdown, and Debian's stop do not end it. stopping is PgBouncer
	// 1.23 and later in that safe shutdown: it has closed its port and told
	// systemd it is stopping (deactivating), but it still runs.
	busy, stopping bool
}

func newBouncerHost(t *testing.T) *bouncerHost {
	t.Helper()
	b := &bouncerHost{up: true, stats: map[int]net.Listener{}}
	h, _ := fakePoolHost(t, func(int, string) error { return nil })
	h.Prove = func(context.Context, hubRoute, string, string, string) error { return nil }
	h.Push = func(context.Context, string, hubSecrets) error { return nil }
	// Postgres is at max_connections while PgBouncer runs: only a
	// superuser's reserved slot is free, so Argus's own lookup role is
	// refused until PgBouncer lets its connections go. That is how Replace
	// failed on a real server, listing the databases "*" reaches.
	full := func(l tunnel.DBProxyLookup) error {
		b.mu.Lock()
		defer b.mu.Unlock()
		if l.Role == tunnel.DBProxyOwnLookupRole && b.up {
			return errors.New("remaining connection slots are reserved for roles with the SUPERUSER attribute")
		}
		return nil
	}
	h.ProveLookup = func(_ context.Context, l tunnel.DBProxyLookup, _ string) error { return full(l) }
	h.Databases = func(_ context.Context, l tunnel.DBProxyLookup, pw string, port int) ([]string, error) {
		if err := full(l); err != nil {
			return nil, err
		}
		if !(l.Role == "pgbouncer_auth" && pw == "auth-pw" || l.Role == tunnel.DBProxyOwnLookupRole && pw == "own-pw") || port != 5432 {
			return nil, errors.New("refused")
		}
		return []string{"crm", "postgres", "shop", "bad name"}, nil
	}
	h.OwnLookup = func(_ context.Context, port int, _ []string, _ bool) (ownLookupMade, error) {
		// Made, and the databases listed, as postgres in a reserved slot.
		return ownLookupMade{Lookup: tunnel.DBProxyLookup{Role: tunnel.DBProxyOwnLookupRole, Port: port, Database: "postgres"},
			Password: "own-pw", Databases: []string{"crm", "postgres", "shop", "bad name"}}, nil
	}
	h.SocketDir = func(dirs []string) (string, string, error) { return dirs[0], "postgres", nil }
	h.SocketAnswers = func(string) bool { return true }
	h.UnitOf = func(string) string { return "pgbouncer.service" }
	h.Bouncers = func() []pgBouncerSeen {
		return []pgBouncerSeen{{Config: "/etc/pgbouncer/pgbouncer.ini", Port: 6432, Socket: "/var/run/postgresql", AuthType: "scram-sha-256",
			AuthUser: "pgbouncer_auth", PoolMode: "transaction", Pid: "42", Settings: map[string]string{"default_pool_size": "25"},
			DatabasePools: map[string]map[string]string{"crm": {"pool_size": "10", "pool_mode": "session"}},
			Targets: []tunnel.PoolerTarget{
				{Name: "crm", Host: "127.0.0.1", Port: 5432, DBName: "crm"},
				{Name: "tickets", Port: 5432},
				{Name: "reports", Host: "db2.internal", Port: 5432},
				{Name: "*", Host: "127.0.0.1", Port: 5432},
			}}}
	}
	h.Free = func(port int) bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return port != 6432 || !b.up || b.stopping
	}
	h.ActiveState = func(context.Context, string) string {
		b.mu.Lock()
		defer b.mu.Unlock()
		switch {
		case b.stopping:
			return "deactivating"
		case b.up:
			return "active"
		}
		return "inactive"
	}
	h.Systemctl = func(_ context.Context, args ...string) error {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.calls = append(b.calls, strings.Join(args, " "))
		unit := args[len(args)-1]
		switch {
		case unit == "pgbouncer.service" && b.busy && (args[0] == "stop" || args[1] == "--signal=SIGINT"):
			if args[0] == "stop" {
				return errors.New("systemctl stop pgbouncer.service: timed out")
			}
			b.stopping = true
		case unit == "pgbouncer.service" && (args[0] == "kill" || args[0] == "stop"):
			b.up, b.busy, b.stopping = false, false, false
		case unit == "pgbouncer.service" && args[0] == "start":
			b.up = true
		case args[0] == "restart" && !b.failStart:
			port, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(unit, "argus-dbproxy-"), ".service"))
			b.listen(t, port)
		case args[0] == "disable" && len(args) == 3:
			port, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(unit, "argus-dbproxy-"), ".service"))
			if ln := b.stats[port]; ln != nil {
				ln.Close()
				delete(b.stats, port)
			}
		}
		return nil
	}
	b.h = h
	t.Cleanup(func() {
		for _, ln := range b.stats {
			ln.Close()
		}
	})
	return b
}

// listen answers on a pool's stats socket as a started one would.
func (b *bouncerHost) listen(t *testing.T, port int) {
	if old := b.stats[port]; old != nil {
		old.Close()
	}
	path := b.h.statsPath(port)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	b.stats[port] = ln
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

func (b *bouncerHost) do(t *testing.T, op tunnel.DBProxyOp, pw string) tunnel.DBProxyResult {
	t.Helper()
	if err := op.Validate(); err != nil {
		t.Fatal(err)
	}
	return b.h.hubDo(t.Context(), op, "admin@corp.example", pw)
}

const bouncerIni = "/etc/pgbouncer/pgbouncer.ini"

func rehearse(t *testing.T, b *bouncerHost) {
	t.Helper()
	res := b.do(t, tunnel.DBProxyOp{Op: tunnel.PgBouncerRehearse, Bouncer: bouncerIni, Lookup: &tunnel.DBProxyLookup{Role: "pgbouncer_auth"}}, "auth-pw")
	if !res.OK {
		t.Fatalf("rehearse: %s", res.Error)
	}
}

// What the console is told about a PgBouncer: each database and whether
// the pool carries it, and what to know first.
func TestBouncerFoundSaysWhatCarriesOver(t *testing.T) {
	b := newBouncerHost(t)
	res := b.do(t, tunnel.DBProxyOp{Op: tunnel.DBProxyList}, "")
	if len(res.PgBouncers) != 1 {
		t.Fatalf("pgbouncers = %+v", res.PgBouncers)
	}
	f := res.PgBouncers[0]
	if f.Unit != "pgbouncer.service" || f.Port != 6432 || f.Replaced != 0 {
		t.Errorf("found %+v", f)
	}
	carry := map[string]string{}
	for _, d := range f.Databases {
		carry[d.Name] = d.Carry
	}
	want := map[string]string{"crm": "any-user", "tickets": "any-user", "reports": "skip", "*": tunnel.CarryEachDatabase}
	for k, v := range want {
		if carry[k] != v {
			t.Errorf("%s carried as %q, want %q", k, carry[k], v)
		}
	}
}

// A rehearsal runs beside PgBouncer on 16432 with the databases on this
// server, each taking any user at PgBouncer's pool size; PgBouncer is not
// touched.
func TestBouncerRehearseLeavesPgBouncerServing(t *testing.T) {
	b := newBouncerHost(t)
	rehearse(t, b)
	c, err := readHubConfig(b.h.path(tunnel.DBProxyRehearsePort, ".json"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Lookup == nil || c.Lookup.Role != "pgbouncer_auth" {
		t.Errorf("lookup = %+v", c.Lookup)
	}
	got := map[string]hubRoute{}
	for _, r := range c.Routes {
		got[r.Name] = r
	}
	// PgBouncer's * reaches every database on this Postgres: each it does not
	// name is carried by its own name; crm keeps its own line's settings,
	// and a name no route can carry stays with PgBouncer.
	if len(got) != 4 || !got["shop"].AnyUser || got["shop"].Database != "shop" || got["postgres"].MaxConns != 25 || got["crm"].Database != "crm" {
		t.Errorf("routes = %+v", c.Routes)
	}
	if len(got) != 4 || !got["crm"].AnyUser || got["crm"].MaxConns != 11 || got["tickets"].MaxConns != 25 || got["tickets"].Database != "tickets" {
		t.Errorf("routes = %+v", c.Routes)
	}
	if p := got["crm"].pinning(); len(p.Always) != 1 || p.MaxPinned != 10 {
		t.Errorf("crm runs in session mode in PgBouncer, but its pinning is %+v", p)
	}
	for _, call := range b.calls {
		if strings.Contains(call, "pgbouncer.service") {
			t.Errorf("a rehearsal touched PgBouncer: %s", call)
		}
	}
}

// A cutover lets PgBouncer finish its transactions and stop, moves the pool
// onto its port and socket, removes the rehearsal, and watches.
func TestBouncerCutoverTakesItsPortAndSocket(t *testing.T) {
	b := newBouncerHost(t)
	rehearse(t, b)
	res := b.do(t, tunnel.DBProxyOp{Op: tunnel.PgBouncerCutover, Bouncer: bouncerIni}, "")
	if !res.OK {
		t.Fatalf("cutover: %s", res.Error)
	}
	defer stopWatch(bouncerIni)
	c, err := readHubConfig(b.h.path(6432, ".json"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Socket != "/var/run/postgresql/.s.PGSQL.6432" || len(c.Routes) != 4 {
		t.Errorf("pool on 6432: %+v", c)
	}
	if _, err := os.Stat(b.h.path(tunnel.DBProxyRehearsePort, ".json")); err == nil {
		t.Error("the rehearsal was left behind")
	}
	calls := strings.Join(b.calls, "; ")
	if !strings.Contains(calls, "kill --signal=SIGINT pgbouncer.service; stop pgbouncer.service") {
		t.Errorf("PgBouncer was not let finish its transactions: %s", calls)
	}
	if f := res.PgBouncers[0]; f.Replaced != 6432 || f.WatchUntil == "" {
		t.Errorf("found after cutover: %+v", f)
	}
}

// A pool that does not start on PgBouncer's port leaves nothing there,
// and PgBouncer serves again.
func TestBouncerCutoverPutsPgBouncerBack(t *testing.T) {
	b := newBouncerHost(t)
	rehearse(t, b)
	b.failStart = true
	res := b.do(t, tunnel.DBProxyOp{Op: tunnel.PgBouncerCutover, Bouncer: bouncerIni}, "")
	if res.OK || !strings.Contains(res.Error, "PgBouncer was started again") {
		t.Fatalf("cutover: %+v", res)
	}
	if !b.up {
		t.Error("PgBouncer was left stopped")
	}
	if _, err := os.Stat(b.h.path(6432, ".json")); err == nil {
		t.Error("a pool was left on PgBouncer's port")
	}
	if _, err := os.Stat(b.h.path(tunnel.DBProxyRehearsePort, ".json")); err != nil {
		t.Error("the rehearsal was removed though the cutover failed")
	}
}

// Roll back stops the pool and starts PgBouncer; retire disables it.
func TestBouncerRollbackAndRetire(t *testing.T) {
	b := newBouncerHost(t)
	rehearse(t, b)
	if res := b.do(t, tunnel.DBProxyOp{Op: tunnel.PgBouncerCutover, Bouncer: bouncerIni}, ""); !res.OK {
		t.Fatal(res.Error)
	}
	if res := b.do(t, tunnel.DBProxyOp{Op: tunnel.PgBouncerRollback, Bouncer: bouncerIni}, ""); !res.OK {
		t.Fatal(res.Error)
	}
	if !b.up {
		t.Error("PgBouncer was not started again")
	}
	if _, err := os.Stat(b.h.path(6432, ".json")); err == nil {
		t.Error("the pool is still on PgBouncer's port")
	}
	if res := b.do(t, tunnel.DBProxyOp{Op: tunnel.PgBouncerRetire, Bouncer: bouncerIni}, ""); res.OK {
		t.Error("PgBouncer was retired with no pool in its place")
	}
	rehearse(t, b)
	if res := b.do(t, tunnel.DBProxyOp{Op: tunnel.PgBouncerCutover, Bouncer: bouncerIni}, ""); !res.OK {
		t.Fatal(res.Error)
	}
	if res := b.do(t, tunnel.DBProxyOp{Op: tunnel.PgBouncerRetire, Bouncer: bouncerIni}, ""); !res.OK {
		t.Fatal(res.Error)
	}
	if last := b.calls[len(b.calls)-1]; last != "disable pgbouncer.service" {
		t.Errorf("last systemctl = %q", last)
	}
}

// If the pool stops answering during the watch, PgBouncer is put back
// without anyone asking.
func TestBouncerWatchPutsPgBouncerBack(t *testing.T) {
	every, misses := bouncerWatchEvery, bouncerWatchMisses
	bouncerWatchEvery, bouncerWatchMisses = 20*time.Millisecond, 2
	t.Cleanup(func() { bouncerWatchEvery, bouncerWatchMisses = every, misses })
	b := newBouncerHost(t)
	rehearse(t, b)
	if res := b.do(t, tunnel.DBProxyOp{Op: tunnel.PgBouncerCutover, Bouncer: bouncerIni}, ""); !res.OK {
		t.Fatal(res.Error)
	}
	b.mu.Lock()
	b.stats[6432].Close()
	b.mu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b.mu.Lock()
		up := b.up
		b.mu.Unlock()
		if up {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("PgBouncer was not put back when the pool stopped answering")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(b.h.path(6432, ".json")); err == nil {
		t.Error("the dead pool was left on PgBouncer's port")
	}
}

// Only a PgBouncer the agent found itself is acted on.
func TestBouncerOnlyOneFoundHere(t *testing.T) {
	b := newBouncerHost(t)
	res := b.do(t, tunnel.DBProxyOp{Op: tunnel.PgBouncerRollback, Bouncer: "/etc/other.ini"}, "")
	if res.OK || !strings.Contains(res.Error, "no PgBouncer") {
		t.Errorf("res = %+v", res)
	}
}

// A per-database pool's database joins the server pool with the role and
// password that pool keeps, which no admin has to type again; the old pool
// keeps running for the applications that still use it.
func TestHubAdoptsAPerDatabasePool(t *testing.T) {
	b := newBouncerHost(t)
	if err := b.h.setup(t.Context(), tunnel.GrantDB{Name: "shop", Port: 5432, Host: "127.0.0.1"},
		tunnel.PGPoolSpec{Port: 6433, Role: "shop_app", Password: "shop-pw", MaxConns: 12, MaxClients: 100}, "dba@corp.example"); err != nil {
		t.Fatalf("setup: %v", err)
	}
	var proved []string
	b.h.Prove = func(_ context.Context, r hubRoute, server, pw, _ string) error {
		proved = append(proved, r.Role+":"+pw+"@"+server)
		return nil
	}
	if res := b.do(t, tunnel.DBProxyOp{Op: tunnel.DBProxyCreate, Port: 7432}, ""); !res.OK {
		t.Fatal(res.Error)
	}
	res := b.do(t, tunnel.DBProxyOp{Op: tunnel.DBProxyAdopt, Port: 7432, From: 6433}, "")
	if !res.OK {
		t.Fatalf("adopt: %s", res.Error)
	}
	if strings.Join(proved, ",") != "shop_app:shop-pw@127.0.0.1:5432" {
		t.Errorf("proved %v, want the pool's own role and password", proved)
	}
	c, _ := readHubConfig(b.h.path(7432, ".json"))
	if len(c.Routes) != 1 || c.Routes[0].Name != "shop" || c.Routes[0].MaxConns != 12 || c.Routes[0].Role != "shop_app" {
		t.Errorf("routes = %+v", c.Routes)
	}
	if _, err := readDBProxyConfig(b.h.path(6433, ".json")); err != nil {
		t.Error("the old pool was removed; applications on it would lose their connection")
	}
	if res := b.do(t, tunnel.DBProxyOp{Op: tunnel.DBProxyAdopt, Port: 7432, From: 6433}, ""); res.OK {
		t.Error("the same database was added twice")
	}
}

// Changing how many applications a pool takes restarts it with the new
// limit in its config and its unit.
func TestHubSettingsRestartsWithTheNewLimit(t *testing.T) {
	b := newBouncerHost(t)
	rehearse(t, b)
	res := b.do(t, tunnel.DBProxyOp{Op: tunnel.DBProxySettings, Port: tunnel.DBProxyRehearsePort, MaxClients: 2500}, "")
	if !res.OK || res.Applied != "restart" {
		t.Fatalf("settings: %+v", res)
	}
	c, _ := readHubConfig(b.h.path(tunnel.DBProxyRehearsePort, ".json"))
	if c.MaxClients != 2500 {
		t.Errorf("maxClients = %d", c.MaxClients)
	}
}

// PgBouncer serving only "*" used to leave the pool nothing to carry, so the
// console offered no rehearsal at all and the port stayed PgBouncer's.
func TestBouncerRehearseCarriesTheStarAsEachDatabase(t *testing.T) {
	b := newBouncerHost(t)
	bs := b.h.Bouncers()
	bs[0].Targets = []tunnel.PoolerTarget{{Name: "*", Host: "localhost", Port: 5432}}
	b.h.Bouncers = func() []pgBouncerSeen { return bs }
	rehearse(t, b)
	c, err := readHubConfig(b.h.path(tunnel.DBProxyRehearsePort, ".json"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range c.Routes {
		names = append(names, r.Name)
	}
	if strings.Join(names, ",") != "crm,postgres,shop" {
		t.Errorf("routes = %v", names)
	}
}

// A port that is taken names what listens on it, so the console can say
// what to do; before, it said only that the port was in use.
func TestHubCreateNamesWhatHoldsThePort(t *testing.T) {
	b := newBouncerHost(t)
	b.h.Holder = func(port int) (tunnel.PortHolder, bool) {
		return tunnel.PortHolder{Port: port, Process: "pgbouncer", Unit: "pgbouncer.service", Pid: 42}, true
	}
	res := b.do(t, tunnel.DBProxyOp{Op: tunnel.DBProxyCreate, Port: 6432, MaxClients: 100}, "")
	if res.OK || res.PortHolder == nil || res.PortHolder.Process != "pgbouncer" {
		t.Fatalf("result = %+v", res)
	}
	if want := "port 6432 is in use on this server: pgbouncer (pgbouncer.service, pid 42) listens on it"; res.Error != want {
		t.Errorf("error = %q, want %q", res.Error, want)
	}
}

// Replace asks for nothing: Argus makes its own lookup role, starts the
// pool beside PgBouncer, proves it, and moves it onto PgBouncer's port.
// Before, the admin had to know PgBouncer's auth_user and its password, and
// the lookup function had to be set up elsewhere first.
func TestBouncerReplaceInOneStepWithItsOwnLookup(t *testing.T) {
	b := newBouncerHost(t)
	res := b.do(t, tunnel.DBProxyOp{Op: tunnel.PgBouncerReplace, Bouncer: bouncerIni}, "")
	if !res.OK {
		t.Fatalf("replace: %s", res.Error)
	}
	defer stopWatch(bouncerIni)
	c, err := readHubConfig(b.h.path(6432, ".json"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Lookup == nil || c.Lookup.Role != tunnel.DBProxyOwnLookupRole || len(c.Routes) != 4 {
		t.Errorf("pool on 6432: %+v", c)
	}
	s, err := readHubSecrets(b.h.path(6432, ".secrets"))
	if err != nil || s.Lookup != "own-pw" {
		t.Errorf("the pool cannot sign in as its lookup role: %v", err)
	}
	if _, err := os.Stat(b.h.path(tunnel.DBProxyRehearsePort, ".json")); err == nil {
		t.Error("the pool beside PgBouncer was left behind")
	}
	if b.up {
		t.Error("PgBouncer still listens on 6432")
	}
}

// A replacement whose pool does not start leaves PgBouncer serving and
// nothing of Argus's running beside it.
func TestBouncerReplaceThatFailsLeavesPgBouncer(t *testing.T) {
	b := newBouncerHost(t)
	b.failStart = true
	res := b.do(t, tunnel.DBProxyOp{Op: tunnel.PgBouncerReplace, Bouncer: bouncerIni}, "")
	if res.OK {
		t.Fatal("a pool that never started replaced PgBouncer")
	}
	if !b.up {
		t.Error("PgBouncer was not started again")
	}
	for _, port := range []int{6432, tunnel.DBProxyRehearsePort} {
		if _, err := os.Stat(b.h.path(port, ".json")); err == nil {
			t.Errorf("a pool on %d was left behind", port)
		}
	}
}

// A client in a long transaction kept PgBouncer's safe shutdown waiting,
// and Debian's unit stops PgBouncer with SIGINT too: systemctl stop waited
// past the agent's minute and the replace failed with PgBouncer still
// stopping. PgBouncer 1.24 closes its port and tells systemd it is stopping
// as soon as it gets SIGINT, which Argus took for stopped: Replace failed
// with "systemctl stop pgbouncer.service: " on a real server. Now Argus
// waits for the unit to be inactive, and after the grace stops PgBouncer
// at once.
func TestBouncerReplaceCutsOffALongTransaction(t *testing.T) {
	b := newBouncerHost(t)
	b.busy = true
	old := bouncerGrace
	bouncerGrace = 300 * time.Millisecond
	t.Cleanup(func() { bouncerGrace = old })
	res := b.do(t, tunnel.DBProxyOp{Op: tunnel.PgBouncerReplace, Bouncer: bouncerIni}, "")
	if !res.OK {
		t.Fatalf("replace: %s", res.Error)
	}
	defer stopWatch(bouncerIni)
	if b.up || !slices.Contains(b.calls, "kill --signal=SIGTERM pgbouncer.service") {
		t.Errorf("PgBouncer up %v after %v", b.up, b.calls)
	}
}

// A server still at max_connections once PgBouncer has stopped would leave
// the pool unable to check any application: PgBouncer comes back.
func TestBouncerReplaceWithPostgresStillFullPutsPgBouncerBack(t *testing.T) {
	b := newBouncerHost(t)
	old := lookupSettle
	lookupSettle = time.Second
	t.Cleanup(func() { lookupSettle = old })
	b.h.ProveLookup = func(context.Context, tunnel.DBProxyLookup, string) error {
		return errors.New("remaining connection slots are reserved for roles with the SUPERUSER attribute")
	}
	res := b.do(t, tunnel.DBProxyOp{Op: tunnel.PgBouncerReplace, Bouncer: bouncerIni}, "")
	if res.OK || !strings.Contains(res.Error, "cannot sign in to Postgres on port 5432") {
		t.Fatalf("replace: %+v", res)
	}
	if !b.up {
		t.Error("PgBouncer was not started again")
	}
	for _, port := range []int{6432, tunnel.DBProxyRehearsePort} {
		if _, err := os.Stat(b.h.path(port, ".json")); err == nil {
			t.Errorf("a pool on %d was left behind", port)
		}
	}
}

// Argus's own lookup is made by the pg-admin helper, which is sent only a
// SCRAM verifier, never the password; a refusal says what failed.
func TestOwnLookupSendsTheHelperOnlyAVerifier(t *testing.T) {
	var got PGAdminRequest
	made, err := ownLookup(func(_ context.Context, r PGAdminRequest) PGAdminResult {
		got = r
		return PGAdminResult{OK: true, Databases: []string{"shop"}}
	},
		func(int) string { return "/var/run/postgresql" })(t.Context(), 5432, []string{"app"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.Op != "pool-lookup" || got.Socket != "/var/run/postgresql" || got.Port != 5432 || !strings.HasPrefix(got.Verifier, "SCRAM-SHA-256$") {
		t.Errorf("request = %+v", got)
	}
	if len(got.Apps) != 1 || got.Apps[0] != "app" || got.AllApps {
		t.Errorf("apps sent = %v, all %v", got.Apps, got.AllApps)
	}
	l, pw := made.Lookup, made.Password
	if len(made.Databases) != 1 {
		t.Errorf("databases = %v", made.Databases)
	}
	if pw == "" || strings.Contains(got.Verifier, pw) || l.Role != tunnel.DBProxyOwnLookupRole || l.Database != "postgres" {
		t.Errorf("lookup %+v", l)
	}
	_, err = ownLookup(func(context.Context, PGAdminRequest) PGAdminResult {
		return PGAdminResult{Error: "peer authentication failed"}
	},
		func(int) string { return "/x" })(t.Context(), 5432, nil, false)
	if err == nil || !strings.Contains(err.Error(), "peer authentication failed") {
		t.Errorf("err = %v", err)
	}
	if r := pgPoolLookup(t.Context(), nil, PGAdminRequest{Op: "pool-lookup", Verifier: "plain"}); r.OK {
		t.Error("the helper took a password that is not a verifier")
	}
}

// The lookup answers only for Argus's people and members of
// argus_pool_apps. Replace made the lookup but enrolled nobody, so on a
// real server every application PgBouncer let in was refused by the pool
// ("authentication failed") once it took PgBouncer's port. The roles
// PgBouncer lets in are now the ones the lookup answers for.
func TestBouncerAppsAreWhoPgBouncerLetsIn(t *testing.T) {
	list := filepath.Join(t.TempDir(), "userlist.txt")
	if err := os.WriteFile(list, []byte(`"app" "SCRAM-SHA-256$4096:x"`+"\n"+`"etl" "md5abc"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		b    pgBouncerSeen
		want []string
		all  bool
	}{
		{"auth_file", pgBouncerSeen{AuthFile: list, AuthType: "scram-sha-256"}, []string{"app", "etl"}, false},
		{"auth_query asks about anyone", pgBouncerSeen{AuthFile: list, AuthUser: "pgbouncer", AuthQuery: "SELECT usename, passwd FROM pg_shadow WHERE usename=$1"}, []string{"app", "etl"}, true},
		{"trust", pgBouncerSeen{AuthType: "trust"}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, all := bouncerApps(tc.b)
			if !slices.Equal(got, tc.want) || all != tc.all {
				t.Errorf("got %v all %v, want %v all %v", got, all, tc.want, tc.all)
			}
		})
	}
	if sql := ownLookupApps([]string{"app", "o'brien"}, false); !strings.Contains(sql, "'o''brien'") || !strings.Contains(sql, "false OR") {
		t.Errorf("apps statement = %s", sql)
	}
}

// Replace now showed only a spinner for up to two minutes, and nobody could
// tell a long wait for PgBouncer's transactions from a hang. Each step's
// state is kept for the list to show while the replacement runs.
func TestBouncerReplaceReportsEachStep(t *testing.T) {
	b := newBouncerHost(t)
	res := b.do(t, tunnel.DBProxyOp{Op: tunnel.PgBouncerReplace, Bouncer: bouncerIni}, "")
	if !res.OK {
		t.Fatalf("replace: %s", res.Error)
	}
	defer stopWatch(bouncerIni)
	p := progressOf(bouncerIni)
	if p == nil || p.Op != tunnel.PgBouncerReplace || p.Finished == "" || p.Error != "" {
		t.Fatalf("progress: %+v", p)
	}
	var ids []string
	for _, s := range p.Steps {
		ids = append(ids, s.ID)
		if s.State != "done" {
			t.Errorf("step %s is %s", s.ID, s.State)
		}
	}
	if want := []string{stepLookup, stepBeside, stepStop, stepMove, stepCheck}; !slices.Equal(ids, want) {
		t.Errorf("steps %v, want %v", ids, want)
	}
}

// A failed step is shown as failed, with the steps after it never begun.
func TestBouncerReplaceReportsTheFailedStep(t *testing.T) {
	b := newBouncerHost(t)
	b.failStart = true
	if res := b.do(t, tunnel.DBProxyOp{Op: tunnel.PgBouncerReplace, Bouncer: bouncerIni}, ""); res.OK {
		t.Fatal("a pool that never started replaced PgBouncer")
	}
	p := progressOf(bouncerIni)
	if p == nil || p.Error == "" || p.Finished == "" {
		t.Fatalf("progress: %+v", p)
	}
	states := map[string]string{}
	for _, s := range p.Steps {
		states[s.ID] = s.State
	}
	if states[stepLookup] != "done" || states[stepBeside] != "failed" || states[stepStop] != "waiting" {
		t.Errorf("states %v", states)
	}
}
