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
	"strings"
	"syscall"
	"time"

	"github.com/gsoultan/nextar/pkg/pgproxy"
	"github.com/gsoultan/nextar/pkg/pooling"
)

/*
argus-dbproxy at run time: `argus-agent dbproxy <config>`, started by the
systemd unit pooling.setup writes (dbproxy_host_linux.go). It runs one
pgproxy.Proxy and, beside it, a unix socket in its runtime directory that
answers each connection with one JSON line of live counts, which is how
pooling.list reads it. Nothing else listens, and nothing on that socket
changes anything.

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
	proxy, err := pgproxy.New(pgproxy.Config{
		Listen:     cfg.Listen,
		Upstream:   strings.TrimSpace(string(upstream)),
		Userlist:   filepath.Join(creds, "userlist"),
		MaxClients: cfg.MaxClients,
		Pool: pooling.Config{
			MaxConns: int32(cfg.MaxConns),
			// Recovers the pool after a failover or a DNS change.
			MaxConnLifetime: time.Hour,
			MaxConnIdleTime: 10 * time.Minute,
		},
	})
	if err != nil {
		return err
	}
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
		go serveStats(ln, proxy, started)
	}
	go func() {
		<-ctx.Done()
		proxy.Close()
	}()
	return proxy.Serve()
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
}

func listenStats(path string) (net.Listener, error) {
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("the stats socket: %w", err)
	}
	// The service's own account and root (the agent) only.
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

func serveStats(ln net.Listener, p *pgproxy.Proxy, started time.Time) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		st := p.Stat()
		_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_ = json.NewEncoder(c).Encode(dbproxyStats{
			Clients: p.Clients(), Waiting: p.Waiting(),
			Total: int(st.TotalConnections()), Idle: int(st.IdleConnections()), InUse: int(st.ActiveConnections()),
			Max: int(st.MaxConnections()), Acquires: st.AcquireCount(), WaitedMS: st.AcquireDuration().Milliseconds(),
			Timeouts: st.CanceledAcquireCount(), StartedAt: started.Format(time.RFC3339),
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
	err = json.NewDecoder(io.LimitReader(c, 1<<16)).Decode(&st)
	return st, err
}
