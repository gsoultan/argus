//go:build linux

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Replacing a PgBouncer on this server with a pool (tunnel.PgBouncerRehearse
to PgBouncerRetire), one step an admin takes at a time:

 1. Rehearse: a pool on a spare port with every database PgBouncer sends to
    this server's Postgres, each taking any user through the lookup role.
    PgBouncer keeps serving; the admin tries the spare port.
 2. Cut over: PgBouncer is asked to finish its transactions and stop
    (SIGINT, PgBouncer's safe shutdown), the rehearsed pool moves onto its
    port and socket and is proved there, and PgBouncer starts again if any
    of that fails. For PgBouncerWatchMinutes after, the agent puts PgBouncer
    back by itself if the pool stops answering.
 3. Retire (PgBouncer's service disabled, nothing removed) or roll back.

Only a PgBouncer the agent finds itself is acted on: Bouncer must name the
config file of one, so a grant cannot point the agent at another file.
*/

// bouncerWatch is a cutover the agent is still watching, by config file.
type bouncerWatch struct {
	until  time.Time
	cancel context.CancelFunc
}

var (
	bouncerWatchMu sync.Mutex
	bouncerWatches = map[string]*bouncerWatch{}
)

// bouncerWatchEvery is how often the watch reads the pool, and
// bouncerWatchMisses how many reads in a row may fail before PgBouncer is
// put back: a restart by systemd takes about one.
var (
	bouncerWatchEvery  = 15 * time.Second
	bouncerWatchMisses = 3
)

// bouncers is every PgBouncer on this server.
func (h dbproxyHost) bouncers() []pgBouncerSeen {
	if h.Bouncers == nil {
		return nil
	}
	return h.Bouncers()
}

// bouncer is the PgBouncer whose config file is path, found here.
func (h dbproxyHost) bouncer(path string) (pgBouncerSeen, error) {
	for _, b := range h.bouncers() {
		if b.Config == path {
			return b, nil
		}
	}
	return pgBouncerSeen{}, fmt.Errorf("no PgBouncer on this server uses %s", path)
}

// bouncerUnit is the systemd service that runs b: the running process's
// own, or a pgbouncer.service installed here.
func (h dbproxyHost) bouncerUnit(b pgBouncerSeen) string {
	if b.Pid != "" && h.UnitOf != nil {
		if u := h.UnitOf(b.Pid); u != "" {
			return u
		}
	}
	for _, d := range []string{"etc/systemd/system", "lib/systemd/system", "usr/lib/systemd/system"} {
		if _, err := os.Stat(filepath.Join(h.Root, d, "pgbouncer.service")); err == nil {
			return "pgbouncer.service"
		}
	}
	return ""
}

// unitOfPid reads the systemd service a process runs in from its cgroup.
func unitOfPid(pid string) string {
	b, err := os.ReadFile(filepath.Join("/proc", pid, "cgroup"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		for _, part := range strings.Split(line, "/") {
			if strings.HasSuffix(part, ".service") && !strings.ContainsAny(part, " \t") {
				return part
			}
		}
	}
	return ""
}

// unitState says whether a systemd unit is active and enabled.
func unitState(ctx context.Context, unit string) (bool, bool) {
	is := func(verb string) bool {
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return exec.CommandContext(cctx, "systemctl", verb, "--quiet", unit).Run() == nil
	}
	return is("is-active"), is("is-enabled")
}

// bouncersFound is each PgBouncer here as the console shows it.
func (h dbproxyHost) bouncersFound(ctx context.Context) []tunnel.PgBouncerFound {
	var out []tunnel.PgBouncerFound
	for _, b := range h.bouncers() {
		f := tunnel.PgBouncerFound{Config: b.Config, Port: b.Port, Socket: b.Socket, PoolMode: b.PoolMode, AuthType: b.AuthType,
			AuthUser: b.AuthUser, Unit: h.bouncerUnit(b), Running: b.Pid != "", Databases: []tunnel.PgBouncerDatabase{}}
		if f.Unit != "" && h.UnitState != nil {
			f.Running, f.Enabled = h.UnitState(ctx, f.Unit)
		}
		for _, t := range b.Targets {
			f.Databases = append(f.Databases, carryOf(t))
		}
		f.Notes = bouncerNotes(b, f.Unit)
		if c, err := readHubConfig(h.path(b.Port, ".json")); err == nil {
			f.Replaced = c.Port
		}
		bouncerWatchMu.Lock()
		if w := bouncerWatches[b.Config]; w != nil {
			f.WatchUntil = w.until.UTC().Format(time.RFC3339)
		}
		bouncerWatchMu.Unlock()
		f.Progress = progressOf(b.Config)
		out = append(out, f)
	}
	return out
}

// carryOf says how a pool carries one of PgBouncer's databases.
func carryOf(t tunnel.PoolerTarget) tunnel.PgBouncerDatabase {
	d := tunnel.PgBouncerDatabase{PoolerTarget: t, Carry: "any-user"}
	switch {
	case t.Name == "*" && t.Local() && t.Port > 0:
		d.Carry, d.Why = tunnel.CarryEachDatabase, "every database on this Postgres, each by its own name, listed when you rehearse; one made later is added to the pool by hand"
	case t.Name == "*":
		d.Carry, d.Why = "skip", "the * fallback sends any name to another server; add each database there to the pool by name"
	case !t.Local():
		d.Carry, d.Why = "skip", "on another server: add it to the pool by hand with its role and password, or keep PgBouncer for it"
	case t.Port < 1:
		d.Carry, d.Why = "skip", "PgBouncer sends it to no port"
	}
	return d
}

// bouncerNotes are what an admin should know before replacing b.
func bouncerNotes(b pgBouncerSeen, unit string) []string {
	var notes []string
	if unit == "" {
		notes = append(notes, "PgBouncer is not run by a systemd service here, so Argus cannot stop and start it: stop it by hand before the cutover")
	}
	if b.AuthType != "scram-sha-256" {
		notes = append(notes, "The pool checks SCRAM passwords only: a role whose password Postgres keeps as md5 cannot sign in until it is set again with password_encryption = scram-sha-256")
	}
	// Replace lets the lookup answer for the roles PgBouncer lets in
	// (bouncerApps), so the note says what it cannot carry: superusers.
	notes = append(notes, "Every role PgBouncer lets in today can sign in through the pool, except superusers (such as postgres): connect those to Postgres directly")
	if b.PoolMode == "session" {
		notes = append(notes, "PgBouncer runs in session mode: the pool keeps each client on one connection for its whole session, as PgBouncer did; past the pool size a new session is refused rather than queued")
	}
	if b.Socket == "/tmp" || b.Socket == "/tmp/" {
		notes = append(notes, "PgBouncer's socket is in /tmp, which a service cannot share: the pool listens on the port only, so applications using the socket must connect to 127.0.0.1")
	}
	return notes
}

// bouncerPoolSize is the pool size b gives database name: its own
// pool_size, else default_pool_size, else 20.
func bouncerPoolSize(b pgBouncerSeen, name string) int {
	n := atoiOr(cmpOr(b.DatabasePools[name]["pool_size"], b.DatabasePools["*"]["pool_size"]), atoiOr(b.Settings["default_pool_size"], tunnel.PoolMaxConnsDefault))
	return min(max(n, 1), tunnel.PoolMaxConnsLimit)
}

// bouncerRehearse starts a pool on op.Port with b's local databases, each
// taking any user. Whatever fails removes what it started.
func (h dbproxyHost) bouncerRehearse(ctx context.Context, op tunnel.DBProxyOp, by, pw string) error {
	b, err := h.bouncer(op.Bouncer)
	if err != nil {
		return err
	}
	if op.Port == b.Port {
		return fmt.Errorf("port %d is PgBouncer's own; rehearse on a spare one", op.Port)
	}
	// listed is the databases Postgres has, when Argus made the lookup: it
	// listed them as postgres. own says the lookup was just made, with a
	// password set as postgres, so nothing proves it here by signing in.
	var listed []string
	own := false
	progress := progressFrom(ctx)
	if op.Lookup != nil {
		progress.step(stepLookup, "as "+op.Lookup.Role)
	}
	if op.Lookup == nil {
		// No role named: Argus makes its own, so nobody has to know
		// PgBouncer's auth_user or its password.
		if h.OwnLookup == nil {
			return errors.New("say which role the pool looks applications up as: PgBouncer's auth_user works")
		}
		port := bouncerPostgresPort(b)
		if port == 0 {
			return errors.New("PgBouncer sends no database to this server's Postgres, so the pool would have nothing to serve")
		}
		apps, all := bouncerApps(b)
		progress.step(stepLookup, fmt.Sprintf("role %s, as the postgres user, on port %d", tunnel.DBProxyOwnLookupRole, port))
		made, err := h.OwnLookup(ctx, port, apps, all)
		if err != nil {
			return err
		}
		op.Lookup, pw, listed, own = &made.Lookup, made.Password, made.Databases, true
	}
	carry, err := h.bouncerCarry(ctx, b, op.Lookup, pw, listed)
	if err != nil {
		return err
	}
	if len(carry) == 0 {
		return errors.New("PgBouncer sends no database to this server's Postgres by name, so the pool would have nothing to serve")
	}
	if len(carry) > tunnel.DBProxyMaxRoutes {
		return fmt.Errorf("PgBouncer serves %d databases here; a pool holds at most %d", len(carry), tunnel.DBProxyMaxRoutes)
	}
	progress.step(stepBeside, fmt.Sprintf("port %d, %d databases", op.Port, len(carry)))
	create := tunnel.DBProxyOp{Op: tunnel.DBProxyCreate, Port: op.Port, MaxClients: op.MaxClients}
	if err := h.hubCreate(ctx, create, by); err != nil {
		return err
	}
	undo := func(err error) error {
		if rerr := h.hubDelete(context.WithoutCancel(ctx), op.Port); rerr != nil {
			return fmt.Errorf("%w; removing the rehearsal also failed: %v", err, rerr)
		}
		return err
	}
	set := tunnel.DBProxyOp{Op: tunnel.DBProxyLookupSet, Port: op.Port, Lookup: op.Lookup}
	// A server at max_connections refuses the lookup role a connection
	// while PgBouncer holds its own; the cutover proves the lookup once
	// PgBouncer has let them go.
	if _, err := h.hubSetLookup(ctx, set, pw, !own); err != nil {
		return undo(err)
	}
	for i, d := range carry {
		progress.detail(fmt.Sprintf("port %d: %s (%d of %d)", op.Port, d.Name, i+1, len(carry)))
		route := tunnel.DBProxyRoute{Name: d.Name, Host: "127.0.0.1", Port: d.Port, Database: cmpOr(d.DBName, d.Name),
			AnyUser: true, MaxConns: bouncerPoolSize(b, d.Name)}
		if b.PoolMode == "session" || b.DatabasePools[d.Name]["pool_mode"] == "session" {
			// Every client keeps its connection, as in session mode, up to
			// PgBouncer's pool size; one more connection stays to share, as
			// the pool requires.
			route.Pinning = &tunnel.PGPinning{Always: []tunnel.PGSessionRule{{ApplicationName: "*"}}, MaxPinned: route.MaxConns}
			route.MaxConns = min(route.MaxConns+1, tunnel.PoolMaxConnsLimit)
		}
		add := tunnel.DBProxyOp{Op: tunnel.DBProxyRouteAdd, Port: op.Port, Route: &route}
		if err := add.Validate(); err != nil {
			return undo(fmt.Errorf("%s: %w", d.Name, err))
		}
		if _, err := h.hubRoute(ctx, add, ""); err != nil {
			return undo(fmt.Errorf("%s: %w", d.Name, err))
		}
	}
	return nil
}

// bouncerApps are the roles b lets in, for Argus's lookup to answer for:
// every one in its auth_file, and with an auth_query (or no check at all)
// every login role, as PgBouncer asked Postgres about anyone.
func bouncerApps(b pgBouncerSeen) ([]string, bool) {
	var names []string
	if b.AuthFile != "" {
		(pgLocator{root: "/"}).userlistOrdered(b.AuthFile, &names)
	}
	switch poolerAuth(b) {
	case "query", "trust":
		return names, true
	}
	return names, false
}

// bouncerPostgresPort is the port of this server's Postgres that b sends
// its databases to, or 0 when it sends none here.
func bouncerPostgresPort(b pgBouncerSeen) int {
	for _, t := range b.Targets {
		if d := carryOf(t); d.Carry != "skip" {
			return d.Port
		}
	}
	return 0
}

// bouncerReplace rehearses and cuts over in one step. A rehearsal already
// on op.Port is used as it is; one this call started is removed again if
// the cutover fails, and PgBouncer keeps serving.
func (h dbproxyHost) bouncerReplace(ctx context.Context, op tunnel.DBProxyOp, by, pw string) (string, error) {
	started := false
	if _, err := os.Stat(h.path(op.Port, ".json")); err != nil {
		if err := h.bouncerRehearse(ctx, op, by, pw); err != nil {
			return "", err
		}
		started = true
	} else {
		why := fmt.Sprintf("already running beside PgBouncer on port %d", op.Port)
		progressFrom(ctx).skip(stepLookup, why)
		progressFrom(ctx).skip(stepBeside, why)
	}
	applied, err := h.bouncerCutover(ctx, tunnel.DBProxyOp{Op: tunnel.PgBouncerCutover, Bouncer: op.Bouncer, Port: op.Port})
	if err != nil && started {
		if _, serr := os.Stat(h.path(op.Port, ".json")); serr == nil {
			if rerr := h.hubDelete(context.WithoutCancel(ctx), op.Port); rerr != nil {
				err = fmt.Errorf("%w; removing the pool it started also failed: %v", err, rerr)
			}
		}
	}
	return applied, err
}

// bouncerCarry is each database a pool takes over from b: its local
// [databases] lines, and for a local "*" every database its Postgres has
// that no line names: listed when Argus listed them as postgres for that
// Postgres, else read as the lookup role.
func (h dbproxyHost) bouncerCarry(ctx context.Context, b pgBouncerSeen, l *tunnel.DBProxyLookup, pw string, listed []string) ([]tunnel.PgBouncerDatabase, error) {
	var carry, each []tunnel.PgBouncerDatabase
	named := map[string]bool{}
	for _, t := range b.Targets {
		switch d := carryOf(t); d.Carry {
		case "any-user":
			carry = append(carry, d)
			named[d.Name] = true
		case tunnel.CarryEachDatabase:
			each = append(each, d)
		}
	}
	if len(each) == 0 || l == nil {
		return carry, nil
	}
	star := each[0]
	names := listed
	if names == nil || star.Port != l.Port {
		if h.Databases == nil {
			return carry, nil
		}
		var err error
		if names, err = h.Databases(ctx, *l, pw, star.Port); err != nil {
			return nil, fmt.Errorf("listing the databases PgBouncer's * reaches on port %d: %w", star.Port, err)
		}
	}
	for _, n := range names {
		if named[n] {
			continue
		}
		named[n] = true
		d := star
		d.Name, d.DBName, d.Carry = n, n, "any-user"
		check := tunnel.DBProxyOp{Op: tunnel.DBProxyRouteAdd, Port: tunnel.DBProxyRehearsePort, Route: &tunnel.DBProxyRoute{
			Name: n, Host: "127.0.0.1", Port: d.Port, Database: n, AnyUser: true}}
		if check.Validate() != nil {
			continue // a name the pool cannot serve; PgBouncer keeps it until cutover
		}
		carry = append(carry, d)
	}
	return carry, nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// bouncerCutover moves the pool on op.Port onto b's port and socket.
func (h dbproxyHost) bouncerCutover(ctx context.Context, op tunnel.DBProxyOp) (string, error) {
	b, err := h.bouncer(op.Bouncer)
	if err != nil {
		return "", err
	}
	unit := h.bouncerUnit(b)
	if unit == "" {
		return "", errors.New("PgBouncer is not run by a systemd service here, so Argus cannot stop it and start it again if the pool fails; stop it by hand, then move the pool to its port")
	}
	rehearsal, err := readHubConfig(h.path(op.Port, ".json"))
	if err != nil {
		return "", fmt.Errorf("no rehearsed pool on port %d: rehearse first", op.Port)
	}
	if len(rehearsal.Routes) == 0 {
		return "", fmt.Errorf("the pool on port %d has no database", op.Port)
	}
	if _, err := os.Stat(h.path(b.Port, ".json")); err == nil {
		return "", fmt.Errorf("Argus already has a pool on port %d", b.Port)
	}
	socket, group := "", ""
	if b.Socket != "" && strings.TrimSuffix(b.Socket, "/") != "/tmp" {
		if dir, g, err := h.socketDir(b.Socket); err == nil {
			socket, group = filepath.Join(dir, ".s.PGSQL."+strconv.Itoa(b.Port)), g
		}
	}

	progressFrom(ctx).step(stepStop, fmt.Sprintf("%s, waiting up to %s for open transactions", unit, bouncerGrace))
	if err := h.stopBouncer(ctx, unit, b.Port); err != nil {
		return "", err
	}
	if err := h.hubMove(ctx, op.Port, b.Port, socket, group); err != nil {
		if serr := h.Systemctl(context.WithoutCancel(ctx), "start", unit); serr != nil {
			return "", fmt.Errorf("%w; starting PgBouncer again also failed: %v", err, serr)
		}
		return "", fmt.Errorf("%w; PgBouncer was started again and serves as before", err)
	}
	h.watchCutover(b, unit)
	return "restart", nil
}

// stopBouncer asks PgBouncer to finish its transactions and stop, and waits
// for it to be gone; a transaction still running after bouncerGrace is cut
// off. Whatever fails starts PgBouncer again, so it never stays down.
func (h dbproxyHost) stopBouncer(ctx context.Context, unit string, port int) error {
	err := h.stopBouncerOnce(ctx, unit, port)
	if err == nil {
		return nil
	}
	if serr := h.Systemctl(context.WithoutCancel(ctx), "start", unit); serr != nil {
		return fmt.Errorf("%w; starting PgBouncer again also failed: %v", err, serr)
	}
	return fmt.Errorf("%w; PgBouncer was started again and serves as before", err)
}

func (h dbproxyHost) stopBouncerOnce(ctx context.Context, unit string, port int) error {
	// SIGINT is PgBouncer's safe shutdown: it takes no new client and stops
	// once every transaction in flight has finished.
	if err := h.Systemctl(ctx, "kill", "--signal=SIGINT", unit); err != nil {
		return fmt.Errorf("could not ask PgBouncer to stop: %w", err)
	}
	if !h.awaitBouncerGone(ctx, unit, port, bouncerGrace) {
		// A transaction still runs. Debian's unit stops PgBouncer with
		// SIGINT too, so systemctl stop would wait on it for 90 seconds and
		// the agent's call gave up first. SIGTERM ends it at once: before
		// 1.23 it is PgBouncer's immediate shutdown, and from 1.23 a second
		// signal during a shutdown is. It ends those clients' connections.
		progressFrom(ctx).detail(fmt.Sprintf("a transaction was still open after %s: stopping PgBouncer now", bouncerGrace))
		if err := h.Systemctl(ctx, "kill", "--signal=SIGTERM", unit); err != nil {
			return fmt.Errorf("could not stop PgBouncer: %w", err)
		}
		if !h.awaitBouncerGone(ctx, unit, port, 10*time.Second) {
			progressFrom(ctx).detail("PgBouncer did not stop: ending its process")
			if err := h.Systemctl(ctx, "kill", "--signal=SIGKILL", unit); err != nil {
				return fmt.Errorf("could not stop PgBouncer: %w", err)
			}
			if !h.awaitBouncerGone(ctx, unit, port, 5*time.Second) {
				return fmt.Errorf("PgBouncer did not stop (%s), and port %d stayed in use", h.bouncerState(ctx, unit), port)
			}
		}
	}
	// PgBouncer has exited; this only makes systemd record it as stopped.
	return h.Systemctl(ctx, "stop", unit)
}

// bouncerGrace is how long PgBouncer is given to finish its transactions.
var bouncerGrace = 30 * time.Second

// awaitBouncerGone waits for PgBouncer's port to be free and its unit to
// be inactive. Not active is not enough: PgBouncer 1.23 and later tell
// systemd they are stopping as soon as a shutdown starts, and close their
// port, while they still wait on transactions.
func (h dbproxyHost) awaitBouncerGone(ctx context.Context, unit string, port int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if h.Free(port) && h.bouncerStopped(ctx, unit) {
			return true
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		select {
		case <-ctx.Done():
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// bouncerStopped says PgBouncer's unit has no process left.
func (h dbproxyHost) bouncerStopped(ctx context.Context, unit string) bool {
	switch h.bouncerState(ctx, unit) {
	case "inactive", "failed", "":
		return true
	}
	return false
}

// bouncerState is the unit's ActiveState, or "" when nobody can tell.
func (h dbproxyHost) bouncerState(ctx context.Context, unit string) string {
	if h.ActiveState == nil {
		return ""
	}
	return h.ActiveState(ctx, unit)
}

// activeState is a systemd unit's ActiveState: active, deactivating,
// inactive, failed and so on.
func activeState(ctx context.Context, unit string) string {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "systemctl", "show", "--property=ActiveState", "--value", unit).Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}

// hubMove starts the pool on from again on to, with socket, then removes
// the one on from. If the pool does not start on to, nothing of to is left.
func (h dbproxyHost) hubMove(ctx context.Context, from, to int, socket, group string) error {
	c, err := readHubConfig(h.path(from, ".json"))
	if err != nil {
		return err
	}
	secrets, err := os.ReadFile(h.path(from, ".secrets"))
	if err != nil {
		return err
	}
	progressFrom(ctx).step(stepMove, fmt.Sprintf("port %d%s", to, map[bool]string{true: " and " + socket}[socket != ""]))
	next := c
	next.Port, next.Listen = to, net.JoinHostPort("", strconv.Itoa(to))
	next.Socket, next.SocketGroup = socket, group
	conf, _ := json.MarshalIndent(next, "", "  ")
	files := []poolFile{{h.path(to, ".secrets"), string(secrets), 0o600}}
	for _, r := range c.Routes {
		if r.HasCA {
			ca, err := os.ReadFile(h.caPath(from, r.Name))
			if err != nil {
				return err
			}
			files = append(files, poolFile{h.caPath(to, r.Name), string(ca), 0o644})
		}
	}
	if c.ClientTLS {
		for _, ext := range []struct {
			ext  string
			mode os.FileMode
		}{{".tls.crt", 0o644}, {".tls.key", 0o600}} {
			body, err := os.ReadFile(h.path(from, ext.ext))
			if err != nil {
				return err
			}
			files = append(files, poolFile{h.path(to, ext.ext), string(body), ext.mode})
		}
	}
	files = append(files, poolFile{h.unitPath(to), h.hubUnit(next), 0o644}, poolFile{h.path(to, ".json"), string(conf) + "\n", 0o644})
	undo := func(err error) error {
		_ = h.hubDelete(context.WithoutCancel(ctx), to)
		return err
	}
	for _, f := range files {
		if err := h.write(f.path, f.body, f.mode); err != nil {
			return undo(err)
		}
	}
	unit := dbproxyUnitName(to)
	for _, args := range [][]string{{"daemon-reload"}, {"enable", unit}, {"restart", unit}} {
		if err := h.Systemctl(ctx, args...); err != nil {
			return undo(err)
		}
	}
	if err := h.awaitHub(ctx, to); err != nil {
		return undo(err)
	}
	if socket != "" && h.SocketAnswers != nil && !h.SocketAnswers(socket) {
		return undo(fmt.Errorf("the pool started but does not answer on %s", socket))
	}
	if c.Lookup != nil {
		progressFrom(ctx).step(stepCheck, fmt.Sprintf("as %s on port %d, once PgBouncer’s connections have closed", c.Lookup.Role, c.Lookup.Port))
	} else {
		progressFrom(ctx).skip(stepCheck, "the pool has no lookup to check")
	}
	if err := h.proveMovedLookup(ctx, c, secrets); err != nil {
		return undo(err)
	}
	// The rehearsal is done with; a failure to remove it leaves a spare
	// pool, not a broken one.
	if err := h.hubDelete(ctx, from); err != nil {
		slog.Warn("dbproxy: the rehearsal pool could not be removed", "port", from, "error", err)
	}
	return nil
}

// proveMovedLookup signs in as c's lookup, as the pool will for every
// application, now that PgBouncer has stopped. Its server connections take
// a moment to close, and on a server at max_connections those are the only
// free ones, so it tries for a while; if Postgres still has no connection
// for the pool, applications could not sign in, and PgBouncer goes back.
func (h dbproxyHost) proveMovedLookup(ctx context.Context, c hubConfig, secrets []byte) error {
	if c.Lookup == nil || h.ProveLookup == nil {
		return nil
	}
	var s hubSecrets
	if err := json.Unmarshal(secrets, &s); err != nil {
		return err
	}
	deadline := time.Now().Add(lookupSettle)
	for {
		err := h.ProveLookup(ctx, *c.Lookup, s.Lookup)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("the pool cannot sign in to Postgres on port %d to check applications: %w", c.Lookup.Port, err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// lookupSettle bounds how long the cutover waits for Postgres to have a
// connection for the pool's lookup.
var lookupSettle = 20 * time.Second

// watchCutover puts PgBouncer back if the pool on its port stops answering
// within tunnel.PgBouncerWatchMinutes. The watch lives in this agent: an
// agent restart ends it.
func (h dbproxyHost) watchCutover(b pgBouncerSeen, unit string) {
	ctx, cancel := context.WithCancel(context.Background())
	w := &bouncerWatch{until: time.Now().Add(tunnel.PgBouncerWatchMinutes * time.Minute), cancel: cancel}
	bouncerWatchMu.Lock()
	if old := bouncerWatches[b.Config]; old != nil {
		old.cancel()
	}
	bouncerWatches[b.Config] = w
	bouncerWatchMu.Unlock()
	go func() {
		defer h.endWatch(b.Config, w)
		tick := time.NewTicker(bouncerWatchEvery)
		defer tick.Stop()
		misses := 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			if time.Now().After(w.until) {
				return
			}
			if _, err := readHubStats(ctx, h.statsPath(b.Port)); err == nil {
				misses = 0
				continue
			}
			if misses++; misses < bouncerWatchMisses {
				continue
			}
			hubMu.Lock()
			err := h.bouncerPutBack(context.WithoutCancel(ctx), b, unit)
			hubMu.Unlock()
			slog.Warn("dbproxy: the pool in PgBouncer's place stopped answering; PgBouncer was put back", "port", b.Port, "error", err)
			return
		}
	}()
}

func (h dbproxyHost) endWatch(config string, w *bouncerWatch) {
	bouncerWatchMu.Lock()
	defer bouncerWatchMu.Unlock()
	if bouncerWatches[config] == w {
		delete(bouncerWatches, config)
	}
}

// stopWatch ends the watch of b's cutover, if any.
func stopWatch(config string) {
	bouncerWatchMu.Lock()
	defer bouncerWatchMu.Unlock()
	if w := bouncerWatches[config]; w != nil {
		w.cancel()
		delete(bouncerWatches, config)
	}
}

// bouncerPutBack removes the pool on b's port and starts PgBouncer.
func (h dbproxyHost) bouncerPutBack(ctx context.Context, b pgBouncerSeen, unit string) error {
	if err := h.hubDelete(ctx, b.Port); err != nil {
		return err
	}
	if err := h.Systemctl(ctx, "start", unit); err != nil {
		return err
	}
	if !h.awaitBusy(ctx, b.Port, 10*time.Second) {
		return fmt.Errorf("PgBouncer was started but does not listen on port %d; systemctl status %s says why", b.Port, unit)
	}
	return nil
}

// awaitBusy waits for something to listen on a port.
func (h dbproxyHost) awaitBusy(ctx context.Context, port int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for !time.Now().After(deadline) && ctx.Err() == nil {
		if !h.Free(port) {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return !h.Free(port)
}

// bouncerRollback puts PgBouncer back in place of Argus's pool.
func (h dbproxyHost) bouncerRollback(ctx context.Context, op tunnel.DBProxyOp) error {
	b, err := h.bouncer(op.Bouncer)
	if err != nil {
		return err
	}
	unit := h.bouncerUnit(b)
	if unit == "" {
		return errors.New("PgBouncer is not run by a systemd service here; start it by hand once the pool is removed")
	}
	if _, err := readHubConfig(h.path(b.Port, ".json")); err != nil {
		return fmt.Errorf("no pool of Argus's is on PgBouncer's port %d", b.Port)
	}
	stopWatch(b.Config)
	return h.bouncerPutBack(ctx, b, unit)
}

// bouncerRetire disables PgBouncer's service once the pool serves its port.
func (h dbproxyHost) bouncerRetire(ctx context.Context, op tunnel.DBProxyOp) error {
	b, err := h.bouncer(op.Bouncer)
	if err != nil {
		return err
	}
	unit := h.bouncerUnit(b)
	if unit == "" {
		return errors.New("PgBouncer is not run by a systemd service here; nothing to disable")
	}
	if _, err := readHubConfig(h.path(b.Port, ".json")); err != nil {
		return fmt.Errorf("no pool of Argus's serves PgBouncer's port %d yet; cut over first", b.Port)
	}
	if err := h.Systemctl(ctx, "disable", unit); err != nil {
		return err
	}
	stopWatch(b.Config)
	return nil
}

// hubAdopt adds the database of the per-database pool on op.From to the
// pool on op.Port: as that pool's role, with the password it already
// keeps, or as any user. The old pool is left running.
func (h dbproxyHost) hubAdopt(ctx context.Context, op tunnel.DBProxyOp) (string, error) {
	old, err := readDBProxyConfig(h.path(op.From, ".json"))
	if err != nil {
		return "", fmt.Errorf("no per-database pool on port %d", op.From)
	}
	route := tunnel.DBProxyRoute{Name: old.Database, Host: "127.0.0.1", Port: old.UpstreamPort, Database: old.Database,
		MaxConns: old.MaxConns, Pinning: old.Pinning}
	pw := ""
	if op.AnyUser {
		route.AnyUser = true
	} else {
		route.Role = old.Role
		if pw, err = h.poolPassword(op.From); err != nil {
			return "", err
		}
	}
	add := tunnel.DBProxyOp{Op: tunnel.DBProxyRouteAdd, Port: op.Port, Route: &route}
	if err := add.Validate(); err != nil {
		return "", err
	}
	return h.hubRoute(ctx, add, pw)
}

// poolPassword is the role's password a per-database pool signs in with,
// from its root-only upstream file.
func (h dbproxyHost) poolPassword(port int) (string, error) {
	b, err := os.ReadFile(h.path(port, ".upstream"))
	if err != nil {
		return "", fmt.Errorf("the pool on port %d keeps no password Argus can read: add the database with its password instead", port)
	}
	u, err := url.Parse(strings.TrimSpace(string(b)))
	if err != nil || u.User == nil {
		return "", fmt.Errorf("the pool on port %d's sign-in cannot be read", port)
	}
	pw, _ := u.User.Password()
	return pw, nil
}

// hubSettings changes how many applications the pool takes, which its
// listener holds: the pool restarts when it runs.
func (h dbproxyHost) hubSettings(ctx context.Context, op tunnel.DBProxyOp) (string, error) {
	c, err := readHubConfig(h.path(op.Port, ".json"))
	if err != nil {
		return "", fmt.Errorf("no pool listens on port %d", op.Port)
	}
	if c.MaxClients == op.MaxClients {
		return "", errors.New("nothing to change")
	}
	saved, err := snapshot([]poolFile{{h.path(op.Port, ".json"), "", 0o644}, {h.unitPath(op.Port), "", 0o644}})
	if err != nil {
		return "", err
	}
	c.MaxClients = op.MaxClients
	conf, _ := json.MarshalIndent(c, "", "  ")
	for _, f := range []poolFile{{h.unitPath(c.Port), h.hubUnit(c), 0o644}, {h.path(c.Port, ".json"), string(conf) + "\n", 0o644}} {
		if err := h.write(f.path, f.body, f.mode); err != nil {
			_ = h.restore(saved)
			return "", err
		}
	}
	if err := h.Systemctl(ctx, "daemon-reload"); err != nil {
		return "", err
	}
	if len(c.Routes) == 0 {
		return "", nil
	}
	err = h.Systemctl(ctx, "restart", dbproxyUnitName(c.Port))
	if err == nil {
		err = h.awaitHub(ctx, c.Port)
	}
	if err == nil {
		return "restart", nil
	}
	// Put the old limit back and start the pool as it was.
	back := context.WithoutCancel(ctx)
	if rerr := errors.Join(h.restore(saved), h.Systemctl(back, "daemon-reload"), h.Systemctl(back, "restart", dbproxyUnitName(c.Port))); rerr != nil {
		return "", fmt.Errorf("%w; putting the pool back also failed: %v", err, rerr)
	}
	return "", fmt.Errorf("%w; the pool was put back as it was", err)
}
