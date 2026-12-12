//go:build linux

package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/nextar/pkg/pgproxy"
	"github.com/gsoultan/nextar/pkg/pooling"
)

/*
A database proxy at run time: `argus-agent dbproxy <port>.json` on a config
of kind "hub" (dbproxy_hub_linux.go). One pgproxy.Proxy with two routes per
database when it has replicas: its name to whichever server is the primary
(pgproxy.TargetPrimary), its read name over the replicas
(pgproxy.TargetStandby); one route otherwise, still to the primary, so a
server that has become a standby is never pooled for writes.

The passwords arrive as the systemd credential "secrets" at start, and with
every later change over control.sock, from root alone: the runtime directory
is the service account's, mode 0700. The userlist pgproxy reads is written
from them into that directory, 0600, and never reaches a disk.
*/

// hubControlAnswer is the one line control.sock answers a reload with.
type hubControlAnswer struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// hubStats is the line a proxy's stats socket answers.
type hubStats struct {
	Clients   int           `json:"clients"`
	StartedAt string        `json:"startedAt"`
	Routes    []hubPoolStat `json:"routes"`
	// Transactions and Queries are every route's since the proxy started,
	// and Process what the proxy uses; absent from an older agent's.
	Transactions int64        `json:"transactions"`
	Queries      int64        `json:"queries"`
	Process      *dbproxySelf `json:"process,omitempty"`
}

// hubPoolStat is one pgproxy route: a database's name or its read name.
type hubPoolStat struct {
	// User is the role an any-user route's pool signs in as.
	User     string `json:"user,omitempty"`
	Database string `json:"database"`
	tunnel.DBProxyPoolStat
	Hosts []tunnel.DBProxyServerAt `json:"hosts,omitempty"`
}

// hubControlMax bounds a reload request: 64 routes of passwords.
const hubControlMax = 1 << 20

// runHub serves a database proxy until ctx ends.
func runHub(ctx context.Context, configPath, creds, runtime string) error {
	if creds == "" || runtime == "" {
		return errors.New("no CREDENTIALS_DIRECTORY or RUNTIME_DIRECTORY: run through the argus-dbproxy systemd unit")
	}
	cfg, err := readHubConfig(configPath)
	if err != nil {
		return err
	}
	secrets, err := readHubSecrets(filepath.Join(creds, "secrets"))
	if err != nil {
		return fmt.Errorf("the secrets credential: %w", err)
	}
	userlist := filepath.Join(runtime, "userlist")
	pc, err := hubProxyConfig(cfg, secrets, configPath, creds, userlist)
	if err != nil {
		return err
	}
	proxy, err := pgproxy.New(pc)
	if err != nil {
		return err
	}
	if err := proxy.Listen(); err != nil {
		return err
	}
	started := time.Now().UTC()
	stats, err := listenStats(filepath.Join(runtime, dbproxyStatsSocket))
	if err != nil {
		proxy.Close()
		return err
	}
	defer stats.Close()
	control, err := listenStats(filepath.Join(runtime, hubControlSocket))
	if err != nil {
		proxy.Close()
		return err
	}
	defer control.Close()

	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() { serveHubStats(stats, proxy, started) })
	wg.Go(func() { serveHubControl(control, proxy, configPath, creds, userlist) })
	stop := context.AfterFunc(ctx, func() {
		proxy.Close()
		_ = stats.Close()
		_ = control.Close()
	})
	defer stop()
	err = proxy.Serve()
	_ = stats.Close()
	_ = control.Close()
	return err
}

// hubProxyConfig is the proxy cfg describes with secrets, and writes the
// userlist it checks applications against.
func hubProxyConfig(cfg hubConfig, s hubSecrets, configPath, creds, userlist string) (pgproxy.Config, error) {
	dir := filepath.Dir(configPath)
	pc := pgproxy.Config{
		Listen:                cfg.Listen,
		ListenUnix:            cfg.Socket,
		Userlist:              userlist,
		MaxClients:            cfg.MaxClients,
		MaxReplicationClients: cfg.Replication,
	}
	if cfg.ClientTLS {
		pc.TLSCert = filepath.Join(dir, strconv.Itoa(cfg.Port)+".tls.crt")
		pc.TLSKey = filepath.Join(creds, "tlskey")
	}
	verifiers := map[string]string{}
	var lines strings.Builder
	if cfg.anyUser() {
		if cfg.Lookup == nil || s.Lookup == "" {
			return pc, errors.New("an any-user database needs the proxy's lookup, which is not set")
		}
		pc.AuthLookup, pc.AuthQuery = hubLookupURL(*cfg.Lookup, s.Lookup), tunnel.PoolerAuthQuery
	}
	for _, r := range cfg.Routes {
		if r.AnyUser {
			pc.Routes = append(pc.Routes, hubRoutes(r, hubUpstream(r, "", ""))...)
			continue
		}
		pw, ok := s.Passwords[r.Name]
		if !ok {
			return pc, fmt.Errorf("no password for %s", r.Name)
		}
		if _, done := verifiers[r.Role]; !done {
			v, err := pgproxy.HashPassword(pw)
			if err != nil {
				return pc, err
			}
			verifiers[r.Role] = v
			lines.WriteString(r.Role + ":" + v + "\n")
		}
		ca := ""
		if r.HasCA {
			ca = filepath.Join(dir, hubCAName(cfg.Port, r.Name))
		}
		pc.Routes = append(pc.Routes, hubRoutes(r, hubUpstream(r, pw, ca))...)
	}
	if err := writeExact(userlist, []byte(lines.String()), 0o600); err != nil {
		return pc, fmt.Errorf("the userlist: %w", err)
	}
	if lines.Len() == 0 && pc.AuthLookup != "" {
		// Every route takes any user: the lookup is the only check, and
		// pgproxy refuses a userlist that names nobody.
		pc.Userlist = ""
	}
	return pc, nil
}

