package agent

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/agent/reporter"
	"github.com/gsoultan/argus/internal/recorder"
)

// headSender answers each session's upload as answers says, and remembers
// the chain head it was given.
type headSender struct {
	answers map[string]error
	heads   map[string]string
}

func (h *headSender) UploadRecording(_ context.Context, id, head, _ string) error {
	h.heads[id] = head
	return h.answers[id]
}

func backdate(t *testing.T, path string, d time.Duration) {
	t.Helper()
	at := time.Now().Add(-d)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// A recording an older agent shipped without a receipt, or that lost its
// marker, is queued again with its head recomputed. One the control plane
// holds gets a receipt and expires; one it has no session for is set aside,
// never deleted; and open, recent, tracked and database recordings are left
// alone.
func TestAdoptQueuesRecordingsNothingTracks(t *testing.T) {
	state := t.TempDir()
	recs := filepath.Join(state, "recordings")
	_ = os.MkdirAll(recs, 0o700)
	plain, head := sampleRecording(t)
	write := func(name string, old bool) string {
		p := filepath.Join(recs, name)
		if err := os.WriteFile(p, plain, 0o600); err != nil {
			t.Fatal(err)
		}
		if old {
			backdate(t, p, 26*24*time.Hour)
		}
		return p
	}
	write("legacy.cast", true)
	write("unreported.cast", true)
	write("open.cast", true)
	write("fresh.cast", false)
	write("tracked.cast", true)
	sql := write("db.argussql", true)

	send := &headSender{heads: map[string]string{}, answers: map[string]error{
		"unreported": &reporter.UploadError{Status: http.StatusConflict, Message: "this session has not been reported yet"},
	}}
	u := NewUploads(state, send, nil)
	u.Keep = 72 * time.Hour
	u.Recordings = recs
	u.Recording = func(id string) bool { return id == "open" }
	_ = os.MkdirAll(u.shippedDir(), 0o700)
	_ = os.WriteFile(filepath.Join(u.shippedDir(), "tracked.json"), []byte(`{"id":"tracked","path":"x","shipped_at":"2026-11-27T00:00:00Z"}`), 0o600)

	if n := u.Adopt(time.Now()); n != 2 {
		t.Fatalf("adopted %d, want 2 (legacy, unreported)", n)
	}
	if n := u.Adopt(time.Now()); n != 0 {
		t.Fatalf("adopted %d again, want none", n)
	}
	u.Pass(context.Background())

	if send.heads["legacy"] != head {
		t.Fatalf("shipped with head %q, want the sealed head %q", send.heads["legacy"], head)
	}
	for _, id := range []string{"open", "fresh", "tracked", "db"} {
		if _, ok := send.heads[id]; ok {
			t.Errorf("%s was shipped", id)
		}
	}
	// The control plane had no session for it: set aside, not retried, and
	// not adopted again.
	if _, err := os.Stat(filepath.Join(u.dir, "unreported.refused")); err != nil {
		t.Fatal("an adopted recording the control plane has no session for was not set aside")
	}
	if n := u.Adopt(time.Now()); n != 0 {
		t.Fatalf("adopted %d after a refusal, want none", n)
	}

	// The one the control plane holds now expires like any shipped one.
	if _, rm := u.Tidy(time.Now().Add(73 * time.Hour)); rm != 2 { // legacy, and tracked's receipt
		t.Fatalf("removed %d, want 2", rm)
	}
	if _, err := os.Stat(filepath.Join(recs, "legacy.cast"+recorder.CompressedExt)); !os.IsNotExist(err) {
		t.Error("the adopted, shipped recording outlived keep")
	}
	for _, name := range []string{"unreported.cast" + recorder.CompressedExt, "open.cast", "fresh.cast", "tracked.cast"} {
		if _, err := os.Stat(filepath.Join(recs, name)); err != nil {
			t.Errorf("%s is gone: %v", name, err)
		}
	}
	if _, err := os.Stat(sql); err != nil {
		t.Error("a database recording was touched")
	}
}

// A queued recording that is not adopted keeps being retried on a conflict:
// its session's end report may simply not have landed yet.
func TestAConflictIsRetriedForASealedRecording(t *testing.T) {
	state := t.TempDir()
	plain, head := sampleRecording(t)
	rec := filepath.Join(state, "a.cast")
	_ = os.WriteFile(rec, plain, 0o600)
	send := &headSender{heads: map[string]string{}, answers: map[string]error{
		"a": &reporter.UploadError{Status: http.StatusConflict},
	}}
	u := NewUploads(state, send, nil)
	u.Queue(SessionRecord{ID: "a", Path: rec, ChainHead: head})
	if waiting := u.Pass(context.Background()); waiting != 1 {
		t.Fatalf("waiting %d, want 1", waiting)
	}
	if _, err := os.Stat(filepath.Join(u.dir, "a.json")); err != nil {
		t.Fatal("a sealed recording was set aside on a conflict")
	}
}

func TestAdoptableID(t *testing.T) {
	for name, want := range map[string]string{
		"abc.cast":         "abc",
		"abc.cast.zst":     "abc",
		"abc.cast.gz":      "abc",
		"abc.argusrdp.zst": "abc",
		"abc.argussql":     "",
		"abc.cast.zst.tmp": "",
		".cast":            "",
		"a.b.cast":         "",
		"notes.txt":        "",
	} {
		got, ok := adoptableID(name)
		if got != want || ok != (want != "") {
			t.Errorf("adoptableID(%q) = %q, %v; want %q", name, got, ok, want)
		}
	}
}
