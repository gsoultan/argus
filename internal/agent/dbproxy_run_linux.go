//go:build linux

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/nextar/pkg/pgproxy"
	"github.com/gsoultan/nextar/pkg/pooling"
)

/*
argus-dbproxy at run time: `argus-agent dbproxy <config>`, started by the
systemd unit pooling.setup writes (dbproxy_host_linux.go). It runs one
pgproxy.Proxy and, beside it, a unix socket in its runtime directory that
answers each connection with one JSON line of live counts, which is how
pooling.list reads it. Nothing else listens, and nothing on that socket
changes anything. SIGHUP (`systemctl reload`) reads the config file again
and applies a new server connection count without dropping a client.

The two secrets come from systemd credentials, never from the config file
or the command line: $CREDENTIALS_DIRECTORY/upstream (the URL with the
role's password) and $CREDENTIALS_DIRECTORY/userlist (the role's verifier).
systemd copies them, readable by the service's dynamic user alone, from
root-only files.
*/

// dbproxyStatsSocket is the socket's name in the runtime directory.
const dbproxyStatsSocket = "stats.sock"

// RunDBProxy is `argus-agent dbproxy <config>`.
func RunDBProxy(args []string, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: argus-agent dbproxy <config.json>")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runDBProxy(ctx, args[0], os.Getenv("CREDENTIALS_DIRECTORY"), os.Getenv("RUNTIME_DIRECTORY")); err != nil {
		fmt.Fprintln(stderr, "argus-dbproxy:", err)
		return 1
	}
	return 0
}

func runDBProxy(ctx context.Context, configPath, creds, runtime string) error {
	if _, err := readHubConfig(configPath); err == nil {
		return runHub(ctx, configPath, creds, runtime)
	}
	cfg, err := readDBProxyConfig(configPath)
	if err != nil {
		return err
	}
	if creds == "" {
		return errors.New("no CREDENTIALS_DIRECTORY: run through the argus-dbproxy systemd unit")
	}
	upstream, err := os.ReadFile(filepath.Join(creds, "upstream"))
	if err != nil {
		return fmt.Errorf("the upstream credential: %w", err)
	}
	up := strings.TrimSpace(string(upstream))
	proxy, err := pgproxy.New(dbproxyProxyConfig(cfg, up, creds))
	if err != nil {
		return err
	}
	state := &dbproxyState{}
	state.maxConns.Store(int32(cfg.MaxConns))
	if err := proxy.Listen(); err != nil {
		return err
	}
	started := time.Now().UTC()
	if runtime != "" {
		ln, err := listenStats(filepath.Join(runtime, dbproxyStatsSocket))
		if err != nil {
			proxy.Close()
			return err
		}
		defer ln.Close()
		go serveStats(ln, proxy, state, started)
	}
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	go reloadOnHUP(ctx, hup, proxy, state, configPath, up, creds)
	go func() {
		<-ctx.Done()
		proxy.Close()
	}()
	return proxy.Serve()
}

// dbproxyProxyConfig is the proxy a pool's config file describes. The pool
// may grow to PoolMaxConnsLimit on a reload, so that an edit of its server
// connections resizes it in place rather than starting another.
func dbproxyProxyConfig(cfg dbproxyConfig, upstream, creds string) pgproxy.Config {
	pin := dbproxyPinning(cfg.pinning())
	return pgproxy.Config{
		Listen: cfg.Listen,
		// One route, by the pool's database name: a client that asks for
		// another database is told it does not exist, rather than being
		// handed this one under the other's name.
		Routes: []pgproxy.Route{{Database: cfg.Database, Upstream: upstream, Pinning: &pin,
			Pool: pooling.Config{
				MaxConns:      int32(cfg.MaxConns),
				MaxConnsLimit: tunnel.PoolMaxConnsLimit,
				// Recovers the pool after a failover or a DNS change.
				MaxConnLifetime: time.Hour,
				MaxConnIdleTime: 10 * time.Minute,
			}}},
		Userlist:   filepath.Join(creds, "userlist"),
		MaxClients: cfg.MaxClients,
		// Each replication client gets a Postgres connection of its own,
		// outside Pool, for as long as it streams. Zero refuses them.
		MaxReplicationClients: cfg.Replication,
		Pinning:               pin,
	}
}

func dbproxyPinning(p tunnel.PGPinning) pgproxy.Pinning {
	out := pgproxy.Pinning{Off: p.Off, MaxPinned: p.MaxPinned}
	for _, r := range p.Always {
		out.Always = append(out.Always, pgproxy.SessionRule{User: r.User, ApplicationName: r.ApplicationName})
	}
	return out
}

// dbproxyPinnedShown bounds the pinned clients the stats line lists, which
// MaxPinned already bounds in all but the over-cap case.
const dbproxyPinnedShown = 100

func dbproxyPinnedClients(p *pgproxy.Proxy) []tunnel.PGPinnedClient {
	pinned := p.Pinned()
	slices.SortFunc(pinned, func(a, b pgproxy.PinnedClient) int { return a.Since.Compare(b.Since) })
	out := make([]tunnel.PGPinnedClient, 0, min(len(pinned), dbproxyPinnedShown))
	for _, c := range pinned[:min(len(pinned), dbproxyPinnedShown)] {
		out = append(out, tunnel.PGPinnedClient{User: c.User, ApplicationName: c.ApplicationName, Address: c.Address,
			Since: c.Since.UTC().Format(time.RFC3339), Reasons: c.Reasons, BackendPID: c.BackendPID, OverCap: c.OverCap})
	}
	return out
}

