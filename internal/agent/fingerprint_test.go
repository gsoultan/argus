package agent

import (
	"os"
	"path/filepath"
	"testing"
)

// A clone keeps /etc/machine-id, so the hardware's UUID has to count too, and
// a reset machine-id has to count on hardware that reports no UUID.
func TestTheFingerprintChangesWithEitherIdentity(t *testing.T) {
	dir := t.TempDir()
	file := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	id, uuid := file("id", "aaaa\n"), file("uuid", "1111\n")
	orig := fingerprint(id, uuid)
	if orig == "" || orig != fingerprint(id, uuid) {
		t.Fatalf("not stable: %q", orig)
	}
	if fingerprint(id, file("uuid2", "2222")) == orig {
		t.Error("a clone on other hardware has the original's fingerprint")
	}
	if fingerprint(file("id2", "bbbb"), uuid) == orig {
		t.Error("a reset machine-id has the old fingerprint")
	}
	missing := filepath.Join(dir, "none")
	if got := fingerprint(missing, missing); got != "" {
		t.Errorf("nothing readable = %q, want none", got)
	}
}
