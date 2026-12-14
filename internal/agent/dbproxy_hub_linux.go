//go:build linux

package agent

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gsoultan/caduceus/wire"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
A database proxy of its own (tunnel/dbproxy.go): one argus-dbproxy service on
this server in front of Postgres databases on other servers, each with its
replicas. Its files, all named by the proxy's port beside DBA > Pooling's:

	/etc/argus/dbproxy/<port>.json           what it routes (no secret), 0644
	/etc/argus/dbproxy/<port>.secrets        each route's password, 0600 root
	/etc/argus/dbproxy/<port>-<name>.ca.pem  a route's CA certificate, 0644
	/etc/argus/dbproxy/<port>.tls.crt/.key   the proxy's own TLS, when asked
	/etc/systemd/system/argus-dbproxy-<port>.service

The unit is DynamicUser like a pool's. The secrets reach the service as a
systemd credential at start, and every later change reaches the running
proxy over a socket in its runtime directory (control.sock), which only the
service's own account and root can open: the agent writes the files, then
hands the running proxy the passwords, and pgproxy.Reload applies the new
routes without dropping a client. A proxy with no route is not running:
pgproxy has nothing to serve, so the unit is enabled with the first route
and disabled with the last.
*/

// dbproxyHubKind marks a proxy's config file, which a pool's lacks.
const dbproxyHubKind = "hub"

// hubControlSocket is the reload socket in the proxy's runtime directory.
const hubControlSocket = "control.sock"

// hubMu serialises changes to proxies on this server: two admins at once
// must not interleave a write and a reload.
var hubMu sync.Mutex

// hubConfig is <port>.json for a proxy of its own.
type hubConfig struct {
	Kind        string `json:"kind"`
	Port        int    `json:"port"`
	Listen      string `json:"listen"`
	MaxClients  int    `json:"maxClients"`
	ClientTLS   bool   `json:"clientTls,omitempty"`
	Replication int    `json:"replication,omitempty"`
	// Socket is the unix socket the proxy also listens on, if any.
	Socket string `json:"socket,omitempty"`
	// SocketGroup is the group that may write Socket's directory, which
	// the service joins to make its socket there.
	SocketGroup string `json:"socketGroup,omitempty"`
	// Lookup is how any-user routes' applications are checked; its role's
	// password is in the secrets.
	Lookup    *tunnel.DBProxyLookup `json:"lookup,omitempty"`
	CreatedBy string                `json:"createdBy,omitempty"`
	CreatedAt string                `json:"createdAt,omitempty"`
	Routes    []hubRoute            `json:"routes"`
}

// hubRoute is one database behind the proxy.
type hubRoute struct {
	Name         string            `json:"name"`
	Host         string            `json:"host"`
	Port         int               `json:"port"`
	Database     string            `json:"database"`
	Role         string            `json:"role"`
	AnyUser      bool              `json:"anyUser,omitempty"`
	SSLMode      string            `json:"sslmode"`
	HasCA        bool              `json:"hasCa,omitempty"`
	MaxConns     int               `json:"maxConns"`
	Pinning      *tunnel.PGPinning `json:"pinning,omitempty"`
	Replicas     []string          `json:"replicas,omitempty"`
	ReadName     string            `json:"readName,omitempty"`
	ReadMaxConns int               `json:"readMaxConns,omitempty"`
}

// hubSecrets is <port>.secrets, and what a reload hands the proxy.
type hubSecrets struct {
	// Passwords is each route's role's password, by route name. An
	// any-user route has none.
	Passwords map[string]string `json:"passwords"`
	// Lookup is the lookup role's password.
	Lookup string `json:"lookup,omitempty"`
}

// anyUser says some route of the proxy serves every role, and so needs
// the lookup.
func (c hubConfig) anyUser() bool {
	return slices.ContainsFunc(c.Routes, func(r hubRoute) bool { return r.AnyUser })
}

func (r hubRoute) pinning() tunnel.PGPinning {
	if r.Pinning == nil {
		return tunnel.PGPinning{}
	}
	return *r.Pinning
}

// servers is the route's first server and its replicas, as host:port.
func (r hubRoute) servers() []string {
	return append([]string{net.JoinHostPort(r.Host, strconv.Itoa(r.Port))}, r.Replicas...)
}

// names is what applications ask for: the route's name, and its read name.
func (r hubRoute) names() []string {
	if r.ReadName == "" {
		return []string{r.Name}
	}
	return []string{r.Name, r.ReadName}
}

func readHubConfig(path string) (hubConfig, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return hubConfig{}, err
	}
	var c hubConfig
	if err := json.Unmarshal(b, &c); err != nil {
		return hubConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	if c.Kind != dbproxyHubKind || c.Listen == "" || c.Port == 0 {
		return hubConfig{}, fmt.Errorf("%s: not a database proxy's config", path)
	}
	return c, nil
}

