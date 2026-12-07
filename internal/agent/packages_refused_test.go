package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The look that failed on a server upgraded to Ubuntu 26.04: its Redis
// entry named noble at https://redis.io, the website, and apt refused it.
// Argus failed the whole check and said to point it at resolute, without
// asking: Redis's repository is https://packages.redis.io/deb, which serves
// noble and resolute alike.
const redisRefused = `Hit:1 http://archive.ubuntu.com/ubuntu resolute InRelease
Hit:2 http://security.ubuntu.com/ubuntu resolute-security InRelease
Ign:3 https://redis.io noble InRelease
Err:4 https://redis.io noble Release
  404  Not Found [IP: 104.18.20.1 443]
Reading package lists...
E: The repository 'https://redis.io noble Release' does not have a Release file.
N: Updating from such a repository can't be done securely, and is therefore disabled by default.
`

// fakeRepos answers Release files at the URLs in served and 404 elsewhere;
// fail makes every repository silent.
func fakeRepos(t *testing.T, fail bool, served ...string) *[]string {
	t.Helper()
	old := pgdgFetch
	var asked []string
	pgdgFetch = func(_ context.Context, url string) ([]byte, int, error) {
		asked = append(asked, url)
		if fail {
			return nil, 0, errors.New("dial tcp: i/o timeout")
		}
		if hasString(served, url) {
			return []byte("Origin: x\n"), http.StatusOK, nil
		}
		return nil, http.StatusNotFound, nil
	}
	t.Cleanup(func() { pgdgFetch = old })
	return &asked
}

func TestARefusedThirdPartySourceIsAWarningThatSaysWhereToPointIt(t *testing.T) {
	newReleaseHost(t, resoluteOS)
	writeSources(t, map[string]string{
		"redis.list": "deb [signed-by=/usr/share/keyrings/redis-archive-keyring.gpg] https://redis.io noble main\n"})
	fakeRepos(t, false, "https://packages.redis.io/deb/dists/resolute/Release",
		"https://packages.redis.io/deb/dists/noble/Release")
	r := (&scriptedRun{}).on("apt-get -o DPkg::Lock::Timeout=120 -q update", redisRefused, 100)
	rep, err := PackageChecker{Run: r.run, Look: aptLook}.Check(context.Background())
	if err != nil {
		t.Fatalf("the check failed over a third party's source: %v", err)
	}
	if rep.AptSources == nil || len(rep.AptSources.Refused) != 1 || rep.AptSources.Fingerprint == "" {
		t.Fatalf("apt sources = %+v", rep.AptSources)
	}
	got := rep.AptSources.Refused[0]
	if got.URI != "https://redis.io" || got.Address != "https://packages.redis.io/deb" || got.Want != "resolute" ||
		got.Action != "point" || got.File != "sources.list.d/redis.list" || !got.Asked {
		t.Fatalf("refused = %+v", got)
	}
}

func TestARefusedSourceFallsBackToTheNewestReleaseItServes(t *testing.T) {
	newReleaseHost(t, resoluteOS)
	writeSources(t, map[string]string{"vendor.list": "deb https://apt.example.com/repo noble main\n"})
	asked := fakeRepos(t, false, "https://apt.example.com/repo/dists/plucky/Release",
		"https://apt.example.com/repo/dists/oracular/Release")
	out := strings.ReplaceAll(redisRefused, "https://redis.io", "https://apt.example.com/repo")
	rs := aptRefused(context.Background(), []byte(out), osRelease())
	if len(rs) != 1 || rs[0].Want != "plucky" || rs[0].Address != "" || rs[0].Action != "point" {
		t.Fatalf("refused = %+v", rs)
	}
	want := []string{"resolute", "questing", "plucky"}
	if len(*asked) != len(want) {
		t.Fatalf("asked %v", *asked)
	}
	for i, w := range want {
		if !strings.Contains((*asked)[i], "/dists/"+w+"/") {
			t.Errorf("asked %v, want %v first", *asked, want)
		}
	}
}

