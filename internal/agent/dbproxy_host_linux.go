//go:build linux

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/nextar/pkg/pgproxy"
)

/*
argus-dbproxy on the server: what pooling.setup installs and pooling.remove
takes away. One pool is these files, all named by its port:

	/etc/argus/dbproxy/<port>.json        what it pools (no secret), 0644
	/etc/argus/dbproxy/<port>.upstream    the URL with the role's password, 0600 root
	/etc/argus/dbproxy/<port>.userlist    the role's SCRAM verifier, 0600 root
	/etc/systemd/system/argus-dbproxy-<port>.service

The service runs `argus-agent dbproxy` as a systemd dynamic user, with the
two secrets handed over as credentials and the file system read-only, so a
pool's process can read neither the agent's state nor another pool's
password. Removing a pool stops the service and deletes exactly these
files; the database itself is never touched.
*/

// dbproxyHost is where pools are installed and how systemd is driven.
// Tests set Root to a temporary directory and Systemctl to a recorder.
type dbproxyHost struct {
	Root       string
	Executable string
	Systemctl  func(ctx context.Context, args ...string) error
	// Runtime is where a pool's runtime directory is ("/run").
	Runtime string
	// SignIn proves a role's password, upstream and then through the pool.
	SignIn func(ctx context.Context, port int, user, pw, database string, tries int) error
	// Free reports whether a port can be listened on; Holder names what
	// listens on one that is not, when it can tell.
	Free   func(port int) bool
	Holder func(port int) (tunnel.PortHolder, bool)
	// Prove signs in to one server of a database proxy's route, as the
	// proxy will (dbproxy_hub_linux.go); Push hands a running proxy its
	// passwords and has it reload.
	Prove func(ctx context.Context, r hubRoute, server, pw, ca string) error
	Push  func(ctx context.Context, path string, s hubSecrets) error
	// ProveLookup signs in as a proxy's lookup role and runs the lookup.
	ProveLookup func(ctx context.Context, l tunnel.DBProxyLookup, pw string) error
	// Databases lists the databases on this server's Postgres at port,
	// signing in as the lookup role.
	Databases func(ctx context.Context, l tunnel.DBProxyLookup, pw string, port int) ([]string, error)
	// OwnLookup makes Argus's own lookup role on the Postgres at port, for
	// replacing a PgBouncer with no lookup role named, and returns its password.
	OwnLookup func(ctx context.Context, port int, apps []string, all bool) (ownLookupMade, error)
	// SocketDir is the first usable of dirs and its group; nil looks.
	SocketDir func(dirs []string) (string, string, error)
	// SocketAnswers says something listens on a unix socket.
	SocketAnswers func(path string) bool
	// Bouncers are the PgBouncers on this server; UnitOf a process's
	// systemd service; UnitState whether a unit is active and enabled.
	Bouncers  func() []pgBouncerSeen
	UnitOf    func(pid string) string
	UnitState func(ctx context.Context, unit string) (bool, bool)
	// Files writes, removes and makes the pools' files. The agent's own
	// sandbox has /etc read only, so on a server it is the dbproxy-file
	// helper (dbproxy_files_linux.go); nil changes them here, for tests.
	Files func(ctx context.Context, op dbproxyFileOp) error
	// ActiveState is a unit's systemd ActiveState.
	ActiveState func(ctx context.Context, unit string) string
	// Journal is what unit wrote since then, its own words first, or "".
	Journal func(ctx context.Context, unit string, since time.Time) string
}

// dbproxyConfig is <port>.json.
type dbproxyConfig struct {
	Database     string `json:"database"`
	Role         string `json:"role"`
	Port         int    `json:"port"`
	Listen       string `json:"listen"`
	UpstreamPort int    `json:"upstreamPort"`
	MaxConns     int    `json:"maxConns"`
	MaxClients   int    `json:"maxClients"`
	Replication  int    `json:"replication,omitempty"`
	CreatedBy    string `json:"createdBy,omitempty"`
	CreatedAt    string `json:"createdAt,omitempty"`
	// Pinning is the pool's session pinning; absent is the default, on.
	Pinning *tunnel.PGPinning `json:"pinning,omitempty"`
}