// hubRoutes is a database's pgproxy routes: its name to the primary, and
// with replicas its read name over them.
func hubRoutes(r hubRoute, upstream string) []pgproxy.Route {
	pool := func(n int) pooling.Config {
		return pooling.Config{MaxConns: int32(n), MaxConnsLimit: tunnel.PoolMaxConnsLimit,
			// Recovers after a failover or a DNS change, and moves
			// connections back onto a replica that has returned.
			MaxConnLifetime: 30 * time.Minute, MaxConnIdleTime: 10 * time.Minute}
	}
	pin := dbproxyPinning(r.pinning())
	// An any-user route matches every user, signing in upstream as each.
	out := []pgproxy.Route{{Database: r.Name, User: r.Role, ClientLogin: r.AnyUser, Upstream: upstream, Hosts: r.Replicas,
		Target: pgproxy.TargetPrimary, Pool: pool(r.MaxConns), Pinning: &pin}}
	if r.ReadName != "" && len(r.Replicas) > 0 {
		out = append(out, pgproxy.Route{Database: r.ReadName, User: r.Role, ClientLogin: r.AnyUser, Upstream: upstream, Hosts: r.Replicas,
			Target: pgproxy.TargetStandby, Pool: pool(r.ReadMaxConns), Pinning: &pin})
	}
	return out
}

// hubLookupURL is how the proxy signs in to check applications: over
// loopback, as the lookup role.
func hubLookupURL(l tunnel.DBProxyLookup, pw string) string {
	q := url.Values{}
	q.Set("sslmode", "disable")
	q.Set("application_name", "argus-dbproxy-lookup")
	q.Set("connect_timeout", "5")
	u := url.URL{Scheme: "postgres", User: url.UserPassword(l.Role, pw),
		Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(l.Port)), Path: "/" + l.Database, RawQuery: q.Encode()}
	return u.String()
}

// hubUpstream is a route's connection string: the role's password, the
// first server, TLS as chosen. An any-user route's has no user: each
// connection signs in as the application's own role.
func hubUpstream(r hubRoute, pw, ca string) string {
	q := url.Values{}
	q.Set("sslmode", r.SSLMode)
	if ca != "" {
		q.Set("sslrootcert", ca)
	}
	q.Set("application_name", "argus-dbproxy")
	q.Set("connect_timeout", "5")
	u := url.URL{Scheme: "postgres", Host: net.JoinHostPort(r.Host, strconv.Itoa(r.Port)), Path: "/" + r.Database, RawQuery: q.Encode()}
	if !r.AnyUser {
		u.User = url.UserPassword(r.Role, pw)
	}
	return u.String()
}

// serveHubControl applies one reload per connection, one at a time: the
// config file read again, with the passwords the agent sent.
func serveHubControl(ln net.Listener, proxy *pgproxy.Proxy, configPath, creds, userlist string) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		answer := hubControlAnswer{OK: true}
		if err := reloadHub(c, proxy, configPath, creds, userlist); err != nil {
			answer = hubControlAnswer{Error: err.Error()}
		}
		_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_ = json.NewEncoder(c).Encode(answer)
		_ = c.Close()
	}
}

func reloadHub(c net.Conn, proxy *pgproxy.Proxy, configPath, creds, userlist string) error {
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := bufio.NewReader(io.LimitReader(c, hubControlMax)).ReadBytes('\n')
	if err != nil {
		return errors.New("the reload request did not arrive whole")
	}
	var s hubSecrets
	if err := json.Unmarshal(line, &s); err != nil {
		return errors.New("the reload request cannot be read")
	}
	cfg, err := readHubConfig(configPath)
	if err != nil {
		return err
	}
	pc, err := hubProxyConfig(cfg, s, configPath, creds, userlist)
	if err != nil {
		return err
	}
	return proxy.Reload(pc)
}

func serveHubStats(ln net.Listener, p *pgproxy.Proxy, started time.Time) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		traffic, self := p.Traffic(), readDBProxySelf("/proc")
		st := hubStats{Clients: p.Clients(), StartedAt: started.Format(time.RFC3339),
			Transactions: traffic.Transactions, Queries: traffic.Queries, Process: &self}
		for _, r := range p.RouteStats() {
			s := r.Stat
			ps := hubPoolStat{Database: r.Database, User: r.User, DBProxyPoolStat: tunnel.DBProxyPoolStat{
				Total: int(s.TotalConnections()), Idle: int(s.IdleConnections()), InUse: int(s.ActiveConnections()),
				Waiting: r.Waiting, Acquires: s.AcquireCount(), WaitedMS: s.AcquireDuration().Milliseconds(),
				Timeouts: s.CanceledAcquireCount(), Pinned: r.Pinned, MaxPinned: r.MaxPinned, PinsRefused: r.PinsRefused,
				Transactions: r.Traffic.Transactions, Queries: r.Traffic.Queries}}
			for _, h := range r.Hosts {
				ps.Hosts = append(ps.Hosts, tunnel.DBProxyServerAt{Address: h.Address, Role: h.Role, Down: h.Down})
			}
			st.Routes = append(st.Routes, ps)
		}
		_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_ = json.NewEncoder(c).Encode(st)
		_ = c.Close()
	}
}

// readHubStats asks a running proxy for its counts.
func readHubStats(ctx context.Context, path string) (hubStats, error) {
	var d net.Dialer
	dctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	c, err := d.DialContext(dctx, "unix", path)
	if err != nil {
		return hubStats{}, err
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	var st hubStats
	err = json.NewDecoder(io.LimitReader(c, 1<<20)).Decode(&st)
	return st, err
}
