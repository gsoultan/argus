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

const jammyOS = "ID=ubuntu\nVERSION_ID=\"22.04\"\nVERSION_CODENAME=jammy\nPRETTY_NAME=\"Ubuntu 22.04.5 LTS\"\n"

// The server of 2026-12-12: its installer's country mirror stopped
// answering, and every look for updates failed until someone edited
// sources.list by hand.
const idMirrorDown = `Get:1 http://apt.postgresql.org/pub/repos/apt jammy-pgdg InRelease [189 kB]
Err:4 http://id.archive.ubuntu.com/ubuntu jammy InRelease
  Could not connect to id.archive.ubuntu.com:80 (202.79.180.254), connection timed out
Fetched 1,443 kB in 37s (38.7 kB/s)
Reading package lists... Done
W: Failed to fetch http://id.archive.ubuntu.com/ubuntu/dists/jammy/InRelease  Could not connect to id.archive.ubuntu.com:80 (202.79.180.254), connection timed out
W: Failed to fetch http://id.archive.ubuntu.com/ubuntu/dists/jammy-updates/InRelease  Unable to connect to id.archive.ubuntu.com:http:
W: Failed to fetch http://id.archive.ubuntu.com/ubuntu/dists/jammy-backports/InRelease  Unable to connect to id.archive.ubuntu.com:http:
W: Failed to fetch http://id.archive.ubuntu.com/ubuntu/dists/jammy-security/InRelease  Unable to connect to id.archive.ubuntu.com:http:
W: Some index files failed to download. They have been ignored, or old ones used instead.
`

const idSourcesList = `# See http://help.ubuntu.com/community/UpgradeNotes
deb http://id.archive.ubuntu.com/ubuntu/ jammy main restricted
deb http://id.archive.ubuntu.com/ubuntu/ jammy-updates main restricted
# deb-src http://id.archive.ubuntu.com/ubuntu/ jammy main restricted
deb http://id.archive.ubuntu.com/ubuntu jammy-security main restricted
`

// archiveAnswering stubs the main archive's answer, and drops apt-get
// update's pauses between tries: an unreachable mirror is retried.
func archiveAnswering(t *testing.T, ok bool) *[]string {
	t.Helper()
	oldWaits := aptRetryWaits
	aptRetryWaits = nil
	t.Cleanup(func() { aptRetryWaits = oldWaits })
	var asked []string
	old := archiveAnswers
	archiveAnswers = func(_ context.Context, to, codename string) bool {
		asked = append(asked, to+" "+codename)
		return ok
	}
	t.Cleanup(func() { archiveAnswers = old })
	return &asked
}

func TestAptMirrorDown(t *testing.T) {
	m := aptMirrorDown([]byte(idMirrorDown))
	if m == nil || m.Host != "id.archive.ubuntu.com" || m.To != "archive.ubuntu.com" ||
		!strings.Contains(m.Why, "connection timed out") {
		t.Fatalf("m = %+v", m)
	}
	for name, out := range map[string]string{
		// The whole network is out: another mirror would not answer either.
		"security too": idMirrorDown + "W: Failed to fetch http://security.ubuntu.com/ubuntu/dists/jammy-security/InRelease  Temporary failure resolving 'security.ubuntu.com'\n",
		// The main archive itself: nothing to switch to.
		"main archive": "W: Failed to fetch http://archive.ubuntu.com/ubuntu/dists/jammy/InRelease  Could not connect to archive.ubuntu.com:80, connection timed out\n",
		// A third party's repository is not the system's mirror.
		"third party": "W: Failed to fetch https://dl.packager.io/srv/deb/opf/openproject/stable/14/ubuntu/dists/22.04/InRelease  Could not connect to dl.packager.io:443\n",
		// A missing file is not an unreachable mirror.
		"404": "E: Failed to fetch http://id.archive.ubuntu.com/ubuntu/dists/jammy/InRelease  404  Not Found [IP: 1.2.3.4 80]\n",
	} {
		if m := aptMirrorDown([]byte(out)); m != nil {
			t.Errorf("%s: offered %+v", name, m)
		}
	}
	if m := aptMirrorDown([]byte("W: Failed to fetch http://ftp.de.debian.org/debian/dists/bookworm/InRelease  Could not connect to ftp.de.debian.org:80\n")); m == nil || m.To != "deb.debian.org" {
		t.Errorf("debian: %+v", m)
	}
}

func TestPointAtArchive(t *testing.T) {
	m := AptMirror{Host: "id.archive.ubuntu.com", To: "archive.ubuntu.com"}
	got := string(pointAtArchive([]byte(idSourcesList+"deb http://xid.archive.ubuntu.com/ubuntu jammy main\n"), m))
	if strings.Contains(got, "http://id.archive") || !strings.Contains(got, "deb http://archive.ubuntu.com/ubuntu/ jammy main") ||
		!strings.Contains(got, "# deb-src http://archive.ubuntu.com/ubuntu/") ||
		!strings.Contains(got, "http://xid.archive.ubuntu.com/ubuntu") {
		t.Errorf("list =\n%s", got)
	}
	deb822 := "Types: deb\nURIs: http://id.archive.ubuntu.com/ubuntu\nSuites: noble noble-updates\n"
	if got := string(pointAtArchive([]byte(deb822), m)); !strings.Contains(got, "URIs: http://archive.ubuntu.com/ubuntu\n") {
		t.Errorf("deb822 =\n%s", got)
	}
}