// pinning is the config's session pinning, the default when it has none.
func (c dbproxyConfig) pinning() tunnel.PGPinning {
	if c.Pinning == nil {
		return tunnel.PGPinning{}
	}
	return *c.Pinning
}

// same reports whether two configs say the same thing.
func (c dbproxyConfig) same(o dbproxyConfig) bool {
	a, b := c, o
	a.Pinning, b.Pinning = nil, nil
	return a == b && c.pinning().Equal(o.pinning())
}

func readDBProxyConfig(path string) (dbproxyConfig, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return dbproxyConfig{}, err
	}
	var c dbproxyConfig
	if err := json.Unmarshal(b, &c); err != nil {
		return dbproxyConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	if c.Listen == "" || c.MaxConns < 1 {
		return dbproxyConfig{}, fmt.Errorf("%s: not an argus-dbproxy config", path)
	}
	return c, nil
}

func (h dbproxyHost) dir() string { return filepath.Join(h.Root, "etc", "argus", "dbproxy") }

func (h dbproxyHost) path(port int, ext string) string {
	return filepath.Join(h.dir(), strconv.Itoa(port)+ext)
}

func dbproxyUnitName(port int) string { return "argus-dbproxy-" + strconv.Itoa(port) + ".service" }

func (h dbproxyHost) unitPath(port int) string {
	return filepath.Join(h.Root, "etc", "systemd", "system", dbproxyUnitName(port))
}

func (h dbproxyHost) statsPath(port int) string {
	return filepath.Join(h.Runtime, "argus-dbproxy-"+strconv.Itoa(port), dbproxyStatsSocket)
}

// unit is the service's systemd unit. Paths are the server's own, not
// under Root: Root only moves where tests write.
func (h dbproxyHost) unit(c dbproxyConfig) string {
	base := "/etc/argus/dbproxy/" + strconv.Itoa(c.Port)
	return strings.Join([]string{
		"# Written by the Argus agent (Databases > Pooling). Removing the pool in the console removes this.",
		"[Unit]",
		fmt.Sprintf("Description=argus-dbproxy: %s as %s on port %d", c.Database, c.Role, c.Port),
		"After=network-online.target postgresql.service",
		"Wants=network-online.target",
		"",
		"[Service]",
		fmt.Sprintf("ExecStart=%s dbproxy %s.json", h.Executable, base),
		// A reload applies a new server connection count live (pooling.edit).
		"ExecReload=/bin/kill -HUP $MAINPID",
		"DynamicUser=yes",
		fmt.Sprintf("LoadCredential=upstream:%s.upstream", base),
		fmt.Sprintf("LoadCredential=userlist:%s.userlist", base),
		fmt.Sprintf("RuntimeDirectory=argus-dbproxy-%d", c.Port),
		"RuntimeDirectoryMode=0700",
		"Restart=on-failure",
		"RestartSec=2",
		fmt.Sprintf("LimitNOFILE=%d", c.MaxClients+c.MaxConns+256),
		"NoNewPrivileges=yes",
		"ProtectSystem=strict",
		"ProtectHome=yes",
		"PrivateTmp=yes",
		"PrivateDevices=yes",
		"CapabilityBoundingSet=",
		"RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX",
		"",
		"[Install]",
		"WantedBy=multi-user.target",
		"",
	}, "\n")
}

// upstreamURL is how the pool reaches Postgres: over loopback, as the role.
// Loopback because a dynamic user cannot pass a peer check on the socket,
// and a host line for 127.0.0.1 is what every packaged pg_hba.conf has.
func upstreamURL(c dbproxyConfig, password string) string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(c.Role, password),
		Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(c.UpstreamPort)), Path: "/" + c.Database,
		RawQuery: "sslmode=prefer&application_name=argus-dbproxy"}
	return u.String()
}

