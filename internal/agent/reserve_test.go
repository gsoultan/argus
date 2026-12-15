package agent

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

// A server whose disk filled was out of reach: every login's recording,
// the agent's record of its orders and a cleanup's plan need a little room.
// The reserve is given back when the disk fills, and taken again only once
// there is plenty.
func TestReserveIsGivenBackWhenTheDiskFills(t *testing.T) {
	dir := t.TempDir()
	free := int64(10 << 30)
	r := &Reserve{StateDir: dir, Log: slog.Default(),
		free: func(string) (int64, error) { return free, nil },
		fill: func(path string, size int64) error { return os.WriteFile(path, make([]byte, size), 0o600) }}
	path := filepath.Join(dir, ReserveFile)

	r.Check()
	if fi, err := os.Stat(path); err != nil || fi.Size() != ReserveBytes {
		t.Fatalf("no reserve with room to spare: %v", err)
	}
	free = reserveLow - 1
	r.Check()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("the reserve was kept on a full disk")
	}
	if !r.Released() {
		t.Error("does not say it gave the reserve back")
	}
	// Some room, but not plenty: not taken again, or a disk near full
	// would fill again at once.
	free = 200 << 20
	r.Check()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("taken again with little room")
	}
	free = reserveHigh + ReserveBytes
	r.Check()
	if _, err := os.Stat(path); err != nil || r.Released() {
		t.Fatalf("not taken again with plenty of room: %v", err)
	}
}

// The real fill holds the blocks: a sparse file would hold nothing back.
func TestPreallocateHoldsTheSpace(t *testing.T) {
	path := filepath.Join(t.TempDir(), ReserveFile)
	if err := preallocate(path, 4<<20); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Size() != 4<<20 {
		t.Fatalf("size = %v, %v", fi, err)
	}
	if free, err := statFree(filepath.Dir(path)); err != nil || free <= 0 {
		t.Errorf("free = %d, %v", free, err)
	}
}
