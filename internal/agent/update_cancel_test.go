package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

/*
Taking an update back, and the full disk that made it impossible.

An update that cannot record where it has got to went on without the agent
knowing: the agent the helper started read the last state that had been
written, began the same update over again, and no cancel from the console
could reach it, because nothing in this process was running it.
*/

// An update left downloading or waiting by an agent that has since
// restarted is still taken back. It used to stay "waiting" for good: a cancel
// only stopped an update this process was running, and none was.
func TestAnUpdateLeftByAnEarlierAgentCanBeTakenBack(t *testing.T) {
	for _, state := range []string{UpdateDownloading, UpdateWaiting} {
		t.Run(state, func(t *testing.T) {
			var busy atomic.Int64
			plat := &fakeUpdates{}
			u := testUpdater(t, plat, &busy)
			left := UpdateStatus{ID: "r1", From: "1.0.0", Target: "1.1.0", State: state,
				Sessions: 2, Message: "waiting for 2 open session(s) to end", At: time.Now().UTC()}
			if err := WriteUpdateStatus(u.StateDir, left); err != nil {
				t.Fatal(err)
			}

			u.Handle(context.Background(), nil)
			s := u.Status()
			if s.State != UpdateCancelled || s.ID != "r1" || s.Sessions != 0 {
				t.Fatalf("status = %+v, want r1 cancelled", s)
			}
			if f, _ := ReadUpdateStatus(u.StateDir); f.State != UpdateCancelled {
				t.Errorf("update.json still says %s", f.State)
			}
			if plat.count() != 0 {
				t.Error("a cancelled update restarted the agent")
			}
		})
	}
}

// Once the restart has begun, a cancel changes nothing: half an install is
// worse than either end.
func TestARestartUnderWayIsNotTakenBack(t *testing.T) {
	var busy atomic.Int64
	u := testUpdater(t, &fakeUpdates{}, &busy)
	under := UpdateStatus{ID: "r1", From: "1.0.0", Target: "1.1.0", State: UpdateRestarting,
		Message: "installing 1.1.0", At: time.Now().UTC()}
	if err := WriteUpdateStatus(u.StateDir, under); err != nil {
		t.Fatal(err)
	}
	u.Handle(context.Background(), nil)
	if s := u.Status(); s.State != UpdateRestarting {
		t.Errorf("status = %+v, want it still restarting", s)
	}
}