// configs is every pool installed on this server, by port.
func (h dbproxyHost) configs() []dbproxyConfig {
	entries, err := os.ReadDir(h.dir())
	if err != nil {
		return nil
	}
	var out []dbproxyConfig
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		if c, err := readDBProxyConfig(filepath.Join(h.dir(), e.Name())); err == nil {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b dbproxyConfig) int { return a.Port - b.Port })
	return out
}

// list is database's pools, live.
func (h dbproxyHost) list(ctx context.Context, database string) []tunnel.PGPool {
	out := []tunnel.PGPool{}
	for _, c := range h.configs() {
		if c.Database != database {
			continue
		}
		p := tunnel.PGPool{Port: c.Port, Database: c.Database, Role: c.Role, MaxConns: c.MaxConns,
			MaxClients: c.MaxClients, Replication: c.Replication, CreatedBy: c.CreatedBy, CreatedAt: c.CreatedAt, Pinning: c.pinning()}
		st, err := readDBProxyStats(ctx, h.statsPath(c.Port))
		if err != nil {
			p.Error = dbproxyWhy(err, c.Port)
		} else {
			p.Running, p.Clients, p.Waiting = true, st.Clients, st.Waiting
			p.Total, p.Idle, p.InUse = st.Total, st.Idle, st.InUse
			p.Acquires, p.WaitedMS, p.Timeouts, p.StartedAt = st.Acquires, st.WaitedMS, st.Timeouts, st.StartedAt
			p.Reloadable = st.Reloadable
			p.PinningKnown, p.Pinned, p.MaxPinned, p.PinsRefused = st.PinningKnown, st.Pinned, st.MaxPinned, st.PinsRefused
			p.PinnedClients = st.PinnedClients
		}
		out = append(out, p)
	}
	return out
}

func dbproxyWhy(err error, port int) string {
	if errors.Is(err, os.ErrNotExist) {
		return "the pool is not running; systemctl status " + dbproxyUnitName(port) + " on the server says why"
	}
	return "the pool does not answer: " + err.Error()
}

// setup installs and starts a pool, and proves it by signing in through it.
// What is written is taken away again if any step fails.
func (h dbproxyHost) setup(ctx context.Context, db tunnel.GrantDB, spec tunnel.PGPoolSpec, by string) error {
	if spec.Port == db.Port {
		return fmt.Errorf("port %d is Postgres's own; choose another for the pool", spec.Port)
	}
	if _, err := os.Stat(h.path(spec.Port, ".json")); err == nil {
		return fmt.Errorf("a pool already listens on port %d", spec.Port)
	}
	if !h.Free(spec.Port) {
		return h.portBusy(spec.Port)
	}
	// The password is proved before anything is written: a pool that
	// cannot log in would only fail every application that tries it.
	if err := h.SignIn(ctx, db.Port, spec.Role, spec.Password, db.Name, 1); err != nil {
		return fmt.Errorf("Postgres refused %s with that password over 127.0.0.1: %w", spec.Role, err)
	}
	c := dbproxyConfig{Database: db.Name, Role: spec.Role, Port: spec.Port, Listen: net.JoinHostPort("", strconv.Itoa(spec.Port)),
		UpstreamPort: db.Port, MaxConns: spec.MaxConns, MaxClients: spec.MaxClients, Replication: valueOr(spec.Replication, 0),
		CreatedBy: by, CreatedAt: time.Now().UTC().Format(time.RFC3339), Pinning: spec.Pinning}
	files, err := h.files(c, spec.Password)
	if err != nil {
		return err
	}
	undo := func() { _ = h.remove(context.WithoutCancel(ctx), c.Port) }
	if err := h.mkdir(h.dir()); err != nil {
		return err
	}
	if err := h.mkdir(filepath.Dir(h.unitPath(c.Port))); err != nil {
		return err
	}
	for _, f := range files {
		if err := h.write(f.path, f.body, f.mode); err != nil {
			undo()
			return err
		}
	}
	unit := dbproxyUnitName(c.Port)
	for _, args := range [][]string{{"daemon-reload"}, {"enable", "--now", unit}} {
		if err := h.Systemctl(ctx, args...); err != nil {
			undo()
			return err
		}
	}
	if err := h.SignIn(ctx, c.Port, spec.Role, spec.Password, db.Name, 8); err != nil {
		undo()
		return fmt.Errorf("the pool started but signing in through port %d failed, so it was removed again: %w", c.Port, err)
	}
	return nil
}

