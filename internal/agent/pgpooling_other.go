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
		b, _ := json.Marshal(tunnel.PGPooling{Why: poolingNotHere, Pools: []tunnel.PGPool{}})
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b})
	}
	return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: poolingNotHere})
}

// RunDBProxy is `argus-agent dbproxy`, which is Linux only.
func RunDBProxy(_ []string, stderr io.Writer) int {
	fmt.Fprintln(stderr, "argus-dbproxy:", poolingNotHere)
	return 1
}