func readHubSecrets(path string) (hubSecrets, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return hubSecrets{}, err
	}
	var s hubSecrets
	if err := json.Unmarshal(b, &s); err != nil {
		return hubSecrets{}, errors.New("the proxy's secrets file cannot be read")
	}
	if s.Passwords == nil {
		s.Passwords = map[string]string{}
	}
	return s, nil
}

// hubCAName is a route's CA file name, beside the config.
func hubCAName(port int, name string) string { return strconv.Itoa(port) + "-" + name + ".ca.pem" }

func (h dbproxyHost) caPath(port int, name string) string {
	return filepath.Join(h.dir(), hubCAName(port, name))
}

// hubs is every proxy of its own on this server, by port.
func (h dbproxyHost) hubs() []hubConfig {
	entries, err := os.ReadDir(h.dir())
	if err != nil {
		return nil
	}
	var out []hubConfig
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		if c, err := readHubConfig(filepath.Join(h.dir(), e.Name())); err == nil {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b hubConfig) int { return a.Port - b.Port })
	return out
}

// hubList is every proxy, live.
func (h dbproxyHost) hubList(ctx context.Context) []tunnel.DBProxy {
	out := []tunnel.DBProxy{}
	for _, c := range h.hubs() {
		p := tunnel.DBProxy{Port: c.Port, MaxClients: c.MaxClients, ClientTLS: c.ClientTLS, Replication: c.Replication,
			Socket: c.Socket, Lookup: c.Lookup, CreatedBy: c.CreatedBy, CreatedAt: c.CreatedAt, Routes: []tunnel.DBProxyRouteAt{}}
		var live map[string]hubPoolStat
		users := map[string]int{}
		if len(c.Routes) > 0 {
			st, err := readHubStats(ctx, h.statsPath(c.Port))
			if err != nil {
				p.Error = dbproxyWhy(err, c.Port)
			} else {
				p.Running, p.Clients, p.StartedAt = true, st.Clients, st.StartedAt
				live = make(map[string]hubPoolStat, len(st.Routes))
				for _, r := range st.Routes {
					live[r.Database] = addPoolStat(live[r.Database], r)
					if r.User != "" {
						users[r.Database]++
					}
				}
			}
		}
		for _, r := range c.Routes {
			at := tunnel.DBProxyRouteAt{Name: r.Name, Host: r.Host, Port: r.Port, Database: r.Database, Role: r.Role,
				AnyUser: r.AnyUser, Users: users[r.Name], SSLMode: r.SSLMode, HasCA: r.HasCA, MaxConns: r.MaxConns, Pinning: r.pinning(),
				Replicas: r.Replicas, ReadName: r.ReadName, ReadMaxConns: r.ReadMaxConns}
			if w, ok := live[r.Name]; ok {
				at.DBProxyPoolStat = w.DBProxyPoolStat
				at.Servers = w.Hosts
			}
			if rd, ok := live[r.ReadName]; ok && r.ReadName != "" {
				read := rd.DBProxyPoolStat
				at.Read = &read
				if len(at.Servers) == 0 {
					at.Servers = rd.Hosts
				}
			}
			p.Routes = append(p.Routes, at)
		}
		out = append(out, p)
	}
	return out
}

// addPoolStat adds one pgproxy pool's counts to a database's: an any-user
// route has one pool per role, and the console shows the database's whole.
func addPoolStat(sum, p hubPoolStat) hubPoolStat {
	a, b := &sum.DBProxyPoolStat, p.DBProxyPoolStat
	a.Total += b.Total
	a.Idle += b.Idle
	a.InUse += b.InUse
	a.Waiting += b.Waiting
	a.Acquires += b.Acquires
	a.WaitedMS += b.WaitedMS
	a.Timeouts += b.Timeouts
	a.Pinned += b.Pinned
	a.MaxPinned += b.MaxPinned
	a.PinsRefused += b.PinsRefused
	a.Transactions += b.Transactions
	a.Queries += b.Queries
	sum.Database = p.Database
	if len(sum.Hosts) == 0 {
		sum.Hosts = p.Hosts
	}
	return sum
}

