package tunnel

import (
	"regexp"
	"time"
)

/*
Server clocks: what an agent says about its server's clock, and the console
asking it to put the clock right.

Every heartbeat carries a ClockBeat: the server's own time as the beat left
it, and what the operating system says about keeping it (is network time
on, is the clock synchronised, by which service). The control plane sets
that time against its own, and its own against a reference on the internet,
so a server whose clock is off is found whichever of the two clocks is
wrong (control/clocks.go).

Putting a clock right never sets it to the control plane's time: a control
plane whose own clock ran fast is how this was found to matter. The agent
turns on the operating system's network time service and has it step the
clock from the time servers it is configured with (agent/clock.go), so a
sync asked for by mistake leaves a correct clock as it was.

	control plane ──heartbeat reply {"clock": {"sync": id}}──▶ agent
	agent ──next heartbeats {"clock": {..., "run": {id, state, ...}}}──▶ control plane

The reply names the sync until a beat says it finished; the agent runs each
id once.
*/

// AgentTimeHeader carries the agent's clock, RFC 3339, on a heartbeat sent
// live. The control plane sets it against its own clock on arrival; a
// heartbeat replayed from the agent's spool has none.
const AgentTimeHeader = "X-Argus-Agent-Time"

// ClockBeat is what the agent says about its server's clock on a heartbeat.
type ClockBeat struct {
	// Now is the server's clock when the beat was built. The offset is
	// measured from AgentTimeHeader, which a beat replayed from the spool
	// does not carry; Now is for reading the beat on its own.
	Now time.Time `json:"now"`
	// NTP is whether network time is turned on; nil when it could not be
	// read.
	NTP *bool `json:"ntp,omitempty"`
	// Synced is whether the operating system says the clock is
	// synchronised now; nil when it could not be read.
	Synced *bool `json:"synced,omitempty"`
	// Service keeps the time: chronyd, systemd-timesyncd, ntpd, w32time,
	// timed. Empty when none was found.
	Service string `json:"service,omitempty"`
	// Source is the time server it last synchronised from, when it says.
	Source string `json:"source,omitempty"`
	// Reason is why the state could not be read, or why the clock cannot
	// be put right from the console here.
	Reason string `json:"reason,omitempty"`
	// CanSync is whether the agent can turn network time on and step the
	// clock here.
	CanSync bool `json:"canSync"`
	// Run is the last sync the console asked for, until a beat carrying
	// its end got through.
	Run *ClockRun `json:"run,omitempty"`
}

// ClockRun is how one sync went.
type ClockRun struct {
	ID string `json:"id"`
	// State is running, done or failed.
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
	// Commands are what was run, in order, for the audit entry.
	Commands []string  `json:"commands,omitempty"`
	At       time.Time `json:"at"`
}

// Clock run states.
const (
	ClockRunRunning = "running"
	ClockRunDone    = "done"
	ClockRunFailed  = "failed"
)

// Finished is whether the run has ended, one way or the other.
func (r ClockRun) Finished() bool { return r.State == ClockRunDone || r.State == ClockRunFailed }

// ClockOrders is what the console wants done about the clock.
type ClockOrders struct {
	// Sync names a sync to run: turn network time on and step the clock.
	Sync string `json:"sync,omitempty"`
}

var reClockRunID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ValidClockRunID is whether id can name a sync: a UUID, as the control
// plane makes them, and nothing else that could reach a file name or a log.
func ValidClockRunID(id string) bool { return reClockRunID.MatchString(id) }
