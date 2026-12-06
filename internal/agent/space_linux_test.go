//go:build linux

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