// poolFile is one file a pool is made of.
type poolFile struct {
	path string
	body string
	mode os.FileMode
}

// files is what a pool is installed as. Without a password, the two secrets
// are left out: an edit that keeps the password keeps the files that hold it.
func (h dbproxyHost) files(c dbproxyConfig, password string) ([]poolFile, error) {
	conf, _ := json.MarshalIndent(c, "", "  ")
	out := []poolFile{
		{h.path(c.Port, ".json"), string(conf) + "\n", 0o644},
		{h.unitPath(c.Port), h.unit(c), 0o644},
	}
	if password == "" {
		return out, nil
	}
	verifier, err := pgproxy.HashPassword(password)
	if err != nil {
		return nil, err
	}
	return append([]poolFile{
		{h.path(c.Port, ".upstream"), upstreamURL(c, password) + "\n", 0o600},
		{h.path(c.Port, ".userlist"), c.Role + ":" + verifier + "\n", 0o600},
	}, out...), nil
}

// edit changes a pool in place and says how: "POOL RELOAD" when a new
// server connection count was applied live, "POOL RESTART" when the pool
// was restarted and its clients reconnected. Only the server connection
// count can change live: the application connection count is the
// listener's, and systemd hands the password over only at start. A pool
// started by an older agent cannot reload, and is restarted.
//
// The new password is proved before anything is written, as for setup. If
// the pool does not come back as asked, the files are put back as they were
// and it is restarted on them.
func (h dbproxyHost) edit(ctx context.Context, db tunnel.GrantDB, spec tunnel.PGPoolSpec) (string, error) {
	old, err := readDBProxyConfig(h.path(spec.Port, ".json"))
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("no pool listens on port %d", spec.Port)
	}
	if err != nil {
		return "", err
	}
	if old.Database != db.Name {
		return "", fmt.Errorf("the pool on port %d is for %s, not %s", spec.Port, old.Database, db.Name)
	}
	next := old
	if spec.MaxConns > 0 {
		next.MaxConns = spec.MaxConns
	}
	if spec.MaxClients > 0 {
		next.MaxClients = spec.MaxClients
	}
	next.Replication = valueOr(spec.Replication, old.Replication)
	if spec.Pinning != nil {
		next.Pinning = spec.Pinning
	}
	if err := next.pinning().Validate(next.MaxConns); err != nil {
		return "", err
	}
	if next.same(old) && spec.Password == "" {
		return "", errors.New("nothing to change: the pool already has these settings")
	}
	if spec.Password != "" {
		if err := h.SignIn(ctx, old.UpstreamPort, old.Role, spec.Password, db.Name, 1); err != nil {
			return "", fmt.Errorf("Postgres refused %s with that password over 127.0.0.1: %w", old.Role, err)
		}
	}

	files, err := h.files(next, spec.Password)
	if err != nil {
		return "", err
	}
	saved, err := snapshot(files)
	if err != nil {
		return "", err
	}
	tag, err := h.apply(ctx, old, next, files, spec.Password)
	if err == nil {
		return tag, nil
	}
	if rerr := h.putBack(context.WithoutCancel(ctx), next.Port, saved); rerr != nil {
		return "", fmt.Errorf("%w; putting the pool back as it was also failed: %v", err, rerr)
	}
	return "", fmt.Errorf("%w; the pool was put back as it was", err)
}

