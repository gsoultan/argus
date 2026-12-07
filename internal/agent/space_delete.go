package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

/*
Deleting files the walk found, from the console.

The console names files only from the walk's own list of largest files, and
the control plane plans only from the report it holds: no path reaches here
that a walk did not report. The helper (`argus-agent space-delete`, as root,
outside the sandbox, through systemd-run) checks every file again just
before it goes, and leaves it alone, saying why, when it is not the file the
walk saw or not one to delete by hand:

  - a plain absolute path, not through a symlinked folder, a regular file;
  - the same size and modified time as the walk saw;
  - a kind deleted by hand: not a log (the Logs tab cleans those and keeps
    login and audit records), a database, swap, a container's layer or
    Argus's own files, and nowhere the system keeps itself (/usr, /etc...);
  - not held open by a running program, which would keep its space anyway;
  - no other name for the same file, which would keep its space too.

Deleting a few dozen files takes moments, so the daemon waits for the helper
and reads what it did from its output. A run the agent restarted during is
called interrupted, and the next walk shows what is left.
*/

// SpaceDeleteRequest is a deletion the console asked for.
type SpaceDeleteRequest struct {
	ID    string      `json:"id"`
	Files []SpaceFile `json:"files"`
}

// SpaceRemoved is a file a deletion removed.
type SpaceRemoved struct {
	Path     string    `json:"path"`
	Bytes    int64     `json:"bytes"`
	Modified time.Time `json:"modified"`
}

// SpaceSkipped is a file a deletion left alone, and why.
type SpaceSkipped struct {
	Path string `json:"path"`
	Why  string `json:"why"`
}

// SpaceRunStatus is what the agent says about a deletion, on every heartbeat
// until the console has it.
type SpaceRunStatus struct {
	ID         string         `json:"id"`
	State      string         `json:"state"`
	Message    string         `json:"message,omitempty"`
	Freed      int64          `json:"freed"`
	Removed    []SpaceRemoved `json:"removed,omitempty"`
	Skipped    []SpaceSkipped `json:"skipped,omitempty"`
	StartedAt  time.Time      `json:"started_at"`
	FinishedAt time.Time      `json:"finished_at,omitempty"`
	At         time.Time      `json:"at"`
}

// Finished reports whether the deletion has reached an end.
func (s SpaceRunStatus) Finished() bool {
	switch s.State {
	case RunDone, RunFailed, RunInterrupted:
		return true
	}
	return false
}

// SpaceDeletePlan is what the helper is handed.
type SpaceDeletePlan struct {
	SpaceDeleteRequest
	StateDir string `json:"state_dir"`
}

const (
	spaceRunFile       = "space-run.json"
	maxSpaceDelete     = 50
	spaceDeleteTimeout = 10 * time.Minute
)

// spaceDeletable are the kinds a person deletes by hand here; "" is a file
// the path says nothing about.
var spaceDeletable = map[string]bool{"": true, SpaceDump: true, SpaceArchive: true, SpacePackages: true, SpaceTrash: true}

// spaceSystemPrefixes are where the system keeps itself: a file there is a
// package's, and removing it breaks the package.
var spaceSystemPrefixes = []string{"/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32", "/usr", "/etc",
	"/boot", "/proc", "/sys", "/dev", "/run", "/var/lib/dpkg", "/var/lib/rpm", "/var/lib/apt/lists", "/snap"}

// validSpaceRequest checks the shape of a request before anything starts.
// Each file is checked again by the helper, just before it goes.
func validSpaceRequest(req SpaceDeleteRequest) error {
	if !reRunID.MatchString(req.ID) {
		return fmt.Errorf("the deletion's id is malformed")
	}
	if len(req.Files) == 0 {
		return fmt.Errorf("no file to delete was named")
	}
	if len(req.Files) > maxSpaceDelete {
		return fmt.Errorf("too many files at once: at most %d", maxSpaceDelete)
	}
	for _, f := range req.Files {
		if !path.IsAbs(f.Path) || path.Clean(f.Path) != f.Path || f.Path == "/" {
			return fmt.Errorf("%q is not a plain absolute path", f.Path)
		}
	}
	return nil
}

