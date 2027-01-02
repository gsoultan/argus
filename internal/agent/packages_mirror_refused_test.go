package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The server of 2027-01-02: apt-get update read id.archive.ubuntu.com
// fine, then do-release-upgrade got 403 Forbidden for one package of the
// new release, tried three times and gave up before changing anything.
// The tail of its main.log, as the upgrader wrote it.
const mainLogMirror403 = `2027-01-02 13:56:09,695 DEBUG toremove: '[]'
2027-01-02 13:56:09,695 DEBUG inhibit screensaver
2027-01-02 14:02:35,941 ERROR IOError in cache.commit(): 'Failed to fetch http://id.archive.ubuntu.com/ubuntu/pool/main/g/gpgmepp/libgpgmepp7_2.0.0-2_amd64.deb 403  Forbidden [IP: 202.79.180.254 80]
'. Retrying (currentTry: 0)
2027-01-02 14:02:36,644 ERROR IOError in cache.commit(): 'Failed to fetch http://id.archive.ubuntu.com/ubuntu/pool/main/g/gpgmepp/libgpgmepp7_2.0.0-2_amd64.deb 403  Forbidden [IP: 202.79.180.254 80]
'. Retrying (currentTry: 1)
2027-01-02 14:02:37,068 ERROR IOError in cache.commit(): 'Failed to fetch http://id.archive.ubuntu.com/ubuntu/pool/main/g/gpgmepp/libgpgmepp7_2.0.0-2_amd64.deb 403  Forbidden [IP: 202.79.180.254 80]
'. Retrying (currentTry: 2)
2027-01-02 14:02:37,071 ERROR giving up on fetching after maximum retries
2027-01-02 14:02:37,071 ERROR Could not download the upgrades The upgrade has aborted. Please check your Internet connection or installation media and try again. All files downloaded so far have been kept. (Failed to fetch http://id.archive.ubuntu.com/ubuntu/pool/main/g/gpgmepp/libgpgmepp7_2.0.0-2_amd64.deb 403  Forbidden [IP: 202.79.180.254 80]
)
2027-01-02 14:02:37,071 DEBUG abort called
2027-01-02 14:02:37,073 ERROR view.abort called
`

const (
	refusedURL     = "http://id.archive.ubuntu.com/ubuntu/pool/main/g/gpgmepp/libgpgmepp7_2.0.0-2_amd64.deb"
	refusedArchive = "http://archive.ubuntu.com/ubuntu/pool/main/g/gpgmepp/libgpgmepp7_2.0.0-2_amd64.deb"
	idNobleSources = "deb http://id.archive.ubuntu.com/ubuntu/ noble main restricted\n" +
		"deb http://id.archive.ubuntu.com/ubuntu/ noble-updates main restricted\n" +
		"deb http://security.ubuntu.com/ubuntu noble-security main restricted\n"
)

// probing answers HEAD requests from codes, by URL (0 for one not listed),
// and records what was asked.
func probing(t *testing.T, codes map[string]int) *[]string {
	t.Helper()
	var asked []string
	old := mirrorProbe
	mirrorProbe = func(_ context.Context, u string) int {
		asked = append(asked, u)
		return codes[u]
	}
	t.Cleanup(func() { mirrorProbe = old })
	return &asked
}

func TestFetchFailures(t *testing.T) {
	got := fetchFailures([]byte(mainLogMirror403))
	if len(got) != 1 || got[0].url != refusedURL || got[0].why != "403 Forbidden" {
		t.Fatalf("got %+v", got)
	}
	apt := "E: Failed to fetch http://id.archive.ubuntu.com/ubuntu/pool/main/o/openssl/libssl3_3.0.2_amd64.deb  404  Not Found [IP: 1.2.3.4 80]\n" +
		"E: Failed to fetch http://security.ubuntu.com/ubuntu/pool/main/o/openssl/openssl_3.0.2_amd64.deb  Could not connect to security.ubuntu.com:80\n"
	got = fetchFailures([]byte(apt))
	if len(got) != 2 || got[0].why != "404 Not Found" || !strings.HasPrefix(got[1].why, "Could not connect") {
		t.Fatalf("apt: got %+v", got)
	}
}