// hubDo runs one operation and answers with the proxies after it.
func (h dbproxyHost) hubDo(ctx context.Context, op tunnel.DBProxyOp, by, pw string) tunnel.DBProxyResult {
	res := tunnel.DBProxyResult{Supported: true}
	var err error
	if op.Op != tunnel.DBProxyList {
		hubMu.Lock()
		progress := startProgress(op.Bouncer, op.Op)
		ctx := withProgress(ctx, progress)
		switch op.Op {
		case tunnel.DBProxyCreate:
			err = h.hubCreate(ctx, op, by)
		case tunnel.DBProxyDelete:
			err = h.hubDelete(ctx, op.Port)
		case tunnel.DBProxyRouteAdd, tunnel.DBProxyRouteEdit, tunnel.DBProxyRouteRemove:
			res.Applied, err = h.hubRoute(ctx, op, pw)
		case tunnel.DBProxyLookupSet, tunnel.DBProxyLookupClear:
			res.Applied, err = h.hubLookup(ctx, op, pw)
		case tunnel.PgBouncerRehearse:
			err = h.bouncerRehearse(ctx, op, by, pw)
		case tunnel.PgBouncerReplace:
			res.Applied, err = h.bouncerReplace(ctx, op, by, pw)
		case tunnel.PgBouncerCutover:
			res.Applied, err = h.bouncerCutover(ctx, op)
		case tunnel.PgBouncerRollback:
			err = h.bouncerRollback(ctx, op)
		case tunnel.PgBouncerRetire:
			err = h.bouncerRetire(ctx, op)
		case tunnel.DBProxyAdopt:
			res.Applied, err = h.hubAdopt(ctx, op)
		case tunnel.DBProxySettings:
			res.Applied, err = h.hubSettings(ctx, op)
		default:
			err = fmt.Errorf("unknown database proxy operation %q", op.Op)
		}
		progress.finish(err)
		hubMu.Unlock()
	}
	if pb := (*portBusyError)(nil); errors.As(err, &pb) && pb.holder.Process != "" {
		res.PortHolder = &pb.holder
	}
	if err != nil {
		res.Error = err.Error()
	} else {
		res.OK = true
	}
	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	res.Proxies = h.hubList(lctx)
	res.PgBouncers = h.bouncersFound(lctx)
	cancel()
	return res
}

// hubCreate writes a proxy with no route yet. Nothing runs until the first
// route: the unit is written and left disabled.
func (h dbproxyHost) hubCreate(ctx context.Context, op tunnel.DBProxyOp, by string) error {
	if _, err := os.Stat(h.path(op.Port, ".json")); err == nil {
		return fmt.Errorf("port %d already has a pool or a proxy of Argus's", op.Port)
	}
	if !h.Free(op.Port) {
		return h.portBusy(op.Port)
	}
	c := hubConfig{Kind: dbproxyHubKind, Port: op.Port, Listen: net.JoinHostPort("", strconv.Itoa(op.Port)),
		MaxClients: op.MaxClients, ClientTLS: op.ClientTLS, Replication: op.Replication,
		CreatedBy: by, CreatedAt: time.Now().UTC().Format(time.RFC3339), Routes: []hubRoute{}}
	if op.Socket {
		dir, group, err := h.socketDir()
		if err != nil {
			return err
		}
		c.Socket, c.SocketGroup = filepath.Join(dir, ".s.PGSQL."+strconv.Itoa(op.Port)), group
		if _, err := os.Lstat(c.Socket); err == nil && h.SocketAnswers != nil && h.SocketAnswers(c.Socket) {
			return fmt.Errorf("%s is in use on this server", c.Socket)
		}
	}
	if err := h.mkdir(h.dir()); err != nil {
		return err
	}
	if err := h.mkdir(filepath.Dir(h.unitPath(c.Port))); err != nil {
		return err
	}
	files := []poolFile{{h.path(c.Port, ".secrets"), `{"passwords":{}}` + "\n", 0o600}}
	if c.ClientTLS {
		crt, key, err := selfSignedPEM()
		if err != nil {
			return err
		}
		files = append(files, poolFile{h.path(c.Port, ".tls.crt"), crt, 0o644}, poolFile{h.path(c.Port, ".tls.key"), key, 0o600})
	}
	conf, _ := json.MarshalIndent(c, "", "  ")
	files = append(files, poolFile{h.unitPath(c.Port), h.hubUnit(c), 0o644}, poolFile{h.path(c.Port, ".json"), string(conf) + "\n", 0o644})
	for _, f := range files {
		if err := h.write(f.path, f.body, f.mode); err != nil {
			_ = h.hubDelete(context.WithoutCancel(ctx), c.Port)
			return err
		}
	}
	return h.Systemctl(ctx, "daemon-reload")
}

// hubDelete stops a proxy and removes every file it was made of. Removing
// one that is not there is not an error.
func (h dbproxyHost) hubDelete(ctx context.Context, port int) error {
	if c, err := readDBProxyConfig(h.path(port, ".json")); err == nil {
		return fmt.Errorf("port %d is the pool of %s, not a database proxy; remove it from that database's Pooling panel", port, c.Database)
	}
	var errs []error
	if _, err := os.Stat(h.unitPath(port)); err == nil {
		if err := h.Systemctl(ctx, "disable", "--now", dbproxyUnitName(port)); err != nil {
			errs = append(errs, err)
		}
	}
	paths := []string{h.unitPath(port), h.path(port, ".json"), h.path(port, ".secrets"), h.path(port, ".tls.crt"), h.path(port, ".tls.key")}
	cas, _ := filepath.Glob(filepath.Join(h.dir(), strconv.Itoa(port)+"-*.ca.pem"))
	for _, p := range append(paths, cas...) {
		if err := h.remove1(p); err != nil {
			errs = append(errs, err)
		}
	}
	if err := h.Systemctl(ctx, "daemon-reload"); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// hubRoute adds, changes or removes a route, proves it, and has the proxy
// take it. Anything that fails puts the files back and the proxy as it was.
func (h dbproxyHost) hubRoute(ctx context.Context, op tunnel.DBProxyOp, pw string) (string, error) {
	old, err := readHubConfig(h.path(op.Port, ".json"))
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("no database proxy listens on port %d", op.Port)
	}
	if err != nil {
		return "", err
	}
	secrets, err := readHubSecrets(h.path(op.Port, ".secrets"))
	if err != nil {
		return "", err
	}
	next, nextSecrets, prove, err := planHubRoute(old, secrets, op, pw)
	if err != nil {
		return "", err
	}
	ca := h.caPath(op.Port, op.Route.Name)
	return h.hubCommit(ctx, old, next, secrets, nextSecrets, []string{ca},
		// The CA file is written first: proving the route reads it.
		func() error { return h.writeCA(op) },
		func() error { return h.proveUpstream(ctx, next, nextSecrets, prove) },
		func() error { return h.proveThrough(ctx, next, nextSecrets, prove) })
}

