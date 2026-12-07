package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const keydbUpdate = "Hit:1 http://archive.ubuntu.com/ubuntu resolute InRelease\n" +
	"Hit:2 http://security.ubuntu.com/ubuntu resolute-security InRelease\n" +
	"Ign:3 https://download.keydb.dev/keydb-ppa ./ InRelease\n" +
	"Err:3 https://download.keydb.dev/keydb-ppa ./ InRelease\n" +
	"  Could not connect to download.keydb.dev:443 (18.221.162.228), connection timed out\n" +
	"Reading package lists...\n" +
	"W: Failed to fetch https://download.keydb.dev/keydb-ppa/./InRelease  Could not connect to download.keydb.dev:443 (18.221.162.228), connection timed out\n" +
	"W: Some index files failed to download. They have been ignored, or old ones used instead.\n"

func unreachableSources(t *testing.T, files map[string]string) string {
	t.Helper()
	old := aptSourcesRoot
	aptSourcesRoot = t.TempDir()
	t.Cleanup(func() { aptSourcesRoot = old })
	if err := os.WriteFile(filepath.Join(aptSourcesRoot, "sources.list"), []byte("deb http://archive.ubuntu.com/ubuntu resolute main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return writeSources(t, files)
}

// One dead third-party source is a warning that names it; the rest of the
// refresh stands, so updates, installs and release upgrades go on.
func TestAnUnreachableThirdPartySourceIsAWarning(t *testing.T) {
	unreachableSources(t, map[string]string{"keydb.list": "deb https://download.keydb.dev/keydb-ppa ./ main\n"})
	err := aptFetchFailed([]byte(keydbUpdate))
	var ue *unreachableError
	if !errors.As(err, &ue) || len(ue.sources) != 1 {
		t.Fatalf("err = %v", err)
	}
	s := ue.sources[0]
	if s.Host != "download.keydb.dev" || s.File != "sources.list.d/keydb.list" || !s.Movable ||
		!strings.Contains(s.Why, "connection timed out") {
		t.Fatalf("source = %+v", s)
	}
	if !strings.Contains(err.Error(), "could not reach download.keydb.dev; the other sources were refreshed") {
		t.Errorf("err = %v", err)
	}
}

func TestTheSystemsOwnArchiveFailingIsStillAnError(t *testing.T) {
	unreachableSources(t, nil)
	out := "Hit:1 https://download.keydb.dev/keydb-ppa ./ InRelease\n" +
		"W: Failed to fetch http://archive.ubuntu.com/ubuntu/dists/resolute-updates/InRelease  Could not resolve 'archive.ubuntu.com'\n"
	var ue *unreachableError
	if err := aptFetchFailed([]byte(out)); err == nil || errors.As(err, &ue) {
		t.Fatalf("err = %v", err)
	}
}

func TestAnUnreachableSourceIsOnlyOfferedAloneInItsFile(t *testing.T) {
	unreachableSources(t, map[string]string{
		"mixed.list":  "deb https://download.keydb.dev/keydb-ppa ./ main\ndeb https://packages.redis.io/deb resolute main\n",
		"off.sources": "Types: deb\nURIs: https://download.keydb.dev/keydb-ppa\nSuites: ./\nEnabled: no\n",
	})
	us := aptUnreachable([]byte(keydbUpdate))
	if len(us) != 1 || us[0].Movable || !strings.Contains(us[0].WhyNot, "packages.redis.io too") {
		t.Fatalf("sources = %+v", us)
	}
}

func TestTheCheckGoesOnPastAnUnreachableSource(t *testing.T) {
	unreachableSources(t, map[string]string{"keydb.list": "deb https://download.keydb.dev/keydb-ppa ./ main\n"})
	r := (&scriptedRun{}).on("apt-get -o DPkg::Lock::Timeout=120 -q update", keydbUpdate, 0)
	c := PackageChecker{Run: r.run, Look: aptLook}
	rep, err := c.Check(context.Background())
	if err != nil {
		t.Fatalf("check failed: %v", err)
	}
	if rep.AptSources == nil || len(rep.AptSources.Unreachable) != 1 || rep.AptSources.Fingerprint == "" {
		t.Fatalf("apt sources = %+v", rep.AptSources)
	}
}

func TestApplyAptSourcesFixTurnsOffAnUnreachableSource(t *testing.T) {
	newReleaseHost(t, resoluteOS)
	dir := writeSources(t, map[string]string{"keydb.list": "deb https://download.keydb.dev/keydb-ppa ./ main\n"})
	sr := &scriptRun{on: map[string]func(io.Writer, []string) int{
		"apt-get -o DPkg::Lock::Timeout=120 -q update": func(w io.Writer, _ []string) int {
			if _, err := os.Stat(filepath.Join(dir, "keydb.list")); err == nil {
				fmt.Fprint(w, keydbUpdate)
			} else {
				fmt.Fprint(w, "Hit:1 http://archive.ubuntu.com/ubuntu resolute InRelease\n")
			}
			return 0
		},
	}}
	a := aptFixApplier(t, sr, "")
	f := aptSourcesFix(osRelease(), true, aptUnreachable([]byte(keydbUpdate)), nil, nil)
	a.Plan.Expect = f.Fingerprint
	st := a.Apply(context.Background())
	if st.State != RunDone || !strings.Contains(st.Message, "download.keydb.dev") {
		t.Fatalf("run = %+v", st)
	}
	if _, err := os.Stat(filepath.Join(dir, "keydb.list")); !os.IsNotExist(err) {
		t.Error("keydb.list still read by apt")
	}
	if m, _ := filepath.Glob(filepath.Join(aptBackupDir, "*", "keydb.list")); len(m) != 1 {
		t.Errorf("no copy kept: %v", m)
	}
}
