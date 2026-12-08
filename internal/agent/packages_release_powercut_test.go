package agent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// Pulling the plug while do-release-upgrade was unpacking perl-base left a
// server that already read as 24.04 -- base-files is among the first packages
// an upgrade unpacks -- with hundreds of packages on 22.04 and sshd failing to
// start. The agent that came back reported "upgraded from Ubuntu 22.04.5 LTS
// to Ubuntu 24.04.5 LTS, and the server rebooted into it". Across a reboot, a
// new os-release counts only when the upgrade tool said it had finished.
func TestPowerCutMidReleaseUpgradeIsNotDone(t *testing.T) {
	for _, c := range []struct {
		name     string
		toolDone bool
		want     string
	}{
		{"cut part way", false, RunInterrupted},
		{"tool finished, helper cut before rebooting", true, RunDone},
	} {
		t.Run(c.name, func(t *testing.T) {
			newReleaseHost(t, noble)
			old := releaseUpgraderAlive
			releaseUpgraderAlive = func() string { return "" }
			t.Cleanup(func() { releaseUpgraderAlive = old })
			fp := &finishingPlatform{fakePlatform: &fakePlatform{boot: "b2"}}
			p, clock := daemon(t, fp.fakePlatform)
			p.platform = fp
			const id = "cdcdcdcd-1"
			if c.toolDone {
				markReleaseToolDone(p.StateDir, id)
			}
			_ = writeFileAtomic(filepath.Join(p.StateDir, packagesRunFile), mustJSON(PackageRunStatus{ID: id,
				State: RunRunning, Step: "upgrade", Unit: "u", BootID: "b1", StartedAt: clock.Add(-3600e9),
				Release: &ReleaseChange{From: "22.04", FromName: "Ubuntu 22.04.5 LTS", To: "24.04",
					ToName: "Ubuntu 24.04.5 LTS", Tool: releaseToolUbuntu}}), 0o600)
			p.tick(context.Background())
			st := p.Beat().Run
			if st == nil || st.State != c.want {
				t.Fatalf("run = %+v", st)
			}
			if c.want == RunInterrupted && (!strings.Contains(st.Message, "part way between releases") || fp.repairs != 1) {
				t.Fatalf("a server part way between releases must say so and be repaired: %+v (repairs %d)", st, fp.repairs)
			}
		})
	}
}

// The marker names one run: a stale one from an earlier upgrade does not
// vouch for this one.
func TestReleaseToolDoneNamesItsRun(t *testing.T) {
	dir := t.TempDir()
	markReleaseToolDone(dir, "run-a-0001")
	if !releaseToolDone(dir, "run-a-0001") || releaseToolDone(dir, "run-b-0002") {
		t.Fatal("the marker must vouch for its own run only")
	}
}