func TestRefusedByMirror(t *testing.T) {
	newReleaseHost(t, noble)
	now := time.Date(2027, 1, 2, 14, 2, 37, 0, time.UTC)
	asked := probing(t, map[string]int{refusedArchive: 200})
	r := refusedByMirror(context.Background(), []byte(mainLogMirror403), now)
	if r == nil || r.Host != "id.archive.ubuntu.com" || r.To != "archive.ubuntu.com" || r.URL != refusedURL ||
		r.file() != "libgpgmepp7_2.0.0-2_amd64.deb" || r.said() != "403 Forbidden" {
		t.Fatalf("r = %+v", r)
	}
	// The main archive is asked for that very file, not the mirror.
	if strings.Join(*asked, ",") != refusedArchive {
		t.Errorf("asked %q", *asked)
	}

	// The main archive does not have it either: a switch would not help.
	probing(t, map[string]int{refusedArchive: 404})
	if r := refusedByMirror(context.Background(), []byte(mainLogMirror403), now); r != nil {
		t.Errorf("offered a switch to an archive without the file: %+v", r)
	}
	// Another host failed too: not the mirror.
	probing(t, map[string]int{refusedArchive: 200})
	both := mainLogMirror403 + "E: Failed to fetch http://security.ubuntu.com/ubuntu/pool/x.deb  Could not connect\n"
	if r := refusedByMirror(context.Background(), []byte(both), now); r != nil {
		t.Errorf("two hosts failed, yet the mirror was blamed: %+v", r)
	}
	// The main archive itself, or a third party: nothing to switch to.
	main := strings.ReplaceAll(mainLogMirror403, "id.archive.ubuntu.com", "archive.ubuntu.com")
	if r := refusedByMirror(context.Background(), []byte(main), now); r != nil {
		t.Errorf("main archive: %+v", r)
	}
}

// mirrorRefusedRelease is a noble server whose sources name the country
// mirror, and whose do-release-upgrade fails as on 2027-01-02.
func mirrorRefusedRelease(t *testing.T) (*PackageApplier, *scriptRun, *releaseHost) {
	t.Helper()
	h := newReleaseHost(t, noble)
	dpkgSaid(t)
	if err := os.MkdirAll(h.sources, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.sources, "sources.list"), []byte(idNobleSources), 0o644); err != nil {
		t.Fatal(err)
	}
	sr := &scriptRun{on: map[string]func(io.Writer, []string) int{
		"do-release-upgrade -c": func(w io.Writer, _ []string) int {
			fmt.Fprintln(w, "New release '26.04 LTS' available.")
			return 0
		},
		"do-release-upgrade -f DistUpgradeViewNonInteractive": func(w io.Writer, _ []string) int {
			fmt.Fprintln(w, "Could not download the upgrades")
			if err := os.WriteFile(ubuntuUpgradeLogs[0], []byte(mainLogMirror403), 0o644); err != nil {
				t.Fatal(err)
			}
			return 1
		},
	}}
	a, _ := releaseApplier(t, sr, looks("apt-get", "dpkg-query", "do-release-upgrade"), "26.04")
	return a, sr, h
}

