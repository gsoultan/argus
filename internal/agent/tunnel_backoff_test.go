package agent

import (
	"testing"
	"time"
)

// A control plane that accepted the tunnel and dropped it at once reset the
// agent's backoff every time, so each agent reconnected every second for as
// long as that went on: a fleet coming back from its reboots together held
// an overloaded control plane down. Short connections back off; one that
// lasted starts over.
func TestShortTunnelConnectionsBackOff(t *testing.T) {
	backoff := time.Second
	var waits []time.Duration
	for range 12 {
		var wait time.Duration
		wait, backoff = afterSession(200*time.Millisecond, backoff)
		waits = append(waits, wait)
	}
	if waits[0] != time.Second || waits[1] != 2*time.Second || waits[3] != 8*time.Second {
		t.Fatalf("waits do not double: %v", waits)
	}
	if last := waits[len(waits)-1]; last != 5*time.Minute {
		t.Fatalf("backoff should stop at five minutes, got %v", last)
	}

	wait, next := afterSession(10*time.Minute, backoff)
	if wait != time.Second || next != time.Second {
		t.Fatalf("a connection that lasted should reconnect at once and start over: wait %v next %v", wait, next)
	}
}
