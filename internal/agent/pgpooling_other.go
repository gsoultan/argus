//go:build !linux

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/gsoultan/argus/internal/tunnel"
)

// argus-dbproxy runs under systemd on Linux. Elsewhere the list says so,
// and a change is refused before anything is recorded.

const poolingNotHere = "argus-dbproxy runs on Linux servers with systemd"

func (s *pgSession) pooling(_ context.Context, req tunnel.PGRequest) error {
	if req.Admin.Kind == tunnel.AdminPoolingList {
		b, _ := json.Marshal(tunnel.PGPooling{Why: poolingNotHere, Reason: tunnel.PoolingNotLinux, Pools: []tunnel.PGPool{}})
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b})
	}
	return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: poolingNotHere})
}

func (s *pgSession) pitr(_ context.Context, req tunnel.PGRequest) error {
	const why = "point-in-time recovery runs on Linux servers"
	if req.Admin.Kind == tunnel.AdminPITRStatus {
		b, _ := json.Marshal(tunnel.PGPITR{Why: why, Bases: []tunnel.PITRBase{}, Copies: []tunnel.PITRCopy{}})
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b})
	}
	return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: why})
}

// PGPITRMain is `argus-agent pg-pitr`, which is Linux only.
func PGPITRMain(_ context.Context, _ io.Reader, stdout io.Writer) int {
	fmt.Fprintln(stdout, `{"error":"point-in-time recovery runs on Linux servers"}`)
	return 1
}

// RunDBProxy is `argus-agent dbproxy`, which is Linux only.
func RunDBProxy(_ []string, stderr io.Writer) int {
	fmt.Fprintln(stderr, "argus-dbproxy:", poolingNotHere)
	return 1
}

// RunDBProxyFile is `argus-agent dbproxy-file`, which is Linux only.
func RunDBProxyFile(_ io.Reader, stderr io.Writer) int {
	fmt.Fprintln(stderr, "argus-dbproxy:", poolingNotHere)
	return 1
}
