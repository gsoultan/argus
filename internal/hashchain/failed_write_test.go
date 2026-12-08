package hashchain

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// fullDisk accepts writes until room runs out, then writes what fits and
// fails, as a file does when its filesystem fills up.
type fullDisk struct {
	buf  bytes.Buffer
	room int
}

func (d *fullDisk) Write(p []byte) (int, error) {
	if len(p) <= d.room {
		d.room -= len(p)
		return d.buf.Write(p)
	}
	n := d.room
	d.buf.Write(p[:n])
	d.room = 0
	return n, errors.New("no space left on device")
}

// headOf recomputes a chain head from newline-delimited records, the way a
// verifier does.
func headOf(t *testing.T, data []byte) string {
	t.Helper()
	head := Genesis
	for _, line := range bytes.Split(bytes.TrimSuffix(data, []byte("\n")), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		head = Next(head, line)
	}
	return head
}

// A disk that filled up part way through a session left the recording
// verifying as TAMPERED: Emit advanced the head before the write, so the
// sealed head covered a record that never reached the disk.
func TestAFailedWriteDoesNotAdvanceTheHead(t *testing.T) {
	d := &fullDisk{room: 10}
	c := New(d)
	if err := c.Emit([]byte("first")); err != nil {
		t.Fatal(err)
	}
	before := c.Head()
	if err := c.Emit([]byte("this one does not fit")); err == nil {
		t.Fatal("the write should have failed")
	}
	if got := c.Head(); got != before {
		t.Fatalf("head moved past a record that was not written: %s, want %s", got, before)
	}
	if lines, _ := c.Stats(); lines != 1 {
		t.Fatalf("lines = %d, want 1", lines)
	}
}

// The same on a real file: a write that only partly landed was left on disk
// after the sealed head, so the file no longer matched it. The partial record
// is cut off again, and the file verifies against the sealed head.
func TestAPartialWriteIsCutOffTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.cast")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := &limitedFile{File: f, room: 30}
	c := New(w)
	if err := c.Emit([]byte(`{"version":2}`)); err != nil {
		t.Fatal(err)
	}
	if err := c.Emit([]byte(`[0.1,"o","more than fits in the room left"]`)); err == nil {
		t.Fatal("the write should have failed")
	}
	head, _ := c.Close()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := headOf(t, data); got != head {
		t.Fatalf("file does not verify against the sealed head:\n%q", data)
	}
}

// limitedFile is an *os.File on a filesystem with room bytes free.
type limitedFile struct {
	*os.File
	room int
}

func (l *limitedFile) Write(p []byte) (int, error) {
	if len(p) <= l.room {
		l.room -= len(p)
		return l.File.Write(p)
	}
	n, _ := l.File.Write(p[:l.room])
	l.room = 0
	return n, errors.New("no space left on device")
}

var _ io.Writer = (*limitedFile)(nil)