// Before, the run ended on the upgrader's "Please check your Internet
// connection" and nothing offered the fix; now it names the mirror, keeps
// the refusal, and the report it leaves offers the switch.
func TestApplyReleaseMirrorRefusedAFile(t *testing.T) {
	a, sr, _ := mirrorRefusedRelease(t)
	probing(t, map[string]int{refusedArchive: 200})
	st := a.Apply(context.Background())
	if st.State != RunFailed || !strings.Contains(st.Message, "from the mirror id.archive.ubuntu.com, which answered "+
		"403 Forbidden") || !strings.Contains(st.Message, "nothing was changed") ||
		!strings.Contains(st.Message, "not the server's Internet connection") ||
		!strings.Contains(st.Message, "Use archive.ubuntu.com…") || strings.Contains(st.Message, "part way") {
		t.Fatalf("run = %+v", st)
	}
	if st.Outcome == nil || st.Outcome.Changed != ChangedNo || len(st.Outcome.Next) != 2 ||
		!strings.Contains(st.Outcome.Next[0], "Use archive.ubuntu.com…") ||
		st.Outcome.Why != "the mirror id.archive.ubuntu.com answered 403 Forbidden for libgpgmepp7_2.0.0-2_amd64.deb" {
		t.Fatalf("outcome = %+v", st.Outcome)
	}
	if sr.ran("dpkg --force-confdef --force-confold --configure -a") {
		t.Error("repaired a server nothing was done to")
	}
	if readMirrorRefusal(a.Plan.StateDir, time.Now()) == nil {
		t.Fatal("the refusal was not kept")
	}
	var r PackageReport
	b, err := os.ReadFile(filepath.Join(a.Plan.StateDir, packagesReportFile))
	if err != nil || json.Unmarshal(b, &r) != nil {
		t.Fatalf("report: %s %v", b, err)
	}
	m := r.AptSources
	if m == nil || m.Mirror == nil || m.Mirror.Host != "id.archive.ubuntu.com" || m.Mirror.To != "archive.ubuntu.com" ||
		m.Mirror.File != "libgpgmepp7_2.0.0-2_amd64.deb" || m.Mirror.RefusedAt == nil ||
		strings.Join(m.Mirror.Files, ",") != "sources.list" || m.Fingerprint == "" {
		t.Fatalf("apt_sources = %+v", m)
	}
}

// The next try, before the switch: the mirror is asked again, still
// refuses, and the run stops before installing the current release's
// updates or starting the upgrader.
func TestApplyReleaseStopsWhileTheMirrorStillRefuses(t *testing.T) {
	a, sr, _ := mirrorRefusedRelease(t)
	keepMirrorRefusal(a.Plan.StateDir, &mirrorRefusal{Host: "id.archive.ubuntu.com", To: "archive.ubuntu.com",
		URL: refusedURL, Why: "403  Forbidden", At: time.Now().Add(-time.Hour)})
	asked := probing(t, map[string]int{refusedURL: 403, refusedArchive: 200})
	st := a.Apply(context.Background())
	if st.State != RunFailed || !strings.Contains(st.Message, "still answers 403 Forbidden for libgpgmepp7") ||
		!strings.Contains(st.Message, "nothing was changed") {
		t.Fatalf("run = %+v", st)
	}
	if st.Outcome == nil || st.Outcome.Changed != ChangedNo {
		t.Fatalf("outcome = %+v", st.Outcome)
	}
	if sr.ran("do-release-upgrade -f") || sr.ran("apt-get -o DPkg::Lock::Timeout=120 -y") {
		t.Errorf("went on to change the server: %q", sr.calls)
	}
	if strings.Join(*asked, ",") != refusedURL {
		t.Errorf("asked %q", *asked)
	}

	// The mirror serves it again: the refusal is forgotten, the upgrade
	// goes ahead.
	probing(t, map[string]int{refusedURL: 200, refusedArchive: 200})
	a2, sr2 := a, sr
	a2.Plan.ID = "release-run-2"
	st = a2.Apply(context.Background())
	if !sr2.ran("do-release-upgrade -f") {
		t.Fatalf("did not upgrade once the mirror served the file: %+v", st)
	}
}

