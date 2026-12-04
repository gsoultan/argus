package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The dbproxy service: a database proxy of its own on this server, in front
of Postgres databases on other servers (tunnel/dbproxy.go). The grant says
which operation, without any secret; a role's password follows in a frame of
its own and is never logged. Linux with systemd and the agent as root only
(dbproxy_hub_linux.go); elsewhere the answer says why.
*/

// DBProxyService is the tunnel service name.
const DBProxyService = tunnel.DBProxyService

// DBProxyConfig is the dbproxy service.
type DBProxyConfig struct {
	Verifier   *tunnel.GrantVerifier
	Log        *slog.Logger
	Executable string
	// Do runs one verified operation; nil is this server's own proxies.
	// Tests of the control plane stand in for the server with it.
	Do func(ctx context.Context, op tunnel.DBProxyOp, by, pw string) tunnel.DBProxyResult
}

// dbproxyOpTimeout bounds one operation: proving a route on each of its
// servers, writing, reloading or starting the proxy, and proving it again.
const dbproxyOpTimeout = 2 * time.Minute

// DBProxy is the service that manages database proxies on this server.
func DBProxy(cfg DBProxyConfig) TunnelService {
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	return func(ctx context.Context, call *Call) {
		if call.GrantKeyErr != nil {
			call.Refuse(call.GrantKeyErr.Error())
			return
		}
		g, err := cfg.Verifier.Verify(call.GrantKey, call.Header.Grant)
		if err != nil {
			log.Warn("tunnel: refused a database proxy request", "error", err)
			call.Refuse(err.Error())
			return
		}
		if !g.ForService(DBProxyService) || g.DBProxy == nil {
			log.Warn("tunnel: refused a database proxy request on a grant for another service", "service", g.Service, "for", g.Email)
			call.Refuse(tunnel.ErrGrant{Reason: "it is not for the database proxy"}.Error())
			return
		}
		op := *g.DBProxy
		if op.Route != nil {
			r := *op.Route
			op.Route = &r
		}
		if err := op.Validate(); err != nil {
			call.Refuse(err.Error())
			return
		}
		if err := call.Accept(""); err != nil {
			return
		}
		octx, cancel := context.WithTimeout(ctx, dbproxyOpTimeout)
		defer cancel()
		var res tunnel.DBProxyResult
		pw := ""
		if op.NeedsPassword() {
			p, err := readCreatePassword(octx, call.Stream)
			if err != nil {
				res.Error = err.Error()
			}
			pw = p
		}
		if res.Error == "" {
			do := cfg.Do
			if do == nil {
				do = func(ctx context.Context, op tunnel.DBProxyOp, by, pw string) tunnel.DBProxyResult {
					return dbproxyDo(ctx, cfg, op, by, pw)
				}
			}
			res = do(octx, op, g.Email, pw)
		}
		pw = ""
		log.Info("tunnel: database proxy", "op", op.Op, "port", op.Port, "ok", res.OK, "applied", res.Applied,
			"error", res.Error, "for", g.Email)
		b, _ := json.Marshal(res)
		_ = tunnel.WriteFrame(call.Stream, tunnel.FrameDBProxyResult, b)
		_ = call.Stream.Close()
	}
}
