//go:build !windows

package agent

import (
	"context"
	"errors"
	"testing"
)

// A follower asked systemctl whether its helper was still running and read
// any failure as "no". While systemd re-executes itself part way through a
// release upgrade, systemctl cannot reach it for a moment; the agent then
// settled the upgrade, still running, as interrupted and started a package
// repair beside it. Only systemd's own answer that the unit is gone counts.
func TestUnitActiveReadsOnlySystemdsAnswerAsGone(t *testing.T) {
	cases := []struct {
		state string
		err   error
		want  bool
	}{
		{"active", nil, true},
		{"activating", errors.New("exit status 3"), true},
		{"deactivating", errors.New("exit status 3"), true},
		{"reloading", nil, true},
		{"inactive", errors.New("exit status 3"), false},
		{"failed", errors.New("exit status 3"), false},
		{"unknown", errors.New("exit status 3"), false},
		// No answer: the bus is down, systemctl timed out, or is missing.
		{"", errors.New("exit status 1"), true},
		{"", context.DeadlineExceeded, true},
		{"", errors.New("signal: killed"), true},
	}
	defer func(f func(context.Context, string) (string, error)) { isActive = f }(isActive)
	for _, c := range cases {
		isActive = func(context.Context, string) (string, error) { return c.state, c.err }
		if got := unitActive("argus-packages-x"); got != c.want {
			t.Errorf("state %q err %v: active = %v, want %v", c.state, c.err, got, c.want)
		}
	}
}
