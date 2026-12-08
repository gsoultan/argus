//go:build linux

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/recorder"
)

// smallDisk mounts a tmpfs of size bytes, or skips where the test may not
// mount one (not root, or no mount namespace to spare).
func smallDisk(t *testing.T, size string) string {
	t.Helper()
	dir := t.TempDir()
	if err := syscall.Mount("tmpfs", dir, "tmpfs", 0, "size="+size); err != nil {
		t.Skipf("cannot mount a small tmpfs here: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Unmount(dir, syscall.MNT_DETACH) })
	return dir
}

// fill writes zeros into dir until the filesystem refuses more.
func fill(t *testing.T, dir string) {
	t.Helper()
	f, err := os.Create(filepath.Join(dir, "filler"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	buf := make([]byte, 4096)
	for {
		if _, err := f.Write(buf); err != nil {
			return
		}
	}
}

// A login on a full disk left an empty .cast behind every time the header
// would not fit: a recording no session report would ever name, one more per
// refused login.
func TestAFullDiskLeavesNoEmptyRecording(t *testing.T) {
	dir := smallDisk(t, "64k")
	fill(t, dir)
	c := NewCollector(dir, nil)
	_, err := c.open(SessionStart{Principal: "root", Hostname: "h", StartedAt: time.Now()})
	if err == nil {
		t.Fatal("opening a recording on a full disk should fail")
	}
	casts, _ := filepath.Glob(filepath.Join(dir, "*.cast"))
	if len(casts) != 0 {
		t.Fatalf("left behind: %v", casts)
	}
}

// A disk that filled part way through a session sealed a recording that then
// verified as TAMPERED: the head covered a record the disk refused, and part
// of that record was left on the end of the file. What was written must
// verify against the head that was sealed.
func TestADiskThatFillsMidSessionStillVerifies(t *testing.T) {
	dir := smallDisk(t, "256k")
	c := NewCollector(dir, nil)
	sess, err := c.open(SessionStart{Principal: "root", Hostname: "h", StartedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	chunk := strings.Repeat("x", 8000)
	var failed bool
	for i := 0; i < 100 && !failed; i++ {
		failed = c.writeFrame(sess, Frame{Type: "o", Data: chunk}) != nil
	}
	if !failed {
		t.Fatal("the disk never filled")
	}
	head, err := sess.rec.Close()
	if err != nil {
		t.Fatal(err)
	}
	_ = sess.file.Close()
	f, err := os.Open(sess.path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if v, err := recorder.Verify(f, head); err != nil || !v.OK {
		t.Fatalf("recording does not verify against its sealed head: %+v %v", v, err)
	}
}
