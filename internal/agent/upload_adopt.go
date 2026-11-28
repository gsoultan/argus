package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/rdp"
	"github.com/gsoultan/argus/internal/recorder"
)

/*
Adopting recordings nothing tracks.

Tidy expires only a recording with a receipt in uploads/shipped. Agents before
receipts let go of a recording's marker once it shipped and wrote nothing, so
every recording they shipped stayed on the host for ever; so did one that was
recorded before the host was enrolled, or whose marker was lost. On a busy
host that is gigabytes the console's "Keep on servers for" never touches.

Adopt finds them -- a terminal or desktop recording in the recordings
directory with no upload marker, no refusal and no receipt, not being
recorded now and untouched for an hour -- and queues each as if it had just
been sealed, with the chain head recomputed from the file. Shipping then
decides:

  - the control plane already holds it (an older agent shipped it): it says
    so, a receipt is written, and Tidy expires it like any other;
  - the control plane has the session but not the recording: it verifies
    and stores it, as it would have at seal;
  - the control plane has no session with that head -- never reported, or
    never sealed -- the marker becomes a refusal and the file stays, as the
    only copy there is.

Nothing is deleted here: a recording is still removed only once the control
plane holds a verified copy.
*/

// adoptQuiet is how long a recording must be untouched before Adopt takes
// it, so one sealed a moment ago is left to OnSession's own marker.
const adoptQuiet = time.Hour

// Adopt queues the recordings in u.Recordings that nothing tracks, and
// reports how many.
func (u *Uploads) Adopt(now time.Time) int {
	if u == nil || u.send == nil || u.Recordings == "" {
		return 0
	}
	entries, err := os.ReadDir(u.Recordings)
	if err != nil {
		return 0
	}
	adopted := 0
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		id, ok := adoptableID(e.Name())
		if !ok || u.tracked(id) || (u.Recording != nil && u.Recording(id)) {
			continue
		}
		fi, err := e.Info()
		if err != nil || now.Sub(fi.ModTime()) < adoptQuiet {
			continue
		}
		path := filepath.Join(u.Recordings, e.Name())
		head, err := chainHeadOf(path)
		if err != nil || head == "" {
			if u.warnOnce("adopt:" + id) {
				u.log.Warn("cannot read a recording nothing tracks; it stays on this host as it is",
					"session", id, "path", path, "error", err)
			}
			continue
		}
		if err := os.MkdirAll(u.dir, 0o700); err != nil {
			return adopted
		}
		b, _ := json.Marshal(uploadMarker{ID: id, Path: path, ChainHead: head, Adopted: true})
		if err := os.WriteFile(filepath.Join(u.dir, id+".json"), b, 0o600); err != nil {
			u.log.Error("cannot queue a recording nothing tracks", "session", id, "error", err)
			continue
		}
		adopted++
	}
	if adopted > 0 {
		u.log.Info("queued recordings no marker or receipt tracked; the control plane decides which it holds",
			"count", adopted)
	}
	return adopted
}

// tracked reports whether id has an upload marker, a refusal or a receipt.
func (u *Uploads) tracked(id string) bool {
	for _, p := range []string{
		filepath.Join(u.dir, id+".json"),
		filepath.Join(u.dir, id+".refused"),
		filepath.Join(u.shippedDir(), id+".json"),
	} {
		if _, err := os.Lstat(p); err == nil {
			return true
		}
	}
	return false
}

// adoptableID is the session id of a terminal or desktop recording's file
// name, plain or compressed. Database recordings stream to the control plane
// as they are made and are not shipped, and anything else is not a recording.
func adoptableID(name string) (string, bool) {
	base := strings.TrimSuffix(strings.TrimSuffix(name, recorder.CompressedExt), ".gz")
	for _, ext := range []string{".cast", rdp.Extension} {
		if id, ok := strings.CutSuffix(base, ext); ok && id != "" && !strings.ContainsAny(id, ". ") {
			return id, true
		}
	}
	return "", false
}

// chainHeadOf recomputes the chain head of the recording at path.
func chainHeadOf(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	v, err := recorder.Verify(f, "")
	if err != nil {
		return "", err
	}
	if v.Lines == 0 {
		return "", nil
	}
	return v.Head, nil
}