// spaceRefuse says why the file at p is not one to delete from here, by
// where it is and what it is for, or "".
func spaceRefuse(p, stateDir string, swaps map[string]bool) string {
	for _, x := range spaceSystemPrefixes {
		if p == x || strings.HasPrefix(p, x+"/") {
			return "the system keeps its own files there"
		}
	}
	if why := protectedLinux(p, stateDir, nil); why != "" {
		return why
	}
	switch k := spaceKind(p, false, swaps); {
	case k == SpaceLog:
		return "a log: clean it from the Logs tab, which keeps login and audit records"
	case !spaceDeletable[k]:
		return map[string]string{
			SpaceSwap: "swap in use", SpaceDatabase: "a database's own file", SpaceContainer: "a container's file: prune images instead",
			SpaceArgus: "Argus's own files",
		}[k]
	}
	return ""
}

// startDeleteLocked starts a deletion the console asked for, once.
func (s *Space) startDeleteLocked(ctx context.Context, req SpaceDeleteRequest) {
	if req.ID == s.run.ID {
		return
	}
	if s.run.ID != "" && !s.run.Finished() {
		s.Log.Warn("space: a deletion was asked for while another is going; it waits", "going", s.run.ID, "asked", req.ID)
		return
	}
	now := s.now().UTC()
	st := SpaceRunStatus{ID: req.ID, StartedAt: now, At: now}
	if reason := s.platform.supported(); reason != "" {
		st.State, st.Message, st.FinishedAt = RunFailed, reason, now
		s.setRunLocked(st)
		return
	}
	if err := validSpaceRequest(req); err != nil {
		st.State, st.Message, st.FinishedAt = RunFailed, err.Error(), now
		s.setRunLocked(st)
		return
	}
	st.State = RunRunning
	s.setRunLocked(st)
	s.Log.Info("space: deletion started", "id", req.ID, "files", len(req.Files))
	go s.deleteNow(context.WithoutCancel(ctx), req)
}

// deleteNow runs the helper and keeps how it ended.
func (s *Space) deleteNow(ctx context.Context, req SpaceDeleteRequest) {
	cctx, cancel := context.WithTimeout(ctx, spaceDeleteTimeout)
	st, err := s.platform.remove(cctx, SpaceDeletePlan{SpaceDeleteRequest: req, StateDir: s.StateDir})
	cancel()
	now := s.now().UTC()
	if err != nil {
		st = SpaceRunStatus{ID: req.ID, State: RunFailed, Message: err.Error()}
	}
	st.ID, st.At, st.FinishedAt = req.ID, now, now
	s.mu.Lock()
	st.StartedAt = s.run.StartedAt
	s.setRunLocked(st)
	if s.scanID == "" {
		s.scanID = "after-" + req.ID
	}
	s.mu.Unlock()
	s.Log.Info("space: deletion ended", "id", req.ID, "state", st.State, "freed", st.Freed)
	s.changed()
	if s.RunEnded != nil {
		s.RunEnded()
	}
}

func (s *Space) setRunLocked(st SpaceRunStatus) {
	s.run = st
	if err := writeFileAtomic(filepath.Join(s.StateDir, spaceRunFile), mustJSON(st), 0o600); err != nil {
		s.Log.Error("space: cannot keep the deletion's state", "error", err)
	}
}

// loadRunLocked reads what an earlier agent left: a deletion still running
// then was cut short by the restart.
func (s *Space) loadRunLocked() {
	b, err := os.ReadFile(filepath.Join(s.StateDir, spaceRunFile))
	if err != nil {
		return
	}
	var st SpaceRunStatus
	if json.Unmarshal(b, &st) != nil {
		return
	}
	if !st.Finished() {
		now := s.now().UTC()
		st.State, st.At, st.FinishedAt = RunInterrupted, now, now
		st.Message = "the agent restarted during the deletion; scan again to see what is left"
		s.run = st
		_ = writeFileAtomic(filepath.Join(s.StateDir, spaceRunFile), mustJSON(st), 0o600)
		return
	}
	s.run = st
}