// hubLookup sets or clears the proxy's lookup, proving a new one first.
func (h dbproxyHost) hubLookup(ctx context.Context, op tunnel.DBProxyOp, pw string) (string, error) {
	return h.hubSetLookup(ctx, op, pw, true)
}

// hubSetLookup is hubLookup, proving a lookup it sets by signing in as it
// only with prove.
func (h dbproxyHost) hubSetLookup(ctx context.Context, op tunnel.DBProxyOp, pw string, prove bool) (string, error) {
	old, err := readHubConfig(h.path(op.Port, ".json"))
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("no database proxy listens on port %d", op.Port)
	}
	if err != nil {
		return "", err
	}
	secrets, err := readHubSecrets(h.path(op.Port, ".secrets"))
	if err != nil {
		return "", err
	}
	next, ns := old, secrets
	check := func() error { return nil }
	if op.Op == tunnel.DBProxyLookupClear {
		if old.anyUser() {
			return "", errors.New("a database on this proxy takes any user and is checked through the lookup; change or remove it first")
		}
		next.Lookup, ns.Lookup = nil, ""
	} else {
		if err := passwordProblem(pw); err != nil {
			return "", err
		}
		l := *op.Lookup
		next.Lookup, ns.Lookup = &l, pw
		if prove {
			check = func() error { return h.ProveLookup(ctx, l, pw) }
		}
	}
	return h.hubCommit(ctx, old, next, secrets, ns, nil, nil, check, nil)
}

// hubCommit proves next, writes it, and has the proxy take it; anything
// that fails puts the files back and the proxy as it was. before runs
// after the files are saved, proveFirst before anything else is written,
// and proveAfter once the proxy has taken next.
func (h dbproxyHost) hubCommit(ctx context.Context, old, next hubConfig, secrets, nextSecrets hubSecrets, extra []string,
	before, proveFirst, proveAfter func() error) (string, error) {
	paths := append([]string{h.path(next.Port, ".json"), h.path(next.Port, ".secrets")}, extra...)
	saved, err := snapshot(pathsOnly(paths))
	if err != nil {
		return "", err
	}
	if before != nil {
		if err := before(); err != nil {
			return "", err
		}
	}
	if err := proveFirst(); err != nil {
		_ = h.restore(saved)
		return "", err
	}
	conf, _ := json.MarshalIndent(next, "", "  ")
	sec, _ := json.Marshal(nextSecrets)
	for _, f := range []poolFile{{paths[1], string(sec) + "\n", 0o600}, {paths[0], string(conf) + "\n", 0o644}} {
		if err := h.write(f.path, f.body, f.mode); err != nil {
			_ = h.restore(saved)
			return "", err
		}
	}
	applied, err := h.hubApply(ctx, old, next, nextSecrets)
	if err == nil && proveAfter != nil {
		err = proveAfter()
	}
	if err == nil {
		return applied, nil
	}
	if rerr := h.hubPutBack(context.WithoutCancel(ctx), old, secrets, saved); rerr != nil {
		return "", fmt.Errorf("%w; putting the proxy back as it was also failed: %v", err, rerr)
	}
	return "", fmt.Errorf("%w; the proxy was put back as it was", err)
}

func pathsOnly(paths []string) []poolFile {
	out := make([]poolFile, len(paths))
	for i, p := range paths {
		out[i] = poolFile{path: p, mode: 0o600}
		if strings.HasSuffix(p, ".json") || strings.HasSuffix(p, ".pem") {
			out[i].mode = 0o644
		}
	}
	return out
}

func (h dbproxyHost) restore(saved []savedFile) error {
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
	return errors.Join(errs...)
}

// writeCA writes, replaces or removes the route's CA file as op says.
func (h dbproxyHost) writeCA(op tunnel.DBProxyOp) error {
	path := h.caPath(op.Port, op.Route.Name)
	switch {
	case op.Op == tunnel.DBProxyRouteRemove, op.Route.SSLMode == tunnel.SSLDisable:
		if err := h.remove1(path); err != nil {
			return err
		}
	case op.Route.CACert != "":
		return h.write(path, strings.TrimSpace(op.Route.CACert)+"\n", 0o644)
	}
	return nil
}