// apply writes the new files and has the running pool take them.
func (h dbproxyHost) apply(ctx context.Context, old, next dbproxyConfig, files []poolFile, password string) (string, error) {
	for _, f := range files {
		if err := h.write(f.path, f.body, f.mode); err != nil {
			return "", err
		}
	}
	if err := h.Systemctl(ctx, "daemon-reload"); err != nil {
		return "", err
	}
	unit := dbproxyUnitName(next.Port)
	before, err := readDBProxyStats(ctx, h.statsPath(next.Port))
	// The proxy fixes its listener, and with it the replication limit, at start.
	live := err == nil && before.Reloadable && password == "" && next.MaxClients == old.MaxClients &&
		next.Replication == old.Replication
	if live {
		if err := h.Systemctl(ctx, "reload", unit); err != nil {
			return "", err
		}
		return "POOL RELOAD", h.await(ctx, next, before.Reloads)
	}
	if err := h.Systemctl(ctx, "restart", unit); err != nil {
		return "", err
	}
	if err := h.await(ctx, next, -1); err != nil {
		return "", err
	}
	if password != "" {
		if err := h.SignIn(ctx, next.Port, next.Role, password, next.Database, 8); err != nil {
			return "", fmt.Errorf("the pool restarted but signing in through port %d with the new password failed: %w", next.Port, err)
		}
	}
	return "POOL RESTART", nil
}

// awaitTimeout bounds how long an edit waits for the pool to report the new
// size, after a reload or a restart.
var awaitTimeout = 15 * time.Second

// await waits until the pool reports next's server connection count, after
// more reloads than reloads (-1 for a restart, where any answer is new).
func (h dbproxyHost) await(ctx context.Context, next dbproxyConfig, reloads int64) error {
	ctx, cancel := context.WithTimeout(ctx, awaitTimeout)
	defer cancel()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	last := errors.New("it did not answer")
	for {
		st, err := readDBProxyStats(ctx, h.statsPath(next.Port))
		switch {
		case err != nil:
			last = err
		case st.Reloads > reloads && st.ReloadError != "":
			return fmt.Errorf("the pool refused the change: %s", st.ReloadError)
		case st.Reloads > reloads && st.MaxConns == next.MaxConns:
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the pool on port %d did not take the change: %w", next.Port, last)
		case <-tick.C:
		}
	}
}

// savedFile is a file as it was before an edit; gone if there was none.
type savedFile struct {
	poolFile
	gone bool
}

func snapshot(files []poolFile) ([]savedFile, error) {
	out := make([]savedFile, 0, len(files))
	for _, f := range files {
		b, err := os.ReadFile(f.path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			out = append(out, savedFile{poolFile: f, gone: true})
		case err != nil:
			return nil, err
		default:
			out = append(out, savedFile{poolFile: poolFile{f.path, string(b), f.mode}})
		}
	}
	return out, nil
}