// While the helper works, the agent takes from update.json only what the
// helper wrote for this update. A file a full disk kept from being replaced
// -- the wait before, or another update's outcome -- used to be read back as
// the update's state, which showed the console an update that had not begun
// restarting (and so a Cancel that could not work), or one already finished.
func TestAStaleUpdateFileIsNotTakenForTheHelpersWord(t *testing.T) {
	for name, file := range map[string]UpdateStatus{
		"the wait before": {ID: "r2", Target: "1.1.0", State: UpdateWaiting, Sessions: 1},
		"another update":  {ID: "r1", Target: "0.9.0", State: UpdateDone, Message: "updated"},
	} {
		t.Run(name, func(t *testing.T) {
			var busy atomic.Int64
			u := testUpdater(t, &fakeUpdates{}, &busy)
			file.At = time.Now().UTC()
			if err := WriteUpdateStatus(u.StateDir, file); err != nil {
				t.Fatal(err)
			}
			u.loaded = true
			u.status = UpdateStatus{ID: "r2", From: "1.0.0", Target: "1.1.0", State: UpdateRestarting,
				Message: "restarting on 1.1.0", At: time.Now().UTC()}
			if s := u.Status(); s.ID != "r2" || s.State != UpdateRestarting {
				t.Errorf("status = %+v, want r2 still restarting", s)
			}
		})
	}

	// What the helper writes for this update is still taken.
	var busy atomic.Int64
	u := testUpdater(t, &fakeUpdates{}, &busy)
	u.loaded = true
	u.status = UpdateStatus{ID: "r2", State: UpdateRestarting, At: time.Now().UTC()}
	if err := WriteUpdateStatus(u.StateDir, UpdateStatus{ID: "r2", State: UpdateDone,
		Message: "updated from 1.0.0 to 1.1.0", At: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if s := u.Status(); s.State != UpdateDone {
		t.Errorf("the helper's outcome was not taken: %+v", s)
	}
}

// An update whose start cannot be recorded does not start. The helper could
// not have said how it went, and the agent it restarted would have read the
// wait before as the update's state and run the same update again.
func TestAnUpdateThatCannotBeRecordedDoesNotRestartAnything(t *testing.T) {
	srv := releases(t, map[string]string{
		"v1.1.0/argus-agent_1.1.0_linux_amd64.deb": "new package",
		"v1.0.0/argus-agent_1.0.0_linux_amd64.deb": "old package",
	}, false)
	var busy atomic.Int64
	plat := &fakeUpdates{}
	u := testUpdater(t, plat, &busy)
	var held atomic.Bool
	u.Hold = func(on bool) { held.Store(on) }
	// update.json cannot be replaced: what a full disk does to every write.
	blocked := filepath.Join(u.StateDir, updateStateFile)
	if err := os.MkdirAll(filepath.Join(blocked, "x"), 0o700); err != nil {
		t.Fatal(err)
	}

	u.Handle(context.Background(), &UpdateRequest{ID: "r1", Version: "1.1.0", URL: srv.URL})
	s := waitState(t, u, UpdateFailed)
	if plat.count() != 0 {
		t.Fatal("the helper was started for an update that could not be recorded")
	}
	if !strings.Contains(s.Message, "could not record that the update was starting") ||
		!strings.Contains(s.Message, "nothing was changed") || !s.Retry {
		t.Errorf("status = %+v", s)
	}
	if held.Load() {
		t.Error("new sessions were left held")
	}
	if _, err := os.Stat(u.Marker); err == nil {
		t.Error("the restart marker was left for logins to wait on")
	}
}

// An update the disk has no room for says so before it downloads anything,
// and is one to ask again once there is room rather than held back.
func TestAnUpdateWithNoRoomSaysSoBeforeDownloading(t *testing.T) {
	srv := releases(t, map[string]string{"v1.1.0/argus-agent_1.1.0_linux_amd64.deb": "new"}, false)
	old := diskSpace
	diskSpace = func(string) (int64, int64) { return 3 << 20, 40 << 30 }
	t.Cleanup(func() { diskSpace = old })
	var busy atomic.Int64
	plat := &fakeUpdates{}
	u := testUpdater(t, plat, &busy)

	u.Handle(context.Background(), &UpdateRequest{ID: "r1", Version: "1.1.0", URL: srv.URL})
	s := waitState(t, u, UpdateFailed)
	if !strings.Contains(s.Message, "has 3.0 MB free") || !strings.Contains(s.Message, "nothing was changed") ||
		!s.Retry {
		t.Errorf("status = %+v", s)
	}
	if _, err := os.Stat(filepath.Join(u.StateDir, updateDir, "argus-agent_1.1.0_linux_amd64.deb")); err == nil {
		t.Error("the package was downloaded onto a disk with no room for it")
	}
	if plat.count() != 0 {
		t.Error("the helper was started")
	}

	// A disk that cannot be measured is not taken for a full one.
	diskSpace = func(string) (int64, int64) { return 0, 0 }
	u.Handle(context.Background(), &UpdateRequest{ID: "r2", Version: "1.1.0", URL: srv.URL})
	waitState(t, u, UpdateRestarting)
	// The run writes its plan into the state directory after it says
	// restarting. Returning before the helper is launched left that write
	// racing t.TempDir's cleanup, which on Windows failed the test with
	// "The directory is not empty".
	waitLaunched(t, plat, 1)
}