// planHubRoute is the config and secrets after op, and the routes whose
// servers must be proved: those whose upstream or password changed.
func planHubRoute(old hubConfig, secrets hubSecrets, op tunnel.DBProxyOp, pw string) (hubConfig, hubSecrets, []string, error) {
	next := old
	next.Routes = slices.Clone(old.Routes)
	// The lookup's password is carried over: a route change keeps it.
	ns := hubSecrets{Passwords: make(map[string]string, len(secrets.Passwords)+1), Lookup: secrets.Lookup}
	for k, v := range secrets.Passwords {
		ns.Passwords[k] = v
	}
	in := *op.Route
	i := slices.IndexFunc(old.Routes, func(o hubRoute) bool { return o.Name == in.Name })
	switch op.Op {
	case tunnel.DBProxyRouteRemove:
		if i < 0 {
			return next, ns, nil, fmt.Errorf("the proxy on port %d has no database %s", op.Port, in.Name)
		}
		next.Routes = slices.Delete(next.Routes, i, i+1)
		delete(ns.Passwords, in.Name)
		return next, ns, nil, nil

	case tunnel.DBProxyRouteAdd:
		if i >= 0 {
			return next, ns, nil, fmt.Errorf("the proxy on port %d already has a database %s", op.Port, in.Name)
		}
		if len(next.Routes) >= tunnel.DBProxyMaxRoutes {
			return next, ns, nil, fmt.Errorf("a proxy holds at most %d databases; start another on another port", tunnel.DBProxyMaxRoutes)
		}
		r := hubRoute{Name: in.Name, Host: in.Host, Port: in.Port, Database: in.Database, Role: in.Role, AnyUser: in.AnyUser,
			SSLMode: in.SSLMode, HasCA: in.CACert != "", MaxConns: in.MaxConns, Pinning: in.Pinning, Replicas: in.Replicas,
			ReadName: in.ReadName, ReadMaxConns: in.ReadMaxConns}
		if err := usableNames(next, r, -1); err != nil {
			return next, ns, nil, err
		}
		if r.AnyUser {
			if old.Lookup == nil {
				return next, ns, nil, errors.New("a database that takes any user needs the proxy's lookup first: the role it checks applications against Postgres with")
			}
			// Nothing to prove without an application's password: each
			// one's own sign-in is checked by Postgres as it connects.
			next.Routes = append(next.Routes, r)
			return next, ns, nil, nil
		}
		if err := passwordProblem(pw); err != nil {
			return next, ns, nil, err
		}
		if err := sameRolePassword(next, ns, r.Role, r.Name, pw); err != nil {
			return next, ns, nil, err
		}
		next.Routes = append(next.Routes, r)
		ns.Passwords[r.Name] = pw
		return next, ns, []string{r.Name}, nil

	case tunnel.DBProxyRouteEdit:
		if i < 0 {
			return next, ns, nil, fmt.Errorf("the proxy on port %d has no database %s", op.Port, in.Name)
		}
		r, moved := mergeHubRoute(next.Routes[i], in)
		if r.AnyUser && !tunnel.LoopbackHost(r.Host) {
			return next, ns, nil, errors.New("a database that takes any user stays on this server: the proxy checks its applications against this server's Postgres")
		}
		if err := r.pinning().Validate(r.MaxConns); err != nil {
			return next, ns, nil, err
		}
		if err := usableNames(next, r, i); err != nil {
			return next, ns, nil, err
		}
		next.Routes[i] = r
		prove := []string{}
		if moved && !r.AnyUser {
			prove = append(prove, r.Name)
		}
		if op.NewPassword {
			if r.AnyUser {
				return next, ns, nil, fmt.Errorf("%s takes any user and keeps no password", r.Name)
			}
			if err := passwordProblem(pw); err != nil {
				return next, ns, nil, err
			}
			// One password per role: the proxy checks applications against
			// one verifier for it, so every route signing in as the role
			// takes the new one, and each is proved with it.
			for _, o := range next.Routes {
				if o.Role == r.Role {
					ns.Passwords[o.Name] = pw
					if !slices.Contains(prove, o.Name) {
						prove = append(prove, o.Name)
					}
				}
			}
		}
		return next, ns, prove, nil
	}
	return next, ns, nil, fmt.Errorf("unknown route operation %q", op.Op)
}