// putBack restores what an edit changed and restarts the pool on it.
func (h dbproxyHost) putBack(ctx context.Context, port int, saved []savedFile) error {
	var errs []error
	for _, f := range saved {
		if f.gone {
			if err := h.remove1(f.path); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if err := h.write(f.path, f.body, f.mode); err != nil {
			errs = append(errs, err)
		}
	}
	if err := h.Systemctl(ctx, "daemon-reload"); err != nil {
		errs = append(errs, err)
	}
	if err := h.Systemctl(ctx, "restart", dbproxyUnitName(port)); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// remove stops a pool and deletes what setup wrote. Removing one that is
// not there is not an error, so a half-finished setup can always be undone.
func (h dbproxyHost) remove(ctx context.Context, port int) error {
	unit := dbproxyUnitName(port)
	var errs []error
	if _, err := os.Stat(h.unitPath(port)); err == nil {
		if err := h.Systemctl(ctx, "disable", "--now", unit); err != nil {
			errs = append(errs, err)
		}
	}
	for _, p := range []string{h.unitPath(port), h.path(port, ".json"), h.path(port, ".upstream"), h.path(port, ".userlist")} {
		if err := h.remove1(p); err != nil {
			errs = append(errs, err)
		}
	}
	if err := h.Systemctl(ctx, "daemon-reload"); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// writeExact writes through a temporary file with exactly mode (umask aside), so a reader (systemd)
// never sees half a file, and a secret is never briefly too readable.
func writeExact(path string, body []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".argus-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// defaultDBProxyHost is the real server.
func defaultDBProxyHost(executable string) (dbproxyHost, poolingRefusal) {
	h := dbproxyHost{Root: "/", Runtime: "/run", Executable: executable, SignIn: pgSignIn, Free: portFree, Holder: portHolder,
		Prove: proveServer, Push: pushHubSecrets, Files: dbproxyFileHelper(executable),
		ProveLookup: proveLookup, Databases: lookupDatabases, OwnLookup: ownLookup(helperAdmin(PostgresConfig{Helper: executable}), localSocketDir), SocketAnswers: socketAnswers,
		Bouncers: func() []pgBouncerSeen { return pgLocator{root: "/"}.locate().Bouncers }, UnitOf: unitOfPid, UnitState: unitState, ActiveState: activeState, Journal: unitJournal,
		Systemctl: func(ctx context.Context, args ...string) error {
			cctx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			cmd := exec.CommandContext(cctx, "systemctl", args...)
			// Debian's pgbouncer also ships a SysV script, and enable or
			// disable would then run update-rc.d, which writes /etc/rc*.d:
			// read only in the agent's sandbox, so Keep the pool failed. The
			// native unit is what systemd starts; the SysV links are ignored
			// beside it.
			cmd.Env = append(os.Environ(), "SYSTEMCTL_SKIP_SYSV=1")
			out, err := cmd.CombinedOutput()
			if err != nil {
				why := strings.TrimSpace(string(out))
				switch {
				case cctx.Err() != nil:
					why = "did not finish within a minute"
				case why == "":
					why = err.Error()
				}
				return fmt.Errorf("systemctl %s: %s", strings.Join(args, " "), why)
			}
			return nil
		}}
	switch {
	case os.Geteuid() != 0:
		return h, poolingRefusal{tunnel.PoolingNotRoot, "the agent does not run as root here, so it cannot install a service"}
	case !systemdRuns():
		return h, poolingRefusal{tunnel.PoolingNoSystemd, "this server does not run systemd, which argus-dbproxy runs under"}
	case executable == "":
		return h, poolingRefusal{tunnel.PoolingNoProgram, "the agent could not tell where its own program is"}
	}
	return h, poolingRefusal{}
}

func systemdRuns() bool {
	_, err := os.Stat("/run/systemd/system")
	return err == nil
}

func portFree(port int) bool {
	ln, err := net.Listen("tcp", net.JoinHostPort("", strconv.Itoa(port)))
	if err != nil {
		return false
	}
	ln.Close()
	return true
}

// portHolder names the process listening on port, from the kernel's
// socket tables.
func portHolder(port int) (tunnel.PortHolder, bool) {
	ls, _ := listeningSockets("/proc")
	for _, l := range ls {
		if l.Port == port && l.Process != "" {
			return tunnel.PortHolder{Port: port, Process: l.Process, Unit: l.Unit, Pid: l.pid}, true
		}
	}
	return tunnel.PortHolder{}, false
}

// valueOr is *p, or fallback when p is nil.
func valueOr(p *int, fallback int) int {
	if p == nil {
		return fallback
	}
	return *p
}