// The check that follows offers the switch while apt names the mirror and
// the refusal is recent, and forgets it otherwise.
func TestWithRefusedMirror(t *testing.T) {
	h := newReleaseHost(t, noble)
	_ = os.MkdirAll(h.sources, 0o755)
	list := filepath.Join(h.sources, "sources.list")
	if err := os.WriteFile(list, []byte(idNobleSources), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	now := time.Now()
	if withRefusedMirror(dir, now, nil) != nil {
		t.Fatal("offered with nothing kept")
	}
	keepMirrorRefusal(dir, &mirrorRefusal{Host: "id.archive.ubuntu.com", To: "archive.ubuntu.com", URL: refusedURL,
		Why: "403  Forbidden", At: now.Add(-time.Hour)})
	f := withRefusedMirror(dir, now, nil)
	if f == nil || f.Mirror == nil || f.Fingerprint == "" ||
		f.Mirror.Why != "403 Forbidden" || f.Mirror.File != "libgpgmepp7_2.0.0-2_amd64.deb" {
		t.Fatalf("f = %+v", f)
	}
	// A mirror that stopped answering, offered by the check itself, stays
	// as the check said it.
	down := &AptSourcesFix{Mirror: &AptMirror{Host: "id.archive.ubuntu.com", Why: "connection timed out"}}
	if g := withRefusedMirror(dir, now, down); g.Mirror.Why != "connection timed out" {
		t.Errorf("g = %+v", g.Mirror)
	}
	// Too old: forgotten.
	if withRefusedMirror(dir, now.Add(mirrorRefusedFor+time.Hour), nil) != nil {
		t.Error("offered past mirrorRefusedFor")
	}
	if _, err := os.Stat(filepath.Join(dir, mirrorRefusedFile)); err == nil {
		t.Error("an expired refusal was kept")
	}
	// apt no longer names the mirror (switched by hand): forgotten.
	keepMirrorRefusal(dir, &mirrorRefusal{Host: "id.archive.ubuntu.com", To: "archive.ubuntu.com", URL: refusedURL,
		At: now})
	if err := os.WriteFile(list, []byte(strings.ReplaceAll(idNobleSources, "id.archive", "archive")), 0o644); err != nil {
		t.Fatal(err)
	}
	if withRefusedMirror(dir, now, nil) != nil {
		t.Error("offered a switch apt no longer needs")
	}
}

// The switch the report offered, asked for and approved: the fingerprint
// the console sent matches, apt is pointed at the main archive, and the
// refusal is forgotten.
func TestApplyMirrorSwitchAfterARefusal(t *testing.T) {
	h := newReleaseHost(t, noble)
	_ = os.MkdirAll(h.sources, 0o755)
	list := filepath.Join(h.sources, "sources.list")
	if err := os.WriteFile(list, []byte(idNobleSources), 0o644); err != nil {
		t.Fatal(err)
	}
	sr := &scriptRun{on: map[string]func(io.Writer, []string) int{
		"apt-get -o DPkg::Lock::Timeout=120 -q update": func(w io.Writer, _ []string) int {
			fmt.Fprintln(w, "Hit:1 http://id.archive.ubuntu.com/ubuntu noble InRelease")
			return 0
		},
	}}
	a := aptFixApplier(t, sr, "")
	keepMirrorRefusal(a.Plan.StateDir, &mirrorRefusal{Host: "id.archive.ubuntu.com", To: "archive.ubuntu.com",
		URL: refusedURL, Why: "403  Forbidden", At: time.Now()})
	a.Plan.Expect = withRefusedMirror(a.Plan.StateDir, time.Now(), nil).Fingerprint
	st := a.Apply(context.Background())
	if st.State != RunDone || !strings.Contains(st.Message, "archive.ubuntu.com instead of id.archive.ubuntu.com") {
		t.Fatalf("run = %+v", st)
	}
	if b, _ := os.ReadFile(list); strings.Contains(string(b), "id.archive.ubuntu.com") ||
		!strings.Contains(string(b), "security.ubuntu.com") {
		t.Errorf("sources.list =\n%s", b)
	}
	if _, err := os.Stat(filepath.Join(a.Plan.StateDir, mirrorRefusedFile)); err == nil {
		t.Error("the refusal outlived the switch")
	}
}
