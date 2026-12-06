package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"
)

func TestSpaceDirsListsWhatHoldsTheSpaceParentsFirst(t *testing.T) {
	root := &spaceNode{name: "/", bytes: 1000 << 20, items: 3, children: []*spaceNode{
		{name: "var", bytes: 700 << 20, items: 2, children: []*spaceNode{
			{name: "lib", bytes: 600 << 20, items: 1, children: []*spaceNode{
				{name: "docker", bytes: 600 << 20},
			}},
			// Under the threshold (a 500th of the root, but at least a MiB):
			// told as part of /var's remainder, not a line of its own.
			{name: "tiny", bytes: 512 << 10},
		}},
		{name: "home", bytes: 299 << 20},
		{name: "empty"},
	}}
	got := spaceDirs(root, "/", nil)
	want := []string{"/", "/var", "/home", "/var/lib", "/var/lib/docker"}
	if len(got) != len(want) {
		t.Fatalf("got %d folders, want %d: %+v", len(got), len(want), got)
	}
	for i, p := range want {
		if got[i].Path != p {
			t.Errorf("folder %d is %s, want %s", i, got[i].Path, p)
		}
	}
	if got[4].Kind != SpaceContainer {
		t.Errorf("docker's kind is %q", got[4].Kind)
	}
}

func TestSpaceDirsIsBoundedUnderOneParent(t *testing.T) {
	root := &spaceNode{name: "/", bytes: 0}
	for i := range 100 {
		root.children = append(root.children, &spaceNode{name: fmt.Sprintf("d%03d", i), bytes: 10 << 20})
		root.bytes += 10 << 20
	}
	if got := spaceDirs(root, "/", nil); len(got) != 1+maxSpaceChildren {
		t.Fatalf("listed %d folders under one parent, want %d", len(got)-1, maxSpaceChildren)
	}
}

func TestLargestFilesKeepsTheLargestInOrder(t *testing.T) {
	l := largestFiles{n: 3}
	for _, b := range []int64{5, 1, 9, 7, 3, 9} {
		l.offer(SpaceFile{Bytes: b})
	}
	if len(l.files) != 3 || l.files[0].Bytes != 9 || l.files[1].Bytes != 9 || l.files[2].Bytes != 7 {
		t.Fatalf("kept %+v", l.files)
	}
}

func TestSpaceKind(t *testing.T) {
	swaps := map[string]bool{"/swap.img": true}
	for _, c := range []struct {
		path string
		dir  bool
		want string
	}{
		{"/swap.img", false, SpaceSwap},
		{"/var/log/nginx/access.log", false, SpaceLog},
		{"/srv/app/logs/app.log.3.gz", false, SpaceLog},
		{"/var/lib/docker/overlay2/x/diff/app.tar", false, SpaceContainer},
		{"/var/lib/postgresql/17/main/base/1/2619", false, SpaceDatabase},
		{"/var/lib/postgresql", true, SpaceDatabase},
		// A prefix is a folder, not the start of a name.
		{"/var/lib/postgresql-old", true, ""},
		{"/home/deploy/app/core.48211", false, SpaceDump},
		{"/home/deploy/backup-2026-11-02.sql.gz", false, SpaceArchive},
		{"/home/deploy/.local/share/Trash/files/x", false, SpaceTrash},
		{"/var/cache/apt/archives/x.deb", false, SpacePackages},
		{"/home/deploy/notes.txt", false, ""},
		{"/home/deploy/core-utils", true, ""},
	} {
		if got := spaceKind(c.path, c.dir, swaps); got != c.want {
			t.Errorf("spaceKind(%s) = %q, want %q", c.path, got, c.want)
		}
	}
}

func TestSpaceReportBounded(t *testing.T) {
	r := SpaceReport{}
	for range maxSpaceFS + 2 {
		f := SpaceFS{}
		for range maxSpaceDirsFS + 10 {
			f.Dirs = append(f.Dirs, SpaceDir{})
		}
		r.Filesystems = append(r.Filesystems, f)
	}
	r.bounded()
	total := 0
	for _, f := range r.Filesystems {
		if len(f.Dirs) > maxSpaceDirsFS {
			t.Fatalf("a filesystem kept %d folders", len(f.Dirs))
		}
		if f.Largest == nil {
			t.Fatal("largest must be a list, never null")
		}
		total += len(f.Dirs)
	}
	if len(r.Filesystems) != maxSpaceFS || total > maxSpaceDirsTotal {
		t.Fatalf("kept %d filesystems and %d folders", len(r.Filesystems), total)
	}
}

type fakeSpace struct {
	reason  string
	scans   int
	err     error
	removed []SpaceFile
}

func (f *fakeSpace) supported() string { return f.reason }
func (f *fakeSpace) scan(context.Context, SpaceScanRequest) (SpaceReport, error) {
	f.scans++
	if f.err != nil {
		return SpaceReport{}, f.err
	}
	return SpaceReport{ScannedAt: time.Now().UTC(), Filesystems: []SpaceFS{{Mount: "/"}}}, nil
}

