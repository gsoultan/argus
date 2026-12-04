//go:build linux

package agent

import (
	"bytes"
	"compress/flate"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/rdp"
)

/*
TestScreenSimSlowLink shares a busy X screen through the agent's own screen
client, to a pretended browser behind a slow link, and says what that
browser gets: frames a second, how far behind they are, how long a typed key
takes to show, and what crossed the link. It is a measuring tool, not a
check: it runs only with ARGUS_SCREEN_SIM set (a kbit/s figure, e.g. 500),
and needs Xvfb and xterm.

	ARGUS_SCREEN_SIM=500 go test ./internal/agent -run TestScreenSimSlowLink -v

ARGUS_SCREEN_SIM_RTT sets the round trip (100ms), ARGUS_SCREEN_SIM_FOR how
long to measure (20s), and ARGUS_SCREEN_SIM_LOAD what keeps the screen busy:
"scroll", a terminal filling the screen with a directory listing, or "type"
(the default), the same in the top half while keys are typed into a shell in
the bottom half, about eight a second, "quiet", the typing alone, or
"still", a screen of text that does not change, for the first paint.
ARGUS_SCREEN_SIM_SIZE sets the screen (1024x768), and ARGUS_SCREEN_SIM_SLOW=0
opens it as for a browser that did not say its link is slow.
ARGUS_SCREEN_SIM_TRACE=1 logs the gauge each second, and =frames each frame.

The link is the one deskdrill pretends in CI (-link, -rtt): the bytes the
browser gets are deflated with context takeover, as the control plane's
WebSocket does, wait in a sender's buffer of 64 KiB, cross at the link's
rate after half the round trip, and are acknowledged the other half later.
What it leaves out is the control plane and the tunnel, which add a LAN's
worth of time.
*/
func TestScreenSimSlowLink(t *testing.T) {
	kbit, _ := strconv.Atoi(os.Getenv("ARGUS_SCREEN_SIM"))
	if kbit <= 0 {
		t.Skip("ARGUS_SCREEN_SIM is not set")
	}
	rtt := simDuration("ARGUS_SCREEN_SIM_RTT", 100*time.Millisecond)
	measureFor := simDuration("ARGUS_SCREEN_SIM_FOR", 20*time.Second)
	load := orDefault(os.Getenv("ARGUS_SCREEN_SIM_LOAD"), "type")
	if _, err := exec.LookPath("xterm"); err != nil {
		t.Skip("xterm is not installed")
	}
	w, h := 1024, 768
	if _, err := fmt.Sscanf(os.Getenv("ARGUS_SCREEN_SIM_SIZE"), "%dx%d", &w, &h); err != nil {
		w, h = 1024, 768
	}
	display := startXvfb(t, w, h)
	cookie, _ := hex.DecodeString(os.Getenv(x11CookieEnv))
	auth := filepath.Join(t.TempDir(), "auth")
	if err := os.WriteFile(auth, wildAuth(strings.TrimPrefix(display, ":"), cookie), 0o600); err != nil {
		t.Fatal(err)
	}
	xterm := func(geometry, script string) {
		cmd := exec.Command("xterm", "-geometry", geometry, "-fa", "DejaVu Sans Mono", "-fs", "9",
			"-e", "bash", "-c", script)
		cmd.Env = append(os.Environ(), "XAUTHORITY="+auth)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	}
	// The typing shell's top edge, in pixels; frames reaching below it show
	// what was typed.
	typeTop := h
	switch load {
	case "scroll":
		xterm("160x60+0+0", "while :; do ls -laR /usr/share; done")
	case "type":
		xterm("160x22+0+0", "while :; do ls -laR /usr/share; done")
		xterm("160x28+0+420", "PS1='$ ' bash --norc")
		typeTop = 430
	case "still":
		// A screen full of text that does not change: what the first
		// paint has to carry.
		xterm("320x90+0+0", "ls -laR /usr/share | head -300; sleep 1000")
	case "quiet":
		xterm("160x28+0+420", "PS1='$ ' bash --norc")
		typeTop = 430
	default:
		t.Fatalf("ARGUS_SCREEN_SIM_LOAD %q is not scroll, type, quiet or still", load)
	}
	time.Sleep(time.Second)

	opened := time.Now()
	slow := os.Getenv("ARGUS_SCREEN_SIM_SLOW") != "0"
	c, err := openScreenOn(x11HelperHost{}, screenWants{slow: slow, scroll: true}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	l := newSimLink(kbit, rtt)
	ready := time.Since(opened)
	// First paint: the browser has had every part of the screen once.
	var (
		paintMu           sync.Mutex
		covered           = make([]bool, ((w+63)/64)*((h+63)/64))
		left              = len(covered)
		firstAny, painted time.Duration
	)
	warm := 5 * time.Second
	started := time.Now()
	measuring := func() bool { return time.Since(started) > warm }
	done := make(chan struct{})
	defer close(done)

	// Keys: one down and up every 125 ms into the bottom shell, after a
	// click to focus it; each is shown when the first frame drawn below
	// typeTop and made after it arrives.
	var (
		keyMu   sync.Mutex
		pending []time.Time
		echoes  []float64
	)
	if typeTop < h {
		go func() {
			_ = c.Send(rdp.InputEvent{Kind: "mouse", X: 400, Y: 600})
			_ = c.Send(rdp.InputEvent{Kind: "button", X: 400, Y: 600, Down: true})
			_ = c.Send(rdp.InputEvent{Kind: "button", X: 400, Y: 600})
			tick := time.NewTicker(125 * time.Millisecond)
			defer tick.Stop()
			for n := 0; ; n++ {
				select {
				case <-done:
					return
				case <-tick.C:
				}
				code := uint8(0x1E) // a
				if n%40 == 39 {
					code = 0x1C // enter, so the line does not wrap forever
				}
				keyMu.Lock()
				pending = append(pending, time.Now())
				keyMu.Unlock()
				_ = c.Send(rdp.InputEvent{Kind: "key", Scancode: code, Down: true})
				_ = c.Send(rdp.InputEvent{Kind: "key", Scancode: code})
			}
		}()
	}

	if os.Getenv("ARGUS_SCREEN_SIM_TRACE") != "" {
		go func() {
			tick := time.NewTicker(time.Second)
			defer tick.Stop()
			for {
				select {
				case <-done:
					return
				case <-tick.C:
				}
				c.mu.Lock()
				g := &c.link
				t.Logf("rate %d window %d best %v frames in flight %d, bytes %d; on the link %d",
					g.rate, g.window(), g.best, c.marked-c.acked, g.sent-g.got[(g.gotN+len(g.got)-1)%len(g.got)].bytes, l.held())
				c.mu.Unlock()
			}
		}()
	}
	stop := time.AfterFunc(warm+measureFor, func() { _ = c.Close() })
	defer stop.Stop()
	var frames, copies, raw int
	for time.Since(started) < warm+measureFor {
		bitmaps, err := c.NextBitmaps()
		if err != nil && time.Since(started) >= warm+measureFor {
			break // closed by the deadline below, on a screen that is still
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(bitmaps) > 0 {
			var msg []byte
			echo := false
			for _, b := range bitmaps {
				msg = append(msg, rdp.EncodeBitmap(b)...)
				echo = echo || b.Y+b.Height > typeTop
				if b.Copy && measuring() {
					copies++
				}
			}
			if os.Getenv("ARGUS_SCREEN_SIM_TRACE") == "frames" {
				keyMu.Lock()
				oldest := time.Duration(0)
				if len(pending) > 0 {
					oldest = time.Since(pending[0])
				}
				keyMu.Unlock()
				c.mu.Lock()
				rate, told := c.link.rate, c.link.told
				c.mu.Unlock()
				var at []string
				for _, b := range bitmaps {
					at = append(at, strconv.Itoa(b.X/64)+","+strconv.Itoa(b.Y/64))
				}
				t.Logf("tiles %v", at)
				t.Logf("frame %d rects, %d bytes, echo %v, oldest key %v, rate %d told %d", len(bitmaps), len(msg), echo, oldest, rate, told)
			}
			var cells []int
			for _, b := range bitmaps {
				for y := b.Y / 64; y <= (b.Y+b.Height-1)/64; y++ {
					for x := b.X / 64; x <= (b.X+b.Width-1)/64; x++ {
						cells = append(cells, y*((w+63)/64)+x)
					}
				}
			}
			var keys []time.Time
			if echo {
				keyMu.Lock()
				keys, pending = pending, nil
				keyMu.Unlock()
			}
			if measuring() {
				raw += len(msg)
				frames++
			}
			on := measuring()
			l.send(msg, func(at time.Time) {
				paintMu.Lock()
				if firstAny == 0 {
					firstAny = at.Sub(opened)
				}
				for _, i := range cells {
					if i < len(covered) && !covered[i] {
						covered[i] = true
						left--
					}
				}
				if left == 0 && painted == 0 {
					painted = at.Sub(opened)
				}
				paintMu.Unlock()
				if !on {
					return
				}
				l.shown(at)
				keyMu.Lock()
				for _, k := range keys {
					echoes = append(echoes, float64(at.Sub(k).Milliseconds()))
				}
				keyMu.Unlock()
			})
		}
		if id, lag, ok := c.TakeMark(); ok {
			if measuring() {
				l.lag(lag)
			}
			l.send(rdp.EncodeMark(id, lag), func(time.Time) {
				time.AfterFunc(rtt/2, func() { c.Ack(id) })
			})
		}
		if !measuring() {
			l.reset()
		}
	}
	keyMu.Lock()
	slices.Sort(echoes)
	keyMu.Unlock()
	r := l.report(measureFor)
	r["framesSent"] = float64(frames)
	paintMu.Lock()
	r["readyMS"], r["firstMS"], r["paintMS"] = float64(ready.Milliseconds()), float64(firstAny.Milliseconds()), float64(painted.Milliseconds())
	paintMu.Unlock()
	r["copies"] = float64(copies)
	r["rawKbit"] = float64(raw*8) / measureFor.Seconds() / 1000
	if typeTop < h {
		r["keyP50"], r["keyP95"], r["keys"] = pct(echoes, 50), pct(echoes, 95), float64(len(echoes))
	}
	out, _ := json.Marshal(r)
	t.Logf("%s behind %d kbit/s, rtt %v: %s", load, kbit, rtt, out)
}

// simLink is the pretended link of TestScreenSimSlowLink.
type simLink struct {
	rate float64
	rtt  time.Duration

	mu     sync.Mutex
	free   time.Time // when the link has sent what it holds
	queued int       // bytes sent but not yet across
	wire   int
	at     []time.Time
	lags   []float64
	zbuf   bytes.Buffer
	zw     *flate.Writer
}

func newSimLink(kbit int, rtt time.Duration) *simLink {
	l := &simLink{rate: float64(kbit * 1000), rtt: rtt}
	l.zw, _ = flate.NewWriter(&l.zbuf, flate.BestSpeed)
	return l
}

// send deflates one WebSocket message and puts it on the link; arrive is
// called when the browser has it. It returns once the sender's buffer has
// room, as a socket write does.
func (l *simLink) send(msg []byte, arrive func(at time.Time)) {
	l.mu.Lock()
	l.zbuf.Reset()
	_, _ = l.zw.Write(msg)
	_ = l.zw.Flush()
	n := l.zbuf.Len() + 6 // the WebSocket and TLS framing, roughly
	now := time.Now()
	if l.free.Before(now) {
		l.free = now
	}
	l.free = l.free.Add(time.Duration(float64(n*8) / l.rate * float64(time.Second)))
	at := l.free.Add(l.rtt / 2)
	l.queued += n
	l.wire += n
	l.mu.Unlock()
	time.AfterFunc(time.Until(at), func() {
		l.mu.Lock()
		l.queued -= n
		l.mu.Unlock()
		arrive(at)
	})
	for {
		l.mu.Lock()
		q := l.queued
		l.mu.Unlock()
		if q < 64<<10 {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (l *simLink) held() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.queued
}

func (l *simLink) shown(at time.Time) {
	l.mu.Lock()
	l.at = append(l.at, at)
	l.mu.Unlock()
}

func (l *simLink) lag(d time.Duration) {
	l.mu.Lock()
	l.lags = append(l.lags, float64(d.Milliseconds()))
	l.mu.Unlock()
}

func (l *simLink) reset() {
	l.mu.Lock()
	l.wire = 0
	l.mu.Unlock()
}

func (l *simLink) report(over time.Duration) map[string]float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	slots := map[int64]bool{}
	var gaps []float64
	for i, at := range l.at {
		slots[at.UnixNano()/int64(time.Second/60)] = true
		if i > 0 {
			gaps = append(gaps, float64(at.Sub(l.at[i-1]).Milliseconds()))
		}
	}
	slices.Sort(l.lags)
	slices.Sort(gaps)
	secs := over.Seconds()
	return map[string]float64{
		"fps": float64(len(slots)) / secs, "kbit": float64(l.wire*8) / secs / 1000,
		"rttP50": pct(l.lags, 50), "rttP95": pct(l.lags, 95), "gapP95": pct(gaps, 95),
	}
}

func pct(v []float64, p int) float64 {
	if len(v) == 0 {
		return 0
	}
	return v[min(len(v)-1, len(v)*p/100)]
}

func simDuration(env string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(env)); err == nil {
		return d
	}
	return def
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// wildAuth is an Xauthority record any host name matches, for xterm.
func wildAuth(number string, cookie []byte) []byte {
	b := xauthEntry(number, cookie)
	b[0], b[1] = 0xff, 0xff // FamilyWild
	return b
}