// mergeHubRoute applies an edit's set fields, and says whether the servers,
// database or TLS changed, which must then be proved.
func mergeHubRoute(r hubRoute, in tunnel.DBProxyRoute) (hubRoute, bool) {
	before := r
	if in.Host != "" {
		r.Host = in.Host
	}
	if in.Port != 0 {
		r.Port = in.Port
	}
	if in.Database != "" {
		r.Database = in.Database
	}
	if in.SSLMode != "" {
		r.SSLMode = in.SSLMode
	}
	if r.SSLMode == tunnel.SSLDisable {
		r.HasCA = false
	} else if in.CACert != "" {
		r.HasCA = true
	}
	if in.MaxConns > 0 {
		r.MaxConns = in.MaxConns
	}
	if in.Pinning != nil {
		r.Pinning = in.Pinning
	}
	if in.ReplicasSet {
		r.Replicas = in.Replicas
	}
	if in.ReadName != "" {
		r.ReadName = in.ReadName
	}
	if in.ReadMaxConns > 0 {
		r.ReadMaxConns = in.ReadMaxConns
	}
	if len(r.Replicas) == 0 {
		r.ReadName, r.ReadMaxConns = "", 0
	} else {
		if r.ReadName == "" {
			r.ReadName = tunnel.DBProxyReadName(r.Name)
		}
		if r.ReadMaxConns == 0 {
			r.ReadMaxConns = r.MaxConns
		}
	}
	moved := r.Host != before.Host || r.Port != before.Port || r.Database != before.Database || r.SSLMode != before.SSLMode ||
		in.CACert != "" || !slices.Equal(r.Replicas, before.Replicas)
	return r, moved
}

// usableNames refuses a name or read name another route of the proxy has.
func usableNames(c hubConfig, r hubRoute, self int) error {
	for i, o := range c.Routes {
		if i == self {
			continue
		}
		for _, n := range r.names() {
			if slices.Contains(o.names(), n) {
				return fmt.Errorf("applications already reach %s on this proxy as %s; choose another name", n, o.Name)
			}
		}
	}
	return nil
}

func passwordProblem(pw string) error {
	switch {
	case pw == "":
		return errors.New("the role's password is needed: the proxy signs in to Postgres as that role")
	case len(pw) > tunnel.DBProxyMaxPassword:
		return fmt.Errorf("the password is over %d characters", tunnel.DBProxyMaxPassword)
	case strings.ContainsAny(pw, "\x00\r\n"):
		return errors.New("the password holds a line break or a NUL, which no Postgres client can send")
	}
	return nil
}

// sameRolePassword refuses a second password for a role the proxy already
// signs in as: applications are checked against one verifier per role.
func sameRolePassword(c hubConfig, s hubSecrets, role, name, pw string) error {
	for _, o := range c.Routes {
		if o.Role != role || o.Name == name {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(s.Passwords[o.Name]), []byte(pw)) != 1 {
			return fmt.Errorf("%s already signs in as %s with another password; the proxy checks applications against one password per role, so use the same one, or change it on %s first", o.Name, role, o.Name)
		}
	}
	return nil
}

// proveUpstream signs in to every server of each route in names, as the
// proxy will, before anything is written: a route that cannot sign in would
// only fail every application that tries it.
func (h dbproxyHost) proveUpstream(ctx context.Context, c hubConfig, s hubSecrets, names []string) error {
	for _, name := range names {
		r := c.Routes[slices.IndexFunc(c.Routes, func(o hubRoute) bool { return o.Name == name })]
		ca := ""
		if r.HasCA {
			ca = h.caPath(c.Port, r.Name)
		}
		for _, server := range r.servers() {
			if err := h.Prove(ctx, r, server, s.Passwords[r.Name], ca); err != nil {
				return fmt.Errorf("%s at %s refused %s: %s", r.Database, server, r.Role, pgSignInWhy(err))
			}
		}
	}
	return nil
}

// proveThrough signs in through the proxy to each name of each route in
// names, the way an application will.
func (h dbproxyHost) proveThrough(ctx context.Context, c hubConfig, s hubSecrets, names []string) error {
	for _, name := range names {
		r := c.Routes[slices.IndexFunc(c.Routes, func(o hubRoute) bool { return o.Name == name })]
		for _, n := range r.names() {
			if err := h.SignIn(ctx, c.Port, r.Role, s.Passwords[r.Name], n, 8); err != nil {
				return fmt.Errorf("signing in through the proxy to %s failed: %s", n, pgSignInWhy(err))
			}
		}
	}
	return nil
}

// hubApply has the proxy take next: live over its control socket when it
// runs, by starting it when it does not, by stopping it when no route is
// left.
func (h dbproxyHost) hubApply(ctx context.Context, old, next hubConfig, s hubSecrets) (string, error) {
	unit := dbproxyUnitName(next.Port)
	if len(next.Routes) == 0 {
		return "stopped", h.Systemctl(ctx, "disable", "--now", unit)
	}
	if _, err := readHubStats(ctx, h.statsPath(next.Port)); err == nil {
		if err := h.Push(ctx, h.controlPath(next.Port), s); err == nil {
			return "live", nil
		} else if len(old.Routes) > 0 {
			return "", fmt.Errorf("the proxy refused the change: %w", err)
		}
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", unit}, {"restart", unit}} {
		if err := h.Systemctl(ctx, args...); err != nil {
			return "", err
		}
	}
	return "restart", h.awaitHub(ctx, next.Port)
}