// dbproxyState is what the stats socket says about reloads: the server
// connection count in force, why the last reload failed, and how many there
// have been, so that whoever sent one can tell its answer from an older one.
type dbproxyState struct {
	maxConns  atomic.Int32
	reloadErr atomic.Pointer[string]
	reloads   atomic.Int64
}

// reloaded records one reload's outcome. The count moves last, so a reader
// that sees it move sees the outcome with it.
func (s *dbproxyState) reloaded(cfg dbproxyConfig, err error) {
	if err != nil {
		msg := err.Error()
		s.reloadErr.Store(&msg)
	} else {
		s.reloadErr.Store(nil)
		s.maxConns.Store(int32(cfg.MaxConns))
	}
	s.reloads.Add(1)
}

// reloadOnHUP applies the config file again on each SIGHUP, which is what
// `systemctl reload` sends. Only what pgproxy can change without a restart
// is applied: the server connection count. The upstream is the one read at
// start, since systemd hands credentials over only then; a new password or
// application connection count is a restart, and pooling.edit does that.
func reloadOnHUP(ctx context.Context, hup <-chan os.Signal, proxy *pgproxy.Proxy, state *dbproxyState, configPath, upstream, creds string) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
			state.reloaded(reloadDBProxy(proxy, configPath, upstream, creds))
		}
	}
}

func reloadDBProxy(proxy *pgproxy.Proxy, configPath, upstream, creds string) (dbproxyConfig, error) {
	cfg, err := readDBProxyConfig(configPath)
	if err != nil {
		return cfg, err
	}
	return cfg, proxy.Reload(dbproxyProxyConfig(cfg, upstream, creds))
}

// dbproxyStats is the line the stats socket answers.
type dbproxyStats struct {
	Clients   int    `json:"clients"`
	Waiting   int    `json:"waiting"`
	Total     int    `json:"total"`
	Idle      int    `json:"idle"`
	InUse     int    `json:"inUse"`
	Max       int    `json:"max"`
	Acquires  int64  `json:"acquires"`
	WaitedMS  int64  `json:"waitedMs"`
	Timeouts  int64  `json:"timeouts"`
	StartedAt string `json:"startedAt"`
	// Reloadable says this pool applies a SIGHUP; one from an older agent
	// leaves it out, and dies of the signal. MaxConns is the server
	// connection count in force, and ReloadError why the last reload failed.
	Reloadable  bool   `json:"reloadable"`
	MaxConns    int    `json:"maxConns"`
	Reloads     int64  `json:"reloads"`
	ReloadError string `json:"reloadError,omitempty"`
	// PinningKnown says this pool reports session pinning; the rest is it.
	PinningKnown  bool                    `json:"pinningKnown"`
	Pinned        int                     `json:"pinned"`
	MaxPinned     int                     `json:"maxPinned"`
	PinsRefused   int64                   `json:"pinsRefused"`
	PinnedClients []tunnel.PGPinnedClient `json:"pinnedClients,omitempty"`
	// Transactions and Queries are what the pool has relayed since it
	// started, and Process what it uses doing so (dbproxy_self_linux.go).
	// A pool from an older agent leaves all three out.
	Transactions int64        `json:"transactions"`
	Queries      int64        `json:"queries"`
	Process      *dbproxySelf `json:"process,omitempty"`
}

func (s *dbproxyState) reloadError() string {
	if e := s.reloadErr.Load(); e != nil {
		return *e
	}
	return ""
}

func listenStats(path string) (net.Listener, error) {
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("the stats socket: %w", err)
	}
	// The service's runtime directory is 0700, its own account's: that is
	// what keeps others out. The socket itself is open, because the agent
	// is root without CAP_DAC_OVERRIDE (packaging/systemd/argus-agent.service):
	// it may pass through the directory but would be refused a 0600 socket
	// it does not own.
	if err := os.Chmod(path, 0o666); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

func serveStats(ln net.Listener, p *pgproxy.Proxy, state *dbproxyState, started time.Time) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		// The reload count is read first: a reload it counts has its outcome
		// in maxConns and reloadErr already.
		reloads := state.reloads.Load()
		st := p.Stat()
		var pinned, maxPinned int
		var refused int64
		for _, r := range p.RouteStats() {
			pinned, maxPinned, refused = pinned+r.Pinned, maxPinned+r.MaxPinned, refused+r.PinsRefused
		}
		traffic, self := p.Traffic(), readDBProxySelf("/proc")
		_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_ = json.NewEncoder(c).Encode(dbproxyStats{
			Clients: p.Clients(), Waiting: p.Waiting(),
			Total: int(st.TotalConnections()), Idle: int(st.IdleConnections()), InUse: int(st.ActiveConnections()),
			Max: int(st.MaxConnections()), Acquires: st.AcquireCount(), WaitedMS: st.AcquireDuration().Milliseconds(),
			Timeouts: st.CanceledAcquireCount(), StartedAt: started.Format(time.RFC3339),
			Reloadable: true, MaxConns: int(state.maxConns.Load()), Reloads: reloads, ReloadError: state.reloadError(),
			PinningKnown: true, Pinned: pinned, MaxPinned: maxPinned, PinsRefused: refused, PinnedClients: dbproxyPinnedClients(p),
			Transactions: traffic.Transactions, Queries: traffic.Queries, Process: &self,
		})
		c.Close()
	}
}

// readDBProxyStats asks a running pool for its counts.
func readDBProxyStats(ctx context.Context, path string) (dbproxyStats, error) {
	var d net.Dialer
	dctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	c, err := d.DialContext(dctx, "unix", path)
	if err != nil {
		return dbproxyStats{}, err
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	var st dbproxyStats
	err = json.NewDecoder(io.LimitReader(c, 1<<18)).Decode(&st)
	return st, err
}
