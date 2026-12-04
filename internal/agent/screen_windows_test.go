package agent

import (
	"runtime"
	"testing"
	"time"
)

// The first capture is a whole picture of the screen, whether or not
// anything on it has been drawn since. Desktop Duplication gives its first
// frame only when the screen is next drawn, and the capturer showed nothing
// until then: on an idle console a screen share stayed blank until a clock
// ticked or a window changed.
func TestTheFirstCaptureIsTheWholeScreen(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	c := newConsoleCapturer(false)
	defer c.Close()
	start := time.Now()
	shot, changed, err := c.Capture(screenMinGap)
	if err != nil {
		t.Skipf("this host's screen cannot be captured: %v", err)
	}
	t.Logf("captured with %s in %v", c.kind(), time.Since(start))
	if !changed || shot.fb == nil || shot.width <= 0 || shot.height <= 0 {
		t.Fatalf("the first capture (%s) showed nothing: changed %v, %dx%d", c.kind(), changed, shot.width, shot.height)
	}
	if shot.dirty != nil {
		t.Fatalf("the first capture said only part of the screen changed: %v", shot.dirty)
	}
}
