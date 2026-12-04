//go:build !linux

package agent

import (
	"context"

	"github.com/gsoultan/argus/internal/tunnel"
)

func dbproxyDo(_ context.Context, _ DBProxyConfig, op tunnel.DBProxyOp, _, _ string) tunnel.DBProxyResult {
	res := tunnel.DBProxyResult{Why: poolingNotHere, Reason: tunnel.PoolingNotLinux, Proxies: []tunnel.DBProxy{}}
	if op.Op != tunnel.DBProxyList {
		res.Error = poolingNotHere
	}
	return res
}
