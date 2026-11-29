package control

import (
	"strings"
	"testing"
)

// An upload that would leave the control plane's disk below the reserve is
// stopped, with where and why.
func TestSpoolRoom(t *testing.T) {
	dir := t.TempDir()
	if _, _, ok := statfs(dir); !ok {
		t.Skip("no statfs here")
	}
	err := spoolRoom(dir, 1<<62)
	if err == nil || !strings.Contains(err.Error(), dir) || !strings.Contains(err.Error(), "filled up") {
		t.Fatalf("an upload bigger than the disk: %v", err)
	}
}