func (f *fakeSpace) remove(_ context.Context, plan SpaceDeletePlan) (SpaceRunStatus, error) {
	f.removed = append(f.removed, plan.Files...)
	var freed int64
	for _, x := range plan.Files {
		freed += x.Bytes
	}
	return SpaceRunStatus{State: RunDone, Freed: freed}, nil
}

func newTestSpace(t *testing.T, p *fakeSpace) *Space {
	return &Space{StateDir: t.TempDir(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)), platform: p, now: time.Now}
}

// A control plane older than this, or one that says nothing, must not set
// a walk of every disk going.
func TestSpaceDoesNotWalkUntilAsked(t *testing.T) {
	p := &fakeSpace{}
	s := newTestSpace(t, p)
	s.maybeScan(t.Context())
	s.Handle(t.Context(), nil)
	s.maybeScan(t.Context())
	if p.scans != 0 {
		t.Fatalf("walked %d times without being asked", p.scans)
	}
	s.Handle(t.Context(), &SpaceOrders{Scan: true})
	s.maybeScan(t.Context())
	s.maybeScan(t.Context())
	if p.scans != 1 {
		t.Fatalf("walked %d times, want once a day", p.scans)
	}
}

func TestSpaceAnswersAScanAskedForOnce(t *testing.T) {
	p := &fakeSpace{}
	s := newTestSpace(t, p)
	s.Handle(t.Context(), &SpaceOrders{Scan: false, ScanID: "scan-0001"})
	s.maybeScan(t.Context())
	b := s.Beat()
	if p.scans != 1 || b.ScanID != "scan-0001" || b.Report == nil {
		t.Fatalf("scans %d, beat %+v", p.scans, b)
	}
	s.Delivered(b)
	// The control plane repeats the id until it hears the answer; one it
	// has answered is not walked again.
	s.Handle(t.Context(), &SpaceOrders{ScanID: "scan-0001"})
	s.maybeScan(t.Context())
	if b := s.Beat(); p.scans != 1 || b.ScanID != "" || b.Report != nil {
		t.Fatalf("scans %d, beat %+v", p.scans, b)
	}
}

func TestSpaceKeepsTheLastReportWhenAWalkFails(t *testing.T) {
	p := &fakeSpace{}
	s := newTestSpace(t, p)
	s.Handle(t.Context(), &SpaceOrders{ScanID: "scan-0001"})
	s.maybeScan(t.Context())
	p.err = errors.New("boom")
	s.Handle(t.Context(), &SpaceOrders{ScanID: "scan-0002"})
	s.maybeScan(t.Context())
	b := s.Beat()
	if b.Report == nil || b.Report.Error != "boom" || len(b.Report.Filesystems) != 1 {
		t.Fatalf("report %+v", b.Report)
	}
}

func TestSpaceSaysWhyItCannot(t *testing.T) {
	p := &fakeSpace{reason: "not here"}
	s := newTestSpace(t, p)
	s.Handle(t.Context(), &SpaceOrders{Scan: true, ScanID: "scan-0001"})
	s.maybeScan(t.Context())
	b := s.Beat()
	if b.Supported || b.Reason != "not here" || p.scans != 0 || b.ScanID != "scan-0001" {
		t.Fatalf("beat %+v, scans %d", b, p.scans)
	}
}

func TestSpaceDeletesOnceAndReportsUntilHeard(t *testing.T) {
	p := &fakeSpace{}
	s := newTestSpace(t, p)
	ended := make(chan struct{}, 1)
	s.RunEnded = func() { ended <- struct{}{} }
	req := &SpaceDeleteRequest{ID: "run-00000001", Files: []SpaceFile{{Path: "/home/x/a.bin", Bytes: 10}}}
	s.Handle(t.Context(), &SpaceOrders{Run: req})
	<-ended
	// The control plane repeats the run until it hears how it ended.
	s.Handle(t.Context(), &SpaceOrders{Run: req})
	b := s.Beat()
	if len(p.removed) != 1 || b.Run == nil || b.Run.State != RunDone || b.Run.Freed != 10 {
		t.Fatalf("removed %d, beat %+v", len(p.removed), b.Run)
	}
}

func TestSpaceRefusesAMalformedDeletion(t *testing.T) {
	p := &fakeSpace{}
	s := newTestSpace(t, p)
	s.Handle(t.Context(), &SpaceOrders{Run: &SpaceDeleteRequest{ID: "run-00000001", Files: []SpaceFile{{Path: "/home/../etc/x"}}}})
	if b := s.Beat(); b.Run == nil || b.Run.State != RunFailed || len(p.removed) != 0 {
		t.Fatalf("beat %+v", b.Run)
	}
}

// A deletion the agent restarted during is not left running for ever.
func TestSpaceCallsADeletionCutShortInterrupted(t *testing.T) {
	p := &fakeSpace{}
	s := newTestSpace(t, p)
	s.mu.Lock()
	s.setRunLocked(SpaceRunStatus{ID: "run-00000001", State: RunRunning})
	s.mu.Unlock()
	again := newTestSpace(t, p)
	again.StateDir = s.StateDir
	if b := again.Beat(); b.Run == nil || b.Run.State != RunInterrupted {
		t.Fatalf("beat %+v", b.Run)
	}
}
