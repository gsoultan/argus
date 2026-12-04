//go:build linux

package agent

import (
	"context"

	"github.com/gsoultan/argus/internal/tunnel"
)

// testHubHost stands in for the server in tests.
var testHubHost *dbproxyHost

func dbproxyDo(ctx context.Context, cfg DBProxyConfig, op tunnel.DBProxyOp, by, pw string) tunnel.DBProxyResult {
	h, refused := dbproxyHost{}, poolingRefusal{}
	if testHubHost != nil {
		h = *testHubHost
	} else {
		h, refused = defaultDBProxyHost(cfg.Executable)
	}
	if refused.why != "" {
		res := tunnel.DBProxyResult{Why: refused.why, Reason: refused.reason, Proxies: []tunnel.DBProxy{}}
		if op.Op != tunnel.DBProxyList {
			res.Error = refused.why
		}
		return res
	}
	return h.hubDo(ctx, op, by, pw)
}
