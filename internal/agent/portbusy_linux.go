//go:build linux

package agent

import (
	"fmt"
	"strings"

	"github.com/gsoultan/argus/internal/tunnel"
)

// portBusyError is a port a pool cannot listen on, and what holds it when
// the agent could tell.
type portBusyError struct {
	holder tunnel.PortHolder
}

func (e *portBusyError) Error() string {
	h := e.holder
	if h.Process == "" {
		return fmt.Sprintf("port %d is in use on this server", h.Port)
	}
	var about []string
	if h.Unit != "" {
		about = append(about, h.Unit)
	}
	if h.Pid > 0 {
		about = append(about, fmt.Sprintf("pid %d", h.Pid))
	}
	who := h.Process
	if len(about) > 0 {
		who += " (" + strings.Join(about, ", ") + ")"
	}
	return fmt.Sprintf("port %d is in use on this server: %s listens on it", h.Port, who)
}

// portBusy says port is taken, naming its holder.
func (h dbproxyHost) portBusy(port int) error {
	e := &portBusyError{holder: tunnel.PortHolder{Port: port}}
	if h.Holder != nil {
		if got, ok := h.Holder(port); ok {
			e.holder = got
		}
	}
	return e
}
