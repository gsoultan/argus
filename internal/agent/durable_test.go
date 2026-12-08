package agent

import (
	"os"
	"path/filepath"
	"testing"
)

// The state a run carries across a reboot, and the agent's credential, are
// written through WriteFileDurable. It must replace the file whole and leave
// no temporary file behind, on success and when the rename cannot happen.
func TestWriteFileDurableReplacesWhole(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "packages-run.json")
	if err := os.WriteFile(path, []byte("old contents that are longer"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileDurable(path, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "new" {
		t.Fatalf("got %q", b)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temporary file left behind: %v", err)
	}

	// A directory where the file should be: the rename fails, and the
	// temporary file is cleaned up rather than left for the next run.
	blocked := filepath.Join(dir, "blocked")
	if err := os.MkdirAll(filepath.Join(blocked, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileDurable(blocked, []byte("x"), 0o600); err == nil {
		t.Fatal("writing over a non-empty directory should fail")
	}
	if _, err := os.Stat(blocked + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temporary file left behind after a failed rename: %v", err)
	}
}
