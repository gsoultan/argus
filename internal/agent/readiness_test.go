package agent

import (
	"sync"
	"testing"
)

// An agent update on Windows was put back though the new version was
// serving: the socket and the tunnel came up 14 ms apart, each wrote
// ready.json from its own reading of the two, through the same temporary
// file, and the file ended without "listening". The helper waits for both.
func TestReadinessKeepsBothOfTwoAtOnce(t *testing.T) {
	dir := t.TempDir()
	for i := range 300 {
		r := NewReadiness(dir, "1.1.0")
		var wg sync.WaitGroup
		start := make(chan struct{})
		for _, say := range []func(){r.Listening, r.TunnelUp} {
			wg.Go(func() { <-start; say() })
		}
		// The helper, reading all the while.
		wg.Go(func() {
			<-start
			for range 5 {
				ReadReady(dir)
			}
		})
		close(start)
		wg.Wait()
		if got, ok := ReadReady(dir); !ok || !got.Listening || !got.Tunnel {
			t.Fatalf("round %d: %+v (read %v), want listening and the tunnel", i, got, ok)
		}
	}
}