// hubPutBack restores the files and has the proxy take the old routes.
func (h dbproxyHost) hubPutBack(ctx context.Context, old hubConfig, s hubSecrets, saved []savedFile) error {
	var errs []error
	if err := h.restore(saved); err != nil {
		errs = append(errs, err)
	}
	if _, err := h.hubApply(ctx, hubConfig{}, old, s); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// awaitHub waits for a started proxy to answer on its stats socket.
// When it does not, the error is what the proxy itself said, from the
// unit's journal, so nobody has to go to the server to find out.
func (h dbproxyHost) awaitHub(ctx context.Context, port int) error {
	since := time.Now().Add(-time.Minute)
	wait, cancel := context.WithTimeout(ctx, awaitTimeout)
	defer cancel()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		_, err := readHubStats(wait, h.statsPath(port))
		if err == nil {
			return nil
		}
		select {
		case <-wait.Done():
			return h.didNotStart(context.WithoutCancel(ctx), port, since, err)
		case <-tick.C:
		}
	}
}

// didNotStart is the error for a proxy that never answered: its own last
// words when the journal has them, else where to look.
func (h dbproxyHost) didNotStart(ctx context.Context, port int, since time.Time, err error) error {
	unit := dbproxyUnitName(port)
	if h.Journal != nil {
		if why := h.Journal(ctx, unit, since); why != "" {
			return fmt.Errorf("the proxy on port %d did not start: %s", port, why)
		}
	}
	return fmt.Errorf("the proxy on port %d did not start: %w; journalctl -u %s on the server says why", port, err, unit)
}

func (h dbproxyHost) controlPath(port int) string {
	return filepath.Join(h.Runtime, "argus-dbproxy-"+strconv.Itoa(port), hubControlSocket)
}

// hubUnit is a proxy's systemd unit: a pool's, with the proxy's secrets
// handed over instead of one role's.
func (h dbproxyHost) hubUnit(c hubConfig) string {
	base := "/etc/argus/dbproxy/" + strconv.Itoa(c.Port)
	lines := []string{
		"# Written by the Argus agent (Database proxy). Removing the proxy in the console removes this.",
		"[Unit]",
		fmt.Sprintf("Description=argus-dbproxy: database proxy on port %d", c.Port),
		"After=network-online.target",
		"Wants=network-online.target",
		"",
		"[Service]",
		fmt.Sprintf("ExecStart=%s dbproxy %s.json", h.Executable, base),
		"DynamicUser=yes",
		fmt.Sprintf("LoadCredential=secrets:%s.secrets", base),
	}
	if c.ClientTLS {
		lines = append(lines, fmt.Sprintf("LoadCredential=tlskey:%s.tls.key", base))
	}
	if c.Socket != "" {
		// Postgres's socket directory is the postgres group's to write;
		// the socket itself is open to every local user, as Postgres's is,
		// and pg_hba-style checks are the proxy's sign-in.
		lines = append(lines,
			"ReadWritePaths="+filepath.Dir(c.Socket),
			"SupplementaryGroups="+c.SocketGroup,
			"UMask=0000")
	}
	return strings.Join(append(lines,
		fmt.Sprintf("RuntimeDirectory=argus-dbproxy-%d", c.Port),
		"RuntimeDirectoryMode=0700",
		"Restart=on-failure",
		"RestartSec=2",
		// Routes come and go live; this bounds what they may all open.
		fmt.Sprintf("LimitNOFILE=%d", c.MaxClients+c.Replication+tunnel.DBProxyMaxRoutes*2*tunnel.PoolMaxConnsLimit+256),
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
	), "\n")
}

// pgSocketDirs are where libpq looks for a server's socket by default,
// Debian's and Red Hat's first. /tmp is left out: the service's is private.
var pgSocketDirs = []string{"/run/postgresql", "/var/run/postgresql"}

// socketDir is the directory a proxy's socket goes in, the first of dirs
// (Postgres's own unless given) that will do, and the group that may write it.
func (h dbproxyHost) socketDir(dirs ...string) (string, string, error) {
	if len(dirs) == 0 {
		dirs = pgSocketDirs
	}
	if h.SocketDir != nil {
		return h.SocketDir(dirs)
	}
	return findSocketDir(dirs)
}

