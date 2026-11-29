//go:build linux

package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A removal deletes cloudflared's program, but the service someone made for
// it by hand (cloudflared service install) is not the package's, so its
// scripts never stop it: the old process keeps running the deleted program.
func TestProcRunningFromFindsDeletedPrograms(t *testing.T) {
	proc := t.TempDir()
	bin := filepath.Join(t.TempDir(), "cloudflared")
	kept := filepath.Join(t.TempDir(), "nginx")
	if err := os.WriteFile(kept, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	mk := func(pid, exe, cgroup string) {
		dir := filepath.Join(proc, pid)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(exe, filepath.Join(dir, "exe")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cgroup"), []byte(cgroup), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mk("812", bin+" (deleted)", "0::/system.slice/cloudflared.service\n")
	mk("900", bin+" (deleted)", "0::/user.slice/user-1000.slice/session-3.scope\n")
	mk("901", "/usr/bin/other (deleted)", "0::/system.slice/other.service\n") // not the removed package's
	mk("902", kept+" (deleted)", "0::/system.slice/nginx.service\n")          // reinstalled since
	mk("903", "/usr/bin/bash", "0::/system.slice/ssh.service\n")

	got := procRunningFrom(proc)(map[string]bool{bin: true, kept: true, "/usr/bin/other-not": true})
	if len(got) != 2 || got[0].PID != 812 || got[0].Unit != "cloudflared.service" || got[0].Path != bin ||
		got[1].PID != 900 || got[1].Unit != "" {
		t.Fatalf("leftovers = %+v", got)
	}
}

func TestStopLeftoversStopsTheServiceAndSaysWhatElseRuns(t *testing.T) {
	old := runningFrom
	t.Cleanup(func() { runningFrom = old })
	var asked map[string]bool
	runningFrom = func(files map[string]bool) []leftoverProc {
		asked = files
		return []leftoverProc{
			{PID: 812, Path: "/usr/bin/cloudflared", Unit: "cloudflared.service"},
			{PID: 813, Path: "/usr/bin/cloudflared", Unit: "cloudflared.service"},
			{PID: 900, Path: "/usr/bin/cloudflared"},
			{PID: 901, Path: "/usr/bin/argus-agent-old", Unit: "argus-agent.service"},
		}
	}
	r := (&scriptedRun{}).on("dpkg -L -- cloudflared", "/.\n/usr\n/usr/bin\n/usr/bin/cloudflared\n", 0)
	a := softwareApplier(t, r, PackageRunRequest{Mode: PackagesRemove})
	a.lw = &runLog{limit: 1 << 16, flush: func(string) {}}

	files := ownedFiles(context.Background(), r.run, aptManager{}, []string{"cloudflared"})
	stopped := a.stopLeftovers(context.Background(), files)
	if !asked["/usr/bin/cloudflared"] || asked["/usr"] != true {
		t.Fatalf("files = %v", asked)
	}
	if len(stopped) != 1 || stopped[0] != "cloudflared.service" {
		t.Fatalf("stopped = %v", stopped)
	}
	if !r.ran("systemctl disable --now cloudflared.service") || r.ran("systemctl disable --now argus-agent") {
		t.Fatalf("ran %v", r.calls)
	}
	log := string(a.lw.buf)
	for _, want := range []string{"stopped cloudflared.service, which still ran the removed /usr/bin/cloudflared",
		"cloudflared (pid 900) still runs the removed /usr/bin/cloudflared", "argus-agent.service still runs"} {
		if !strings.Contains(log, want) {
			t.Errorf("log lacks %q:\n%s", want, log)
		}
	}
}

func TestStopLeftoversWithNothingRemovedDoesNothing(t *testing.T) {
	old := runningFrom
	t.Cleanup(func() { runningFrom = old })
	runningFrom = func(map[string]bool) []leftoverProc { t.Fatal("asked without files"); return nil }
	a := softwareApplier(t, &scriptedRun{}, PackageRunRequest{Mode: PackagesRemove})
	if got := a.stopLeftovers(context.Background(), nil); got != nil {
		t.Fatalf("stopped %v", got)
	}
}
