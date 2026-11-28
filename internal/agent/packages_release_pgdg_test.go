package agent

import (
	"bytes"
	"compress/gzip"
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

const nobleNamed = "ID=ubuntu\nVERSION_ID=\"24.04\"\nVERSION_CODENAME=noble\nPRETTY_NAME=\"Ubuntu 24.04.5 LTS\"\n"

// pgdgOnHost writes apt.postgresql.org's entry as the server has it.
func pgdgOnHost(t *testing.T, h *releaseHost, body string) {
	t.Helper()
	d := filepath.Join(h.sources, "sources.list.d")
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "pgdg.sources"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

const pgdgNoble = "Types: deb\nURIs: http://apt.postgresql.org/pub/repos/apt\nSuites: noble-pgdg\nComponents: main\n"

func TestUbuntuOverrideForPGDG(t *testing.T) {
	h := newReleaseHost(t, nobleNamed)
	if got := ubuntuOverrideFor("noble"); got != ubuntuOverride {
		t.Errorf("no PGDG: %q", got)
	}
	pgdgOnHost(t, h, pgdgNoble+"\nTypes: deb\nURIs: https://apt.postgresql.org/pub/repos/apt/\n"+
		"Suites: noble-pgdg-testing\nComponents: main 18\n\n"+
		"Types: deb\nURIs: http://apt-archive.postgresql.org/pub/repos/apt\nSuites: noble-pgdg-archive\n"+
		"Components: main\nEnabled: no\n")
	got := ubuntuOverrideFor("noble")
	for _, want := range []string{"RemoveObsoletes=no", "[Sources]\nPockets=security,updates,proposed,backports,pgdg,pgdg-testing\n",
		"[ThirdPartyMirrors]\nargus-pgdg-1=http://apt.postgresql.org/pub/repos/apt\nargus-pgdg-2=https://apt.postgresql.org/pub/repos/apt\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("override lacks %q:\n%s", want, got)
		}
	}
	// A turned-off entry is not the upgrader's to examine.
	if strings.Contains(got, "apt-archive") || strings.Contains(got, "pgdg-archive") {
		t.Errorf("disabled entry kept:\n%s", got)
	}
	// An entry already on another release is left to the upgrader.
	pgdgOnHost(t, h, strings.ReplaceAll(pgdgNoble, "noble-pgdg", "jammy-pgdg"))
	if got := ubuntuOverrideFor("noble"); got != ubuntuOverride {
		t.Errorf("jammy-pgdg on noble: %q", got)
	}
	// A one-line entry counts the same.
	pgdgOnHost(t, h, "")
	if err := os.WriteFile(filepath.Join(h.sources, "sources.list.d", "pgdg.list"),
		[]byte("deb [signed-by=/usr/share/keyrings/pgdg.asc] http://apt.postgresql.org/pub/repos/apt noble-pgdg main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := ubuntuOverrideFor("noble"); !strings.Contains(got, "argus-pgdg-1=http://apt.postgresql.org/pub/repos/apt\n") {
		t.Errorf("one-line entry: %s", got)
	}
}

func gz(t *testing.T, s string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	_, _ = io.WriteString(w, s)
	_ = w.Close()
	return b.Bytes()
}

// pgdgServer answers pgdgFetch: files by URL, the rest 404.
func pgdgServer(t *testing.T, files map[string][]byte, fail error) *[]string {
	t.Helper()
	var asked []string
	old := pgdgFetch
	pgdgFetch = func(_ context.Context, url string) ([]byte, int, error) {
		asked = append(asked, url)
		if fail != nil {
			return nil, 0, fail
		}
		if b, ok := files[url]; ok {
			return b, http.StatusOK, nil
		}
		return nil, http.StatusNotFound, nil
	}
	pgdgIndexCache.Lock()
	pgdgIndexCache.m = map[string]pgdgIndex{}
	pgdgIndexCache.Unlock()
	t.Cleanup(func() { pgdgFetch = old })
	return &asked
}

const pgdgBase = "http://apt.postgresql.org/pub/repos/apt/dists/resolute-pgdg"

func pgdgChecker() PackageChecker {
	sr := &scriptRun{on: map[string]func(io.Writer, []string) int{
		"dpkg --print-architecture": func(w io.Writer, _ []string) int { fmt.Fprintln(w, "amd64"); return 0 },
		"dpkg-query -W -f ${Package}\t${Architecture}": func(w io.Writer, _ []string) int {
			for _, l := range []string{
				"postgresql-18\tamd64\t18.1-1.pgdg24.04+1\tii ",
				"postgresql-18-mobilitydb\tamd64\t1.2.0-1.pgdg24.04+1\tii ",
				"postgresql-18-mobilitydb-dbgsym\tamd64\t1.2.0-1.pgdg24.04+1\tii ",
				"postgresql-18-pgvector\tamd64\t0.8.1-1.pgdg24.04+1\tii ",
				"libgdal39\tamd64\t3.9.3+dfsg-1.pgdg24.04+1\tii ",
				"postgresql-17\tamd64\t17.7-1.pgdg24.04+1\trc ",
				"openssl\tamd64\t3.0.13-0ubuntu3\tii ",
			} {
				fmt.Fprintln(w, l)
			}
			return 0
		},
	}}
	return PackageChecker{Run: sr.run, Look: looks("dpkg", "dpkg-query")}
}

func TestPGDGReleaseServed(t *testing.T) {
	h := newReleaseHost(t, nobleNamed)
	pgdgOnHost(t, h, pgdgNoble)
	asked := pgdgServer(t, map[string][]byte{
		pgdgBase + "/Release":                       []byte("Suite: resolute-pgdg\n"),
		pgdgBase + "/main/binary-amd64/Packages.gz": gz(t, "Package: postgresql-18\nVersion: 18.1\n\nPackage: postgresql-18-pgvector\n"),
	}, nil)
	c := pgdgChecker()
	b, missing := c.pgdgRelease(context.Background(), "24.04", "26.04", "Ubuntu 26.04.1 LTS")
	if want := "postgresql-18-mobilitydb,postgresql-18-mobilitydb-dbgsym"; strings.Join(missing, ",") != want {
		t.Errorf("missing = %v, want %s", missing, want)
	}
	for _, want := range []string{"resolute-pgdg has no version of 2 PostgreSQL packages",
		"postgresql-18-mobilitydb, postgresql-18-mobilitydb-dbgsym", "Remove the ones nothing uses"} {
		if !strings.Contains(b, want) {
			t.Errorf("blocker %q lacks %q", b, want)
		}
	}
	// The lists are downloaded again only when the Release file changes.
	n := len(*asked)
	_, _ = c.pgdgRelease(context.Background(), "24.04", "26.04", "Ubuntu 26.04.1 LTS")
	if len(*asked) != n+1 {
		t.Errorf("second check fetched %v", (*asked)[n:])
	}
}

func TestPGDGReleaseAllThere(t *testing.T) {
	h := newReleaseHost(t, nobleNamed)
	pgdgOnHost(t, h, pgdgNoble)
	pgdgServer(t, map[string][]byte{
		pgdgBase + "/Release": []byte("Suite: resolute-pgdg\n"),
		pgdgBase + "/main/binary-amd64/Packages": []byte("Package: postgresql-18\n\nPackage: postgresql-18-pgvector\n\n" +
			"Package: postgresql-18-mobilitydb\n\nPackage: postgresql-18-mobilitydb-dbgsym\n"),
	}, nil)
	if b, missing := pgdgChecker().pgdgRelease(context.Background(), "24.04", "26.04", "Ubuntu 26.04.1 LTS"); b != "" || missing != nil {
		t.Errorf("all served: %q %v", b, missing)
	}
}

func TestPGDGReleaseNotServed(t *testing.T) {
	h := newReleaseHost(t, nobleNamed)
	pgdgOnHost(t, h, pgdgNoble)
	pgdgServer(t, nil, nil)
	b, missing := pgdgChecker().pgdgRelease(context.Background(), "24.04", "26.04", "Ubuntu 26.04.1 LTS")
	// PostgreSQL itself Ubuntu ships; the extensions only PGDG.
	if want := "postgresql-18-mobilitydb,postgresql-18-mobilitydb-dbgsym,postgresql-18-pgvector"; strings.Join(missing, ",") != want {
		t.Errorf("missing = %v", missing)
	}
	if !strings.Contains(b, "does not serve Ubuntu 26.04.1 LTS yet (it has no resolute-pgdg suite)") {
		t.Errorf("blocker = %q", b)
	}
}

func TestPGDGReleaseQuiet(t *testing.T) {
	h := newReleaseHost(t, nobleNamed)
	c := pgdgChecker()
	// No PGDG source: nothing to ask.
	asked := pgdgServer(t, nil, nil)
	if b, m := c.pgdgRelease(context.Background(), "24.04", "26.04", "x"); b != "" || m != nil || len(*asked) > 0 {
		t.Errorf("no source: %q %v %v", b, m, *asked)
	}
	pgdgOnHost(t, h, pgdgNoble)
	// apt.postgresql.org not answering says nothing; the upgrader checks again.
	pgdgServer(t, nil, errors.New("dial tcp: i/o timeout"))
	if b, m := c.pgdgRelease(context.Background(), "24.04", "26.04", "x"); b != "" || m != nil {
		t.Errorf("unreachable: %q %v", b, m)
	}
	// A release Argus has no codename for is not checked ahead.
	if b, m := c.pgdgRelease(context.Background(), "24.04", "99.04", "x"); b != "" || m != nil {
		t.Errorf("unknown release: %q %v", b, m)
	}
}

// The check says it before the run: a blocker, and the packages in the
// stranded list, where the console offers to remove those nothing uses.
func TestReleaseCheckPGDG(t *testing.T) {
	h := newReleaseHost(t, nobleNamed)
	pgdgOnHost(t, h, pgdgNoble)
	oldPG, oldInfo := pgClusterDir, dpkgInfoDir
	pgClusterDir, dpkgInfoDir = filepath.Join(h.dir, "no-postgresql"), filepath.Join(h.dir, "dpkg-info")
	t.Cleanup(func() { pgClusterDir, dpkgInfoDir = oldPG, oldInfo })
	pgdgServer(t, map[string][]byte{
		pgdgBase + "/Release":                    []byte("Suite: resolute-pgdg\n"),
		pgdgBase + "/main/binary-amd64/Packages": []byte("Package: postgresql-18\n\nPackage: postgresql-18-pgvector\n"),
	}, nil)
	c := pgdgChecker()
	sr := &scriptRun{on: map[string]func(io.Writer, []string) int{
		"do-release-upgrade -c": func(w io.Writer, _ []string) int {
			fmt.Fprintln(w, "New release '26.04.1 LTS' available.")
			return 0
		},
		"apt list --installed": func(w io.Writer, _ []string) int {
			fmt.Fprintln(w, "openssl/noble-updates,now 3.0.13-0ubuntu3 amd64 [installed]")
			// Argus's own package is local on purpose: not stranded.
			fmt.Fprintln(w, "argus-agent/now 1.4.0 amd64 [installed,local]")
			return 0
		},
	}}
	inner := c.Run
	c.Run = func(ctx context.Context, out io.Writer, env []string, name string, args ...string) (int, error) {
		cmd := name + " " + strings.Join(args, " ")
		if strings.HasPrefix(cmd, "do-release-upgrade") || strings.HasPrefix(cmd, "apt list") {
			return sr.run(ctx, out, env, name, args...)
		}
		return inner(ctx, out, env, name, args...)
	}
	c.Look = looks("apt-get", "dpkg", "dpkg-query", "do-release-upgrade")
	info := c.release(context.Background(), PackageReport{})
	if info.Next != "26.04" || len(info.Blockers) != 1 || !strings.Contains(info.Blockers[0], "postgresql-18-mobilitydb") {
		t.Fatalf("blockers = %q", info.Blockers)
	}
	st := info.Stranded
	if st == nil || st.Count != 2 || st.Protected != 2 ||
		strings.Join(st.Unused, ",") != "postgresql-18-mobilitydb,postgresql-18-mobilitydb-dbgsym" {
		t.Fatalf("stranded = %+v", st)
	}
}

// The run writes the override that keeps PGDG on, and says so.
func TestApplyReleaseUbuntuKeepsPGDG(t *testing.T) {
	h := newReleaseHost(t, nobleNamed)
	pgdgOnHost(t, h, pgdgNoble)
	pgdgServer(t, nil, errors.New("offline")) // the check cannot ask; the run goes on
	var cfg string
	sr := &scriptRun{on: map[string]func(io.Writer, []string) int{
		"do-release-upgrade -c": func(w io.Writer, _ []string) int {
			fmt.Fprintln(w, "New release '26.04.1 LTS' available.")
			return 0
		},
		"do-release-upgrade -f DistUpgradeViewNonInteractive": func(w io.Writer, _ []string) int {
			b, _ := os.ReadFile(filepath.Join(ubuntuUpgradeOverrides, ubuntuOverrideName))
			cfg = string(b)
			h.setOS(t, "ID=ubuntu\nVERSION_ID=\"26.04\"\nVERSION_CODENAME=resolute\nPRETTY_NAME=\"Ubuntu 26.04.1 LTS\"\n")
			return 0
		},
	}}
	a, _ := releaseApplier(t, sr, looks("apt-get", "dpkg-query", "do-release-upgrade"), "26.04")
	st := a.Apply(context.Background())
	if st.State != RunRebooting {
		t.Fatalf("run = %+v", st)
	}
	if !strings.Contains(cfg, "Pockets=security,updates,proposed,backports,pgdg") ||
		!strings.Contains(cfg, "argus-pgdg-1=http://apt.postgresql.org/pub/repos/apt") {
		t.Errorf("override = %q", cfg)
	}
}

const libpqPercona = `libpq5:
  Installed: 2:15.8-1.jammy
  Candidate: 2:15.8-1.jammy
  Version table:
 *** 2:15.8-1.jammy 100
        100 /var/lib/dpkg/status
     18.1-1.pgdg24.04+1 500
        500 http://apt.postgresql.org/pub/repos/apt noble-pgdg/main amd64 Packages
     16.10-0ubuntu0.24.04.1 500
        500 http://id.archive.ubuntu.com/ubuntu noble-updates/main amd64 Packages
`

func TestLibpqAhead(t *testing.T) {
	inst, best, from := parseLibpqPolicy([]byte(libpqPercona))
	if inst != "2:15.8-1.jammy" || best != "18.1-1.pgdg24.04+1" || from != "apt.postgresql.org" {
		t.Errorf("parsed %q %q %q", inst, best, from)
	}
	// Installed from a source, as usual: nothing to say.
	usual := strings.Replace(libpqPercona, " *** 2:15.8-1.jammy 100\n        100 /var/lib/dpkg/status\n", "", 1)
	usual = strings.ReplaceAll(usual, "2:15.8-1.jammy", "18.1-1.pgdg24.04+1")
	usual = strings.Replace(usual, "     18.1-1.pgdg24.04+1 500\n", " *** 18.1-1.pgdg24.04+1 500\n        100 /var/lib/dpkg/status\n", 1)
	if inst, _, _ := parseLibpqPolicy([]byte(usual)); inst != "" {
		t.Errorf("sourced libpq5 flagged: %q\n%s", inst, usual)
	}
	if inst, _, _ := parseLibpqPolicy([]byte("libpq5:\n  Installed: (none)\n  Candidate: 18.1-1\n")); inst != "" {
		t.Errorf("not installed flagged")
	}
	sr := &scriptRun{on: map[string]func(io.Writer, []string) int{
		"apt-cache policy libpq5":                        func(w io.Writer, _ []string) int { io.WriteString(w, libpqPercona); return 0 },
		"dpkg-query -W -f ${db:Status-Abbrev} libpq-dev": func(w io.Writer, _ []string) int { io.WriteString(w, "ii "); return 0 },
	}}
	inst, best, _, pkgs := PackageChecker{Run: sr.run}.libpqAhead(context.Background())
	if inst != "2:15.8-1.jammy" || strings.Join(pkgs, " ") != "libpq5="+best+" libpq-dev="+best {
		t.Errorf("libpqAhead = %q %v", inst, pkgs)
	}
}

// Before the upgrade, the run puts the sourced libpq5 back, after a
// simulation that removes nothing.
func TestApplyReleaseFixesLibpq(t *testing.T) {
	h := newReleaseHost(t, nobleNamed)
	sr := &scriptRun{on: map[string]func(io.Writer, []string) int{
		"do-release-upgrade -c": func(w io.Writer, _ []string) int {
			fmt.Fprintln(w, "New release '26.04.1 LTS' available.")
			return 0
		},
		"apt-cache policy libpq5": func(w io.Writer, _ []string) int { io.WriteString(w, libpqPercona); return 0 },
		"apt-get -s -q -o Debug::NoLocking=1 --allow-downgrades install": func(w io.Writer, _ []string) int {
			fmt.Fprintln(w, "Inst libpq5 [2:15.8-1.jammy] (18.1-1.pgdg24.04+1 apt.postgresql.org [amd64])")
			return 0
		},
		"do-release-upgrade -f DistUpgradeViewNonInteractive": func(w io.Writer, _ []string) int {
			h.setOS(t, "ID=ubuntu\nVERSION_ID=\"26.04\"\nVERSION_CODENAME=resolute\nPRETTY_NAME=\"Ubuntu 26.04.1 LTS\"\n")
			return 0
		},
	}}
	a, _ := releaseApplier(t, sr, looks("apt-get", "dpkg-query", "do-release-upgrade"), "26.04")
	if st := a.Apply(context.Background()); st.State != RunRebooting {
		t.Fatalf("run = %+v", st)
	}
	if !sr.ran("apt-get -o DPkg::Lock::Timeout=120 -y -q --allow-downgrades -o Dpkg::Options::=--force-confold install libpq5=18.1-1.pgdg24.04+1") {
		t.Errorf("libpq5 not put back: %q", sr.calls)
	}

	// A put-back that would remove something is a person's call.
	h.setOS(t, nobleNamed)
	sr.on["apt-get -s -q -o Debug::NoLocking=1 --allow-downgrades install"] = func(w io.Writer, _ []string) int {
		fmt.Fprintln(w, "Remv postgresql-15 [15.8-1.jammy]")
		return 0
	}
	sr.calls = nil
	a, _ = releaseApplier(t, sr, looks("apt-get", "dpkg-query", "do-release-upgrade"), "26.04")
	st := a.Apply(context.Background())
	if st.State != RunFailed || !strings.Contains(st.Message, "would remove postgresql-15") ||
		sr.ran("do-release-upgrade -f") {
		t.Fatalf("run = %+v", st)
	}
}
