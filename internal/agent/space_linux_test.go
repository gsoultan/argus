//go:build linux

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSpaceWalkCountsLikeDu(t *testing.T) {
	dir := t.TempDir()
	write := func(rel string, n int) string {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(strings.Repeat("x", n)), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	big := write("a/b/big.bin", 3<<20)
	write("a/small.txt", 10)
	write("c/app.log", 2<<20)
	// A second name for the same file is not a second copy of its space.
	if err := os.Link(big, filepath.Join(dir, "c", "again.bin")); err != nil {
		t.Fatal(err)
	}
	// A sparse file is counted by what it holds, not its length.
	sparse := filepath.Join(dir, "sparse.img")
	f, err := os.Create(sparse)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(1 << 30); err != nil {
		t.Fatal(err)
	}
	f.Close()
	// A symlink is never followed.
	if err := os.Symlink("/", filepath.Join(dir, "loop")); err != nil {
		t.Fatal(err)
	}

	w := spaceWalk{ctx: t.Context(), mounts: map[string]bool{}, swaps: map[string]bool{},
		inodes: map[[2]uint64]bool{}, largest: largestFiles{n: maxSpaceLargest}}
	got := w.walk(dir)
	if got.Counted < 5<<20 || got.Counted > 6<<20 {
		t.Fatalf("counted %d bytes, want about 5 MiB", got.Counted)
	}
	if got.Files != 5 {
		t.Errorf("counted %d files, want 5 (the hard link once, the symlink and the sparse file once each)", got.Files)
	}
	// Whichever name the walk met first stands for the file.
	if len(got.Largest) == 0 || (got.Largest[0].Path != big && got.Largest[0].Path != filepath.Join(dir, "c", "again.bin")) {
		t.Fatalf("largest %+v", got.Largest)
	}
	if got.Dirs[0].Path != dir || got.Dirs[0].Bytes != got.Counted {
		t.Fatalf("first folder %+v", got.Dirs[0])
	}
	var c *SpaceDir
	for i := range got.Dirs {
		if got.Dirs[i].Path == filepath.Join(dir, "c") {
			c = &got.Dirs[i]
		}
	}
	if c == nil || c.Bytes < 2<<20 || c.Items != 2 {
		t.Fatalf("folder c %+v", c)
	}
	for _, f := range got.Largest {
		if f.Path == filepath.Join(dir, "c", "app.log") && f.Kind != SpaceLog {
			t.Errorf("app.log's kind is %q", f.Kind)
		}
	}
}

func TestSpaceWalkStopsAtAMountPoint(t *testing.T) {
	dir := t.TempDir()
	inner := filepath.Join(dir, "data")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inner, "f"), make([]byte, 1<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	w := spaceWalk{ctx: t.Context(), mounts: map[string]bool{inner: true}, swaps: map[string]bool{},
		inodes: map[[2]uint64]bool{}, largest: largestFiles{n: maxSpaceLargest}}
	got := w.walk(dir)
	if got.Files != 0 || len(got.Skipped) != 1 || got.Skipped[0] != inner {
		t.Fatalf("walked into a mount point: %+v", got)
	}
}

func TestSwapFilesReadsOnlyFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "swaps"), []byte(
		"Filename\tType\tSize\tUsed\tPriority\n/swap.img                               file\t\t2097148\t0\t-2\n/dev/dm-1 partition 100 0 -3\n"),
		0o644); err != nil {
		t.Fatal(err)
	}
	got := swapFiles(dir)
	if !got["/swap.img"] || len(got) != 1 {
		t.Fatalf("got %v", got)
	}
}

// A deletion checks every file again just before it goes, and leaves alone,
// with why, each that is not the file the walk saw or not one to delete by
// hand. The list came from a walk, but the server may have moved on since.
func TestSpaceDeleterChecksEachFileAgain(t *testing.T) {
	root := t.TempDir()
	mk := func(p string, n int) SpaceFile {
		real := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(real), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(real, make([]byte, n), 0o644); err != nil {
			t.Fatal(err)
		}
		var st syscall.Stat_t
		if err := syscall.Lstat(real, &st); err != nil {
			t.Fatal(err)
		}
		return SpaceFile{Path: p, Bytes: int64(st.Blocks) * 512, Modified: time.Unix(int64(st.Mtim.Sec), int64(st.Mtim.Nsec)).UTC()}
	}
	old := mk("/home/deploy/backup.sql.gz", 1<<20)
	changed := mk("/home/deploy/grew.bin", 1<<20)
	if err := os.WriteFile(filepath.Join(root, changed.Path), make([]byte, 2<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	linked := mk("/home/deploy/linked.bin", 1<<20)
	if err := os.Link(filepath.Join(root, linked.Path), filepath.Join(root, "/home/deploy/linked-again.bin")); err != nil {
		t.Fatal(err)
	}
	// The real folder and a symlink to it: a path through the link is not
	// the path the walk saw, which never followed one.
	through := mk("/srv/real/x.bin", 1<<20)
	if err := os.Symlink(filepath.Join(root, "/srv/real"), filepath.Join(root, "/srv/link")); err != nil {
		t.Fatal(err)
	}
	through.Path = "/srv/link/x.bin"
	open := mk("/home/deploy/held.bin", 1<<20)
	logf := mk("/var/log/syslog.1", 1<<20)
	db := mk("/var/lib/postgresql/17/main/base/1/1", 1<<20)
	sys := mk("/usr/lib/libbig.so", 1<<20)
	gone := SpaceFile{Path: "/home/deploy/gone.bin", Bytes: 4096, Modified: time.Now()}

	d := spaceDeleter{root: root, swaps: map[string]bool{}, open: map[string]string{open.Path: "java (pid 41)"}}
	st := d.run([]SpaceFile{old, changed, linked, through, open, logf, db, sys, gone})
	if st.State != RunDone || len(st.Removed) != 1 || st.Removed[0].Path != old.Path || st.Freed != old.Bytes {
		t.Fatalf("status %+v", st)
	}
	if _, err := os.Stat(filepath.Join(root, old.Path)); !os.IsNotExist(err) {
		t.Fatal("the unchanged file is still there")
	}
	why := map[string]string{}
	for _, s := range st.Skipped {
		why[s.Path] = s.Why
	}
	for p, want := range map[string]string{
		changed.Path: "changed", linked.Path: "other names", through.Path: "symlink", open.Path: "java (pid 41)",
		logf.Path: "Logs tab", db.Path: "database", sys.Path: "system", gone.Path: "gone",
	} {
		if !strings.Contains(why[p], want) {
			t.Errorf("%s: left alone because %q, want it to say %q", p, why[p], want)
		}
		if p != gone.Path {
			if _, err := os.Lstat(filepath.Join(root, p)); err != nil && p != through.Path {
				t.Errorf("%s was deleted", p)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(root, "/srv/real/x.bin")); err != nil {
		t.Error("the file behind the symlinked folder was deleted")
	}
}

func TestSpaceDeleterSaysWhenNothingWent(t *testing.T) {
	d := spaceDeleter{root: t.TempDir(), swaps: map[string]bool{}}
	st := d.run([]SpaceFile{{Path: "/home/x/gone", Bytes: 1}})
	if st.State != RunFailed || len(st.Skipped) != 1 {
		t.Fatalf("status %+v", st)
	}
}

func TestOpenFilesFindsAHolder(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "held")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got := openFiles("/proc", []SpaceFile{{Path: f.Name()}})
	if !strings.Contains(got[f.Name()], "pid") {
		t.Fatalf("no holder found for a file this test holds open: %v", got)
	}
}