// findSocketDir is the first of dirs that exists and that its group may
// write, resolved, with the group's name.
func findSocketDir(dirs []string) (string, string, error) {
	for _, d := range dirs {
		real, err := filepath.EvalSymlinks(d)
		if err != nil {
			continue
		}
		fi, err := os.Stat(real)
		if err != nil || !fi.IsDir() {
			continue
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || fi.Mode().Perm()&0o020 == 0 || st.Gid == 0 {
			return "", "", fmt.Errorf("%s is not writable by its group, so the proxy cannot put its socket beside Postgres's; leave the socket off, or make the directory group-writable", real)
		}
		g, err := user.LookupGroupId(strconv.FormatUint(uint64(st.Gid), 10))
		if err != nil {
			return "", "", fmt.Errorf("%s belongs to a group with no name", real)
		}
		return real, g.Name, nil
	}
	return "", "", errors.New("this server has no Postgres socket directory (/run/postgresql); leave the socket off")
}

// socketAnswers says something accepts connections on a unix socket.
func socketAnswers(path string) bool {
	c, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// proveLookup signs in as the lookup role and asks the lookup function for
// the role's own verifier, as the proxy will for each application.
func proveLookup(ctx context.Context, l tunnel.DBProxyLookup, pw string) error {
	cfg, err := wire.ParseConfig(fmt.Sprintf("host=127.0.0.1 port=%d dbname=%s user=%s sslmode=disable connect_timeout=5 application_name=argus-dbproxy-lookup",
		l.Port, l.Database, l.Role))
	if err != nil {
		return errors.New("the lookup's settings cannot be read")
	}
	cfg.Password = pw
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c, err := pgConnectConfig(cctx, cfg)
	if err != nil {
		return fmt.Errorf("%s on port %d refused %s: %s", l.Database, l.Port, l.Role, pgSignInWhy(err))
	}
	defer func() { _ = c.Close(context.WithoutCancel(ctx)) }()
	res := pgRead(cctx, c, tunnel.PoolerAuthQuery, [][]byte{[]byte(l.Role)})
	return lookupWhy(res.Err, l)
}

// lookupDatabases lists the databases applications can connect to on the
// Postgres at port, as the lookup role: pg_database is readable by any role.
func lookupDatabases(ctx context.Context, l tunnel.DBProxyLookup, pw string, port int) ([]string, error) {
	cfg, err := wire.ParseConfig(fmt.Sprintf("host=127.0.0.1 port=%d dbname=%s user=%s sslmode=disable connect_timeout=5 application_name=argus-dbproxy-lookup",
		port, l.Database, l.Role))
	if err != nil {
		return nil, errors.New("the lookup's settings cannot be read")
	}
	cfg.Password = pw
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c, err := pgConnectConfig(cctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("port %d refused %s: %s", port, l.Role, pgSignInWhy(err))
	}
	defer func() { _ = c.Close(context.WithoutCancel(ctx)) }()
	res := pgRead(cctx, c, "SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate ORDER BY datname", nil)
	if res.Err != nil {
		return nil, fmt.Errorf("reading pg_database: %s", pgSignInWhy(res.Err))
	}
	var out []string
	for _, row := range res.Rows {
		if len(row) > 0 && row[0] != nil {
			out = append(out, string(row[0]))
		}
	}
	return out, nil
}

// lookupWhy says what an admin does about a failed lookup, by SQLSTATE.
func lookupWhy(err error, l tunnel.DBProxyLookup) error {
	if err == nil {
		return nil
	}
	var pe *wire.Error
	if errors.As(err, &pe) {
		switch pe.Code {
		case "3F000", "42883":
			return fmt.Errorf("database %s has no argus_auth.pgbouncer_lookup; set up PgBouncer sign-in on it first (Database › Pooling), or choose the database that has it", l.Database)
		case "42501":
			return fmt.Errorf("%s may not run the lookup: GRANT %s TO %s", l.Role, tunnel.PoolerAuthRole, l.Role)
		}
	}
	return fmt.Errorf("the lookup failed: %s", pgSignInWhy(err))
}

// pushHubSecrets hands a running proxy its passwords and has it reload its
// config: one JSON line each way.
func pushHubSecrets(ctx context.Context, path string, s hubSecrets) error {
	var d net.Dialer
	dctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	c, err := d.DialContext(dctx, "unix", path)
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	if err := json.NewEncoder(c).Encode(s); err != nil {
		return err
	}
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		return errors.New("the proxy did not answer the reload")
	}
	var answer hubControlAnswer
	if err := json.Unmarshal(line, &answer); err != nil {
		return errors.New("the proxy's answer to the reload cannot be read")
	}
	if answer.Error != "" {
		return errors.New(answer.Error)
	}
	return nil
}

// proveServer signs in to one server of a route as the proxy will: same
// database, role, TLS mode and CA.
func proveServer(ctx context.Context, r hubRoute, server, pw, ca string) error {
	host, port, err := tunnel.SplitDBProxyAddress(server)
	if err != nil {
		return err
	}
	conn := fmt.Sprintf("host=%s port=%d dbname=%s user=%s sslmode=%s connect_timeout=5 application_name=argus-dbproxy",
		host, port, r.Database, r.Role, r.SSLMode)
	if ca != "" {
		conn += " sslrootcert=" + ca
	}
	cfg, err := wire.ParseConfig(conn)
	if err != nil {
		return errors.New("the route's settings cannot be read")
	}
	cfg.Password = pw
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c, err := pgConnectConfig(cctx, cfg)
	if err != nil {
		return err
	}
	return c.Close(context.WithoutCancel(ctx))
}

// selfSignedPEM is a certificate and key for the proxy's own TLS. Clients
// with sslmode=require encrypt with it; nothing on the wire trusts it more.
func selfSignedPEM() (string, string, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	host, _ := os.Hostname()
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return "", "", err
	}
	tpl := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: host},
		DNSNames: []string{host}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return "", "", err
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return "", "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})), nil
}
