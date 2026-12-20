package agent

import (
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The order gate across an upgrade. An agent must keep taking orders from a
control plane that does not sign yet, and must stop taking unsigned ones once
it has had a signed one -- across a restart too.
*/

var gateBody = []byte(`{"status":"ok","uninstall":true}` + "\n")

func gateKey(t *testing.T, dir string) ed25519.PrivateKey {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pin := NewGrantPin(dir)
	if _, err := pin.Check(k.Public().(ed25519.PublicKey)); err != nil {
		t.Fatal(err)
	}
	return k
}

func gateSign(t *testing.T, k ed25519.PrivateKey, host string, at time.Time) string {
	t.Helper()
	tok, err := tunnel.SignOrders(k, host, gateBody, at)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestAnOlderControlPlaneIsStillObeyed(t *testing.T) {
	dir := t.TempDir()
	gateKey(t, dir)
	g := &OrderGate{StateDir: dir, Host: "web-01"}
	if take, err := g.Accept("", gateBody); !take || err != nil {
		t.Fatalf("an unsigned reply before any signed one was refused: %v %v", take, err)
	}
	if g.Locked() {
		t.Error("an unsigned reply switched the gate on")
	}
}

func TestAnAgentThatHasNotPinnedAKeyYetTakesUnsignedReplies(t *testing.T) {
	dir := t.TempDir()
	_, k, _ := ed25519.GenerateKey(rand.Reader)
	g := &OrderGate{StateDir: dir, Host: "web-01"}
	if take, _ := g.Accept(gateSign(t, k, "web-01", time.Now()), gateBody); !take {
		t.Fatal("refused a reply with nothing pinned to check it with")
	}
	if g.Locked() {
		t.Error("switched on without having verified anything")
	}
}

func TestOnceSignedUnsignedRepliesAreRefused(t *testing.T) {
	dir := t.TempDir()
	k := gateKey(t, dir)
	g := &OrderGate{StateDir: dir, Host: "web-01"}
	if take, err := g.Accept(gateSign(t, k, "web-01", time.Now()), gateBody); !take {
		t.Fatalf("refused the control plane's own signed reply: %v", err)
	}
	if take, _ := g.Accept("", gateBody); take {
		t.Fatal("an unsigned reply was acted on after a signed one")
	}
	// A restart: the switch is on disk, not only in memory.
	again := &OrderGate{StateDir: dir, Host: "web-01"}
	if take, _ := again.Accept("", gateBody); take {
		t.Fatal("an unsigned reply was acted on after a restart")
	}
}

func TestASignedReplyIsNotReplayed(t *testing.T) {
	dir := t.TempDir()
	k := gateKey(t, dir)
	g := &OrderGate{StateDir: dir, Host: "web-01"}
	now := time.Now()
	old := gateSign(t, k, "web-01", now.Add(-10*time.Minute))
	if take, _ := g.Accept(old, gateBody); !take {
		t.Fatal("refused a fresh signed reply")
	}
	if take, _ := g.Accept(gateSign(t, k, "web-01", now), gateBody); !take {
		t.Fatal("refused a newer signed reply")
	}
	if take, _ := g.Accept(old, gateBody); take {
		t.Fatal("an older signed reply was acted on again")
	}
	// A replica a few seconds behind is not a replay.
	if take, err := g.Accept(gateSign(t, k, "web-01", now.Add(-5*time.Second)), gateBody); !take {
		t.Fatalf("refused a reply from a replica a few seconds behind: %v", err)
	}
}

func TestASignedReplyMustVerify(t *testing.T) {
	dir := t.TempDir()
	k := gateKey(t, dir)
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	g := &OrderGate{StateDir: dir, Host: "web-01"}
	if take, _ := g.Accept(gateSign(t, other, "web-01", time.Now()), gateBody); take {
		t.Fatal("a reply signed with another key was acted on")
	}
	if take, _ := g.Accept(gateSign(t, k, "db-01", time.Now()), gateBody); take {
		t.Fatal("another host's reply was acted on")
	}
}

// A switch file that cannot be read counts as on: refusing unsigned replies
// is the side to be wrong on.
func TestAnUnreadableSwitchCountsAsOn(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, SignedOrdersFile), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := &OrderGate{StateDir: dir, Host: "web-01"}
	if take, _ := g.Accept("", gateBody); take {
		t.Fatal("an unsigned reply was acted on with the switch file unreadable")
	}
}

// A full disk used to make the gate refuse every signed reply, because it
// could not write signed-orders.json before acting. The agent then ignored
// the log cleanup that would have freed the disk, and the console showed
// the cleanup "Starting" and the scan "Scanning…" for days. A reply that
// verifies is acted on when the state cannot be written; the state is kept
// in memory, so replays and unsigned replies are still refused.
func TestAFullDiskDoesNotStopOrders(t *testing.T) {
	dir := t.TempDir()
	k := gateKey(t, dir)
	full := true
	g := &OrderGate{StateDir: dir, Host: "web-01", write: func(path string, b []byte) error {
		if full {
			return syscall.ENOSPC
		}
		return writePrivate(path, b)
	}}
	now := time.Now()
	first := gateSign(t, k, "web-01", now.Add(-time.Minute))
	if take, err := g.Accept(first, gateBody); !take {
		t.Fatalf("a signed reply was refused because the disk is full: %v", err)
	}
	if g.Unsaved() == "" {
		t.Error("the gate does not say its state is only in memory")
	}
	if take, _ := g.Accept("", gateBody); take {
		t.Fatal("an unsigned reply was acted on after a signed one, with the disk full")
	}
	if take, _ := g.Accept(gateSign(t, k, "web-01", now), gateBody); !take {
		t.Fatal("a newer signed reply was refused with the disk full")
	}
	if take, _ := g.Accept(first, gateBody); take {
		t.Fatal("an older signed reply was replayed with the disk full")
	}
	// Space comes back: the next reply writes the state.
	full = false
	if take, _ := g.Accept(gateSign(t, k, "web-01", now.Add(time.Second)), gateBody); !take {
		t.Fatal("refused once the disk had room")
	}
	if g.Unsaved() != "" {
		t.Errorf("still says unsaved once written: %s", g.Unsaved())
	}
	again := &OrderGate{StateDir: dir, Host: "web-01"}
	if take, _ := again.Accept("", gateBody); take {
		t.Fatal("the switch was not written once the disk had room")
	}
}

// One reply stamped hours ahead -- a control plane whose clock had jumped --
// used to become the mark every later reply was checked against. Every honest
// reply after it was refused as "a reply replayed", the update that would have
// fixed the agent included, and the console showed cleanups and scans waiting
// until real time caught up with the bad stamp. Such a reply is refused now,
// and a mark already that far ahead is dropped.
func TestAClockFarAheadDoesNotLockTheAgentOut(t *testing.T) {
	dir := t.TempDir()
	k := gateKey(t, dir)
	now := time.Now()
	g := &OrderGate{StateDir: dir, Host: "web-01", Now: func() time.Time { return now }}
	if take, err := g.Accept(gateSign(t, k, "web-01", now), gateBody); !take {
		t.Fatalf("refused the control plane's own signed reply: %v", err)
	}
	ahead := now.Add(5*time.Hour + 38*time.Minute)
	if take, _ := g.Accept(gateSign(t, k, "web-01", ahead), gateBody); take {
		t.Fatal("a reply stamped hours ahead of this host's clock was acted on")
	}
	if take, err := g.Accept(gateSign(t, k, "web-01", now.Add(time.Second)), gateBody); !take {
		t.Fatalf("an honest reply was refused after one stamped far ahead: %v", err)
	}
}

func TestAMarkLeftFarAheadIsDropped(t *testing.T) {
	dir := t.TempDir()
	k := gateKey(t, dir)
	now := time.Now()
	// What an agent before the check above wrote.
	stuck := `{"since":"2026-01-01T00:00:00Z","last":"` +
		now.Add(5*time.Hour+38*time.Minute).UTC().Format(time.RFC3339) + `"}`
	if err := os.WriteFile(filepath.Join(dir, SignedOrdersFile), []byte(stuck), 0o600); err != nil {
		t.Fatal(err)
	}
	g := &OrderGate{StateDir: dir, Host: "web-01", Now: func() time.Time { return now }}
	if take, err := g.Accept(gateSign(t, k, "web-01", now), gateBody); !take {
		t.Fatalf("still refused with the mark hours ahead: %v", err)
	}
	// Still locked, and replays are refused against the new mark.
	if take, _ := g.Accept("", gateBody); take {
		t.Fatal("dropping the mark let an unsigned reply through")
	}
	if take, _ := g.Accept(gateSign(t, k, "web-01", now.Add(-10*time.Minute)), gateBody); take {
		t.Fatal("an older reply was acted on after the mark was dropped")
	}
	again := &OrderGate{StateDir: dir, Host: "web-01", Now: func() time.Time { return now }}
	if take, err := again.Accept(gateSign(t, k, "web-01", now.Add(time.Second)), gateBody); !take {
		t.Fatalf("the dropped mark came back after a restart: %v", err)
	}
}

// A mark ahead by less than MaxOrdersAge is kept -- it could be an honest
// control plane a little ahead -- but the refusal says a clock moved, not that
// someone replayed a reply, and when it clears.
func TestAMarkSlightlyAheadSaysItIsAClock(t *testing.T) {
	dir := t.TempDir()
	k := gateKey(t, dir)
	now := time.Now()
	g := &OrderGate{StateDir: dir, Host: "web-01", Now: func() time.Time { return now }}
	if take, err := g.Accept(gateSign(t, k, "web-01", now.Add(20*time.Minute)), gateBody); !take {
		t.Fatalf("refused a control plane 20 minutes ahead: %v", err)
	}
	_, err := g.Accept(gateSign(t, k, "web-01", now), gateBody)
	if err == nil {
		t.Fatal("a reply before the mark was acted on")
	}
	if !strings.Contains(err.Error(), "a clock was wrong") {
		t.Errorf("the refusal blames a replay, not the clock: %v", err)
	}
}
