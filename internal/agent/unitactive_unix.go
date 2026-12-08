//go:build !windows

package agent

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"time"
)

// unitQueryTimeout bounds one systemctl question. systemctl waits on PID 1,
// which during a release upgrade's daemon-reexec, or a reboot, can be busy
// for a long time; a question with no bound held a follow loop with it.
const unitQueryTimeout = 15 * time.Second

// isActive asks systemd for a unit's state: what `systemctl is-active`
// printed, "" when it printed nothing. A var for tests.
var isActive = func(ctx context.Context, unit string) (string, error) {
	cmd := exec.CommandContext(ctx, "systemctl", "is-active", unit+".service")
	cmd.WaitDelay = time.Second
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	return strings.TrimSpace(out.String()), err
}

// unitActive reports whether a helper's transient unit is still there.
//
// Only systemd saying so counts as gone: "inactive" (also what an unloaded
// unit reads as), "failed" or "unknown". Anything else -- a timeout, a bus
// that is not there while systemd re-executes itself, no answer at all -- is
// read as still there, and asked again on the next look. Reading a failed
// question as "gone", as every follower once did, settled a release upgrade
// or a disk grow that was still running as interrupted, and set a repair
// going beside it.
func unitActive(unit string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), unitQueryTimeout)
	defer cancel()
	state, _ := isActive(ctx, unit)
	switch state {
	case "inactive", "failed", "unknown":
		return false
	}
	return true
}

// systemctl runs one systemctl command, bounded by unitQueryTimeout, and
// returns what it printed. Every systemctl the agent runs on a path that
// something waits on goes through here: a session being opened, a session
// being hung up during the agent's own shutdown, a helper being followed.
func systemctl(args ...string) ([]byte, error) { return quickOutput("systemctl", args...) }

// quickOutput runs a short query command, bounded by unitQueryTimeout, and
// returns what it printed.
func quickOutput(name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), unitQueryTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = time.Second
	return cmd.Output()
}
