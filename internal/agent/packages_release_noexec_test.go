package agent

import (
	"os"
	"strings"
	"testing"
)

// What do-release-upgrade printed on a server whose /tmp is mounted noexec,
// as the CIS benchmarks ask. It exits 0 after this, having changed nothing,
// and the run ended on "do-release-upgrade finished, but the server says it
// is on 22.04; look at /var/log/dist-upgrade/main.log", a log it never wrote.
const noexecOutput = `Checking for a new Ubuntu release
Get:1 Upgrade tool signature [833 B]
Get:2 Upgrade tool [1275 kB]
Fetched 1276 kB in 0s (0 B/s)
authenticate 'noble.tar.gz' against 'noble.tar.gz.gpg'
extracting 'noble.tar.gz'
Can not run the upgrade
This usually is caused by a system where /tmp is mounted noexec. Please remount without noexec and run the upgrade again.

`

func TestDistUpgradeRefusalIsQuoted(t *testing.T) {
	why := distUpgradeRefused([]byte(noexecOutput))
	if !strings.Contains(why, "/tmp is mounted noexec") {
		t.Fatalf("why = %q", why)
	}
	if distUpgradeRefused([]byte("Checking for a new Ubuntu release\nNo new release found.\n")) != "" {
		t.Fatal("an ordinary output read as a refusal")
	}
}

// On a server whose /tmp is noexec the upgrader runs from a directory under
// the agent's state directory instead; elsewhere TMPDIR is left alone.
func TestUpgraderTmpOnlyWhenTmpIsNoexec(t *testing.T) {
	state := t.TempDir()
	a := &PackageApplier{Plan: PackagePlan{StateDir: state}, lw: &runLog{limit: 1 << 16, flush: func(string) {}}}
	defer func(f func(string) bool) { mountedNoexec = f }(mountedNoexec)

	mountedNoexec = func(string) bool { return false }
	if dir := a.upgraderTmp(); dir != "" {
		t.Fatalf("TMPDIR moved although /tmp allows running programs: %s", dir)
	}

	tmp := os.TempDir()
	mountedNoexec = func(dir string) bool { return dir == tmp }
	dir := a.upgraderTmp()
	if dir == "" || !strings.HasPrefix(dir, state) {
		t.Fatalf("dir = %q, want one under %s", dir, state)
	}

	mountedNoexec = func(string) bool { return true }
	if dir := a.upgraderTmp(); dir != "" {
		t.Fatalf("a noexec state directory is no better: %s", dir)
	}
}

// From a real run on a server short of space in /var/cache/apt/archives: the
// lspci complaint came first and the reason read as an Nvidia problem.
func TestDistUpgradeFailureSkipsTheNvidiaProbe(t *testing.T) {
	log := []byte(`2026-12-08 18:05:41,120 ERROR NvidiaDetection returned a error: [Errno 2] No such file or directory: 'lspci'
2026-12-08 18:05:52,410 ERROR Not enough free space: ['/var/cache/apt/archives']
`)
	why, _ := distUpgradeFailure(log)
	if strings.Contains(why, "Nvidia") || !strings.Contains(why, "Not enough free space") {
		t.Fatalf("why = %q", why)
	}
}