func TestARefusedSourceServingNothingIsOfferedOffOnlyAloneInItsFile(t *testing.T) {
	newReleaseHost(t, resoluteOS)
	writeSources(t, map[string]string{"vendor.list": "deb https://apt.example.com/repo noble main\n"})
	fakeRepos(t, false)
	out := []byte(strings.ReplaceAll(redisRefused, "https://redis.io", "https://apt.example.com/repo"))
	rs := aptRefused(context.Background(), out, osRelease())
	if len(rs) != 1 || rs[0].Want != "" || rs[0].Action != "off" {
		t.Fatalf("refused = %+v", rs)
	}
	writeSources(t, map[string]string{
		"vendor.list": "deb https://apt.example.com/repo noble main\ndeb https://other.example.com/apt resolute main\n"})
	rs = aptRefused(context.Background(), out, osRelease())
	if len(rs) != 1 || rs[0].Action != "" || !strings.Contains(rs[0].WhyNot, "other sources too") {
		t.Fatalf("refused = %+v", rs)
	}
}

func TestARefusedSourceThatDoesNotAnswerIsLeftToAPerson(t *testing.T) {
	newReleaseHost(t, resoluteOS)
	writeSources(t, map[string]string{"vendor.list": "deb https://apt.example.com/repo noble main\n"})
	fakeRepos(t, true)
	out := []byte(strings.ReplaceAll(redisRefused, "https://redis.io", "https://apt.example.com/repo"))
	rs := aptRefused(context.Background(), out, osRelease())
	if len(rs) != 1 || rs[0].Asked || rs[0].Action != "" || !strings.Contains(rs[0].WhyNot, "did not answer") {
		t.Fatalf("refused = %+v", rs)
	}
}

// The system's own archive refused too still fails the check, and the
// advice is about the archive alone: the third party's release is not
// Ubuntu's to name.
func TestTheSystemsOwnArchiveRefusedStillFailsAndIsSaidAlone(t *testing.T) {
	out := []byte(aptNoRelease + redisRefused)
	if onlyThirdPartyRefused(out) {
		t.Fatal("took the archive's refusal for a warning")
	}
	got := aptMissingRelease(out, map[string]string{"VERSION_CODENAME": "resolute", "PRETTY_NAME": "Ubuntu 26.04.1 LTS"})
	if !strings.Contains(got, "id.archive.ubuntu.com") || strings.Contains(got, "redis.io") {
		t.Errorf("got %q", got)
	}
}

func TestOnlyThirdPartyRefused(t *testing.T) {
	if !onlyThirdPartyRefused([]byte(redisRefused)) {
		t.Error("redis.io alone was not a warning")
	}
	if onlyThirdPartyRefused([]byte(strings.ReplaceAll(redisRefused, "Hit:", "Ign:"))) {
		t.Error("nothing was read, but it was a warning")
	}
	if onlyThirdPartyRefused([]byte(redisRefused + "E: Sub-process /usr/bin/dpkg returned an error code (1)\n")) {
		t.Error("another error was taken for a warning")
	}
}

func TestPointRefused(t *testing.T) {
	r := AptRefused{URI: "https://redis.io", Suites: []string{"noble"}, Want: "resolute",
		Address: "https://packages.redis.io/deb"}
	list := "# Redis\ndeb [signed-by=/k.gpg] https://redis.io noble main\ndeb https://other.example.com noble main\n"
	got := string(pointRefused([]byte(list), false, r))
	want := "# Redis\ndeb [signed-by=/k.gpg] https://packages.redis.io/deb resolute main\ndeb https://other.example.com noble main\n"
	if got != want {
		t.Errorf("list:\n%s\nwant:\n%s", got, want)
	}
	src := "Types: deb\nURIs: https://redis.io/\nSuites: noble noble-extra\nComponents: main\nSigned-By: /k.gpg\n\n" +
		"Types: deb\nURIs: https://other.example.com\nSuites: noble\nComponents: main\n"
	got = string(pointRefused([]byte(src), true, r))
	want = "Types: deb\nURIs: https://packages.redis.io/deb\nSuites: resolute resolute-extra\nComponents: main\nSigned-By: /k.gpg\n\n" +
		"Types: deb\nURIs: https://other.example.com\nSuites: noble\nComponents: main\n"
	if got != want {
		t.Errorf("sources:\n%s\nwant:\n%s", got, want)
	}
	mongo := AptRefused{URI: "https://repo.mongodb.org/apt/ubuntu", Suites: []string{"noble/mongodb-org/8.0"},
		Want: "resolute/mongodb-org/8.0"}
	got = string(pointRefused([]byte("deb https://repo.mongodb.org/apt/ubuntu noble/mongodb-org/8.0 multiverse\n"), false, mongo))
	if got != "deb https://repo.mongodb.org/apt/ubuntu resolute/mongodb-org/8.0 multiverse\n" {
		t.Errorf("mongo: %q", got)
	}
}