// The check fails, but says the mirror is down and offers the switch, which
// is only offered when the main archive answers.
func TestCheckOffersTheMainArchive(t *testing.T) {
	h := newReleaseHost(t, jammyOS)
	_ = os.MkdirAll(h.sources, 0o755)
	if err := os.WriteFile(filepath.Join(h.sources, "sources.list"), []byte(idSourcesList), 0o644); err != nil {
		t.Fatal(err)
	}
	sr := &scriptRun{on: map[string]func(io.Writer, []string) int{
		"apt-get -o DPkg::Lock::Timeout=120 -q update": func(w io.Writer, _ []string) int {
			fmt.Fprint(w, idMirrorDown)
			return 0
		},
	}}
	asked := archiveAnswering(t, true)
	r, err := PackageChecker{Run: sr.run, Look: looks("apt-get", "dpkg-query")}.Check(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Error, "apt could not reach the mirror id.archive.ubuntu.com") ||
		!strings.Contains(r.Error, "archive.ubuntu.com answers") {
		t.Errorf("error = %q", r.Error)
	}
	if r.AptSources == nil || r.AptSources.Mirror == nil || r.AptSources.Fingerprint == "" ||
		strings.Join(r.AptSources.Mirror.Files, ",") != "sources.list" {
		t.Fatalf("apt_sources = %+v", r.AptSources)
	}
	if strings.Join(*asked, ",") != "archive.ubuntu.com jammy" {
		t.Errorf("asked %q", *asked)
	}

	// The main archive does not answer either: the network, not the
	// mirror. The check fails as before, offering nothing.
	archiveAnswering(t, false)
	_, err = PackageChecker{Run: sr.run, Look: looks("apt-get", "dpkg-query")}.Check(context.Background())
	var md *mirrorDownError
	if err == nil || errors.As(err, &md) || !strings.Contains(err.Error(), "could not download 4 package lists") {
		t.Errorf("err = %v", err)
	}
}

func mirrorApplier(t *testing.T, archiveWorks bool) (*PackageApplier, string, *bool) {
	t.Helper()
	h := newReleaseHost(t, jammyOS)
	_ = os.MkdirAll(h.sources, 0o755)
	list := filepath.Join(h.sources, "sources.list")
	if err := os.WriteFile(list, []byte(idSourcesList), 0o644); err != nil {
		t.Fatal(err)
	}
	archiveAnswering(t, true)
	updated := false
	sr := &scriptRun{on: map[string]func(io.Writer, []string) int{
		"apt-get -o DPkg::Lock::Timeout=120 -q update": func(w io.Writer, _ []string) int {
			b, _ := os.ReadFile(list)
			if strings.Contains(string(b), "id.archive.ubuntu.com") {
				fmt.Fprint(w, idMirrorDown)
				return 0
			}
			if !archiveWorks {
				fmt.Fprintln(w, "W: Failed to fetch http://archive.ubuntu.com/ubuntu/dists/jammy/InRelease  Could not connect to archive.ubuntu.com:80")
				return 0
			}
			updated = true
			fmt.Fprintln(w, "Hit:1 http://archive.ubuntu.com/ubuntu jammy InRelease")
			return 0
		},
	}}
	a := aptFixApplier(t, sr, "")
	f := mirrorFix(context.Background(), []byte(idMirrorDown), "jammy")
	if f == nil {
		t.Fatal("no mirror offered")
	}
	a.Plan.Expect = mirrorSourcesFix(*f).Fingerprint
	return a, list, &updated
}

func TestApplyMirrorSwitch(t *testing.T) {
	a, list, updated := mirrorApplier(t, true)
	st := a.Apply(context.Background())
	if st.State != RunDone || !strings.Contains(st.Message, "Pointed apt at archive.ubuntu.com instead of id.archive.ubuntu.com") {
		t.Fatalf("run = %+v", st)
	}
	b, _ := os.ReadFile(list)
	if strings.Contains(string(b), "id.archive.ubuntu.com") || !*updated {
		t.Errorf("sources.list =\n%s", b)
	}
	kept, _ := filepath.Glob(filepath.Join(aptBackupDir, "*", "sources.list"))
	if len(kept) != 1 {
		t.Fatalf("kept = %v", kept)
	}
	if k, _ := os.ReadFile(kept[0]); string(k) != idSourcesList {
		t.Errorf("the copy kept is not the file as it was:\n%s", k)
	}
}

// apt cannot read the main archive either: the files go back as they were.
func TestApplyMirrorSwitchPutsItBack(t *testing.T) {
	a, list, _ := mirrorApplier(t, false)
	st := a.Apply(context.Background())
	if st.State == RunDone || !strings.Contains(st.Message, "put back as they were") {
		t.Fatalf("run = %+v", st)
	}
	if b, _ := os.ReadFile(list); string(b) != idSourcesList {
		t.Errorf("sources.list not put back:\n%s", b)
	}
}
