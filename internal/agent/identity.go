package agent

import (
	"os"
	"sync/atomic"
)

/*
The name this agent goes by, which is not always the machine's hostname.

An enrolled agent's credential may speak only for the name it was issued
to: the control plane refuses a report about any other host
(mayReportFor), signs every grant for that name, and keeps the agent's
tunnel under it. Reading os.Hostname() on every report meant that the
moment anyone renamed the machine, from the console or at its shell, every
heartbeat, login and recording was refused and the server dropped out of
Argus until its agent was enrolled again. An enrolled agent therefore goes
by its enrollment; Argus keeps the server's new name beside it as the
inventory hostname (assets.agent_hostname holds the agent's).
*/

var identity atomic.Pointer[string]

// SetIdentity fixes the name this agent reports under, normally the name
// it was enrolled as. Empty goes back to the machine's hostname.
func SetIdentity(name string) {
	if name == "" {
		identity.Store(nil)
		return
	}
	identity.Store(&name)
}

// Identity is the name set by SetIdentity, or "" when none is.
func Identity() string {
	if p := identity.Load(); p != nil {
		return *p
	}
	return ""
}

// Hostname is the name this agent reports under: its enrolled name when it
// has one, the machine's hostname otherwise.
func Hostname() string {
	if id := Identity(); id != "" {
		return id
	}
	h, _ := os.Hostname()
	return h
}