func redisFixRun(t *testing.T, dir string, refusedAfter bool) *scriptRun {
	return &scriptRun{on: map[string]func(io.Writer, []string) int{
		"apt-get -o DPkg::Lock::Timeout=120 -q update": func(w io.Writer, _ []string) int {
			b, _ := os.ReadFile(filepath.Join(dir, "redis.list"))
			if strings.Contains(string(b), "https://redis.io ") {
				fmt.Fprint(w, redisRefused)
				return 100
			}
			if refusedAfter {
				fmt.Fprint(w, strings.ReplaceAll(redisRefused, "https://redis.io noble", "https://packages.redis.io/deb resolute"))
				return 100
			}
			fmt.Fprint(w, "Hit:1 http://archive.ubuntu.com/ubuntu resolute InRelease\nHit:2 https://packages.redis.io/deb resolute InRelease\n")
			return 0
		},
	}}
}

func TestApplyAptSourcesFixPointsARefusedSourceWhereItIsServed(t *testing.T) {
	newReleaseHost(t, resoluteOS)
	dir := writeSources(t, map[string]string{"redis.list": "deb [signed-by=/k.gpg] https://redis.io noble main\n"})
	fakeRepos(t, false, "https://packages.redis.io/deb/dists/resolute/Release")
	a := aptFixApplier(t, redisFixRun(t, dir, false), "")
	f := aptSourcesFix(osRelease(), true, nil, aptRefused(context.Background(), []byte(redisRefused), osRelease()), nil)
	a.Plan.Expect = f.Fingerprint
	st := a.Apply(context.Background())
	if st.State != RunDone || !strings.Contains(st.Message, "Pointed redis.io at https://packages.redis.io/deb resolute") {
		t.Fatalf("run = %+v", st)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "redis.list"))
	if string(b) != "deb [signed-by=/k.gpg] https://packages.redis.io/deb resolute main\n" {
		t.Errorf("redis.list = %q", b)
	}
	if m, _ := filepath.Glob(filepath.Join(aptBackupDir, "*", "redis.list")); len(m) != 1 {
		t.Errorf("no copy kept: %v", m)
	}
}

// apt still refusing the new suite puts the file back as it was: Argus
// asked over HTTP, apt may see the repository differently.
func TestApplyAptSourcesFixPutsBackARefusedSourceAptStillRefuses(t *testing.T) {
	newReleaseHost(t, resoluteOS)
	orig := "deb [signed-by=/k.gpg] https://redis.io noble main\n"
	dir := writeSources(t, map[string]string{"redis.list": orig})
	fakeRepos(t, false, "https://packages.redis.io/deb/dists/resolute/Release")
	a := aptFixApplier(t, redisFixRun(t, dir, true), "")
	f := aptSourcesFix(osRelease(), true, nil, aptRefused(context.Background(), []byte(redisRefused), osRelease()), nil)
	a.Plan.Expect = f.Fingerprint
	st := a.Apply(context.Background())
	if st.State == RunDone || !strings.Contains(st.Message, "put back as it was") {
		t.Fatalf("run = %+v", st)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "redis.list")); string(b) != orig {
		t.Errorf("redis.list = %q", b)
	}
}
