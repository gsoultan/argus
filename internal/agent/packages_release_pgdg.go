package agent

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

/*
apt.postgresql.org ("PGDG") through an Ubuntu release upgrade.

do-release-upgrade turns off every apt source it does not know ("disabled
(unknown mirror)" in its log), apt.postgresql.org among them. Everything
installed from it is then offered by no source for the new release, and
the upgrader refuses to remove PostgreSQL packages (its deny list matches
postgresql-NN-*), so on a server with an extension Ubuntu does not ship
(postgresql-18-mobilitydb, say) it stops before upgrading anything.

Argus keeps the source for the run instead. Its argus.cfg tells the
upgrader apt.postgresql.org is a mirror it may keep ([ThirdPartyMirrors])
and that -pgdg is a pocket like -updates ([Sources] Pockets), so the
upgrader moves noble-pgdg to resolute-pgdg itself, checks the new suite's
Release file is there, and turns the entry off only if it is not.

Before the run the check asks apt.postgresql.org whether it serves the new
release, and which of the PostgreSQL packages installed from it it has
there. What it does not have would stop the upgrade: those are said as a
blocker, and the ones nothing uses go into the stranded list, which the
console offers to remove.
*/

// ubuntuCodenames names Ubuntu's releases by VERSION_ID, for the suite an
// upgrade lands on; a release not here is not checked ahead.
var ubuntuCodenames = map[string]string{
	"22.04": "jammy", "22.10": "kinetic", "23.04": "lunar", "23.10": "mantic", "24.04": "noble",
	"24.10": "oracular", "25.04": "plucky", "25.10": "questing", "26.04": "resolute",
}

// upgraderPockets is the upgrader's own [Sources] Pockets. Argus's list
// replaces it, so it starts from it.
const upgraderPockets = "security,updates,proposed,backports"

// pgdgKept is the enabled apt.postgresql.org entries naming the release the
// server is on: the ones the upgrader would turn off.
func pgdgKept(from string) []pgdgEntry {
	if from == "" {
		return nil
	}
	var out []pgdgEntry
	for _, e := range pgdgEntries() {
		if e.enabled && pgdgSuiteFits(e.suites, from) {
			out = append(out, e)
		}
	}
	return out
}

// ubuntuOverrideFor is argus.cfg for this server: ubuntuOverride, plus what
// keeps apt.postgresql.org and the database vendors' sources on through the
// upgrade when the server has them (packages_release_vendors.go).
func ubuntuOverrideFor(from string) string {
	kept := pgdgKept(from)
	vendors := vendorMirrors(from)
	if len(kept) == 0 && len(vendors) == 0 {
		return ubuntuOverride
	}
	pockets := strings.Split(upgraderPockets, ",")
	var uris []string
	for _, e := range kept {
		for _, s := range e.suites {
			if p := strings.TrimPrefix(s, from+"-"); p != s && !hasString(pockets, p) {
				pockets = append(pockets, p)
			}
		}
		if u := strings.TrimRight(e.uri, "/"); !hasString(uris, u) {
			uris = append(uris, u)
		}
	}
	var b strings.Builder
	b.WriteString(ubuntuOverride)
	if len(kept) > 0 {
		b.WriteString("\n# apt.postgresql.org stays on: it is moved to the new release's -pgdg suite, as -updates is,\n" +
			"# and turned off only if it does not serve that release.\n[Sources]\nPockets=")
		b.WriteString(strings.Join(pockets, ","))
		b.WriteString("\n")
	}
	if len(vendors) > 0 {
		b.WriteString("\n# Database vendors' sources stay on too, moved to the new release's suite, and turned off\n" +
			"# only if the vendor does not serve it.\n")
	}
	b.WriteString("\n[ThirdPartyMirrors]\n")
	for i, u := range uris {
		fmt.Fprintf(&b, "argus-pgdg-%d=%s\n", i+1, u)
	}
	for i, u := range vendors {
		fmt.Fprintf(&b, "argus-db-%d=%s\n", i+1, u)
	}
	return b.String()
}

// pgdgFetch gets a file from apt.postgresql.org: its body and HTTP status.
// Replaced in tests.
var pgdgFetch = func(ctx context.Context, url string) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	return b, resp.StatusCode, err
}

// pgdgIndexCache keeps the package names of a suite by its Release file, so
// each check downloads the lists only when apt.postgresql.org changed them.
var pgdgIndexCache = struct {
	sync.Mutex
	m map[string]pgdgIndex
}{m: map[string]pgdgIndex{}}

type pgdgIndex struct {
	release [32]byte
	names   map[string]bool
}

// pgdgSuite is what apt.postgresql.org serves of one suite: whether it does
// at all, and the package names in the components and architecture asked.
// An error is apt.postgresql.org not answering, which says nothing.
func pgdgSuite(ctx context.Context, uri, suite string, comps []string, arch string) (served bool, names map[string]bool, err error) {
	base := strings.TrimRight(uri, "/") + "/dists/" + suite
	rel, code, err := pgdgFetch(ctx, base+"/Release")
	switch {
	case err != nil:
		return false, nil, err
	case code == http.StatusNotFound:
		return false, nil, nil
	case code != http.StatusOK:
		return false, nil, fmt.Errorf("%s/Release: HTTP %d", base, code)
	}
	key := base + " " + strings.Join(comps, ",") + " " + arch
	sum := sha256.Sum256(rel)
	pgdgIndexCache.Lock()
	c, ok := pgdgIndexCache.m[key]
	pgdgIndexCache.Unlock()
	if ok && c.release == sum {
		return true, c.names, nil
	}
	names = map[string]bool{}
	for _, comp := range comps {
		got := false
		for _, f := range []string{"Packages.gz", "Packages"} {
			b, code, err := pgdgFetch(ctx, base+"/"+comp+"/binary-"+arch+"/"+f)
			if err != nil {
				return true, nil, err
			}
			if code != http.StatusOK {
				continue
			}
			if f == "Packages.gz" {
				zr, err := gzip.NewReader(bytes.NewReader(b))
				if err != nil {
					continue
				}
				if b, err = io.ReadAll(io.LimitReader(zr, 1<<30)); err != nil {
					continue
				}
			}
			for n := range packageNames(b) {
				names[n] = true
			}
			got = true
			break
		}
		if !got {
			return true, nil, fmt.Errorf("%s has no package list for %s on %s", base, comp, arch)
		}
	}
	pgdgIndexCache.Lock()
	pgdgIndexCache.m[key] = pgdgIndex{release: sum, names: names}
	pgdgIndexCache.Unlock()
	return true, names, nil
}

// packageNames reads an apt Packages file's Package: fields.
func packageNames(b []byte) map[string]bool {
	out := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		if n, ok := strings.CutPrefix(sc.Text(), "Package:"); ok {
			out[strings.TrimSpace(n)] = true
		}
	}
	return out
}

// pgdgInstalled is what is installed from apt.postgresql.org, by its
// version ("1.2.0-1.pgdg24.04+1"), for this architecture or none.
func (c PackageChecker) pgdgInstalled(ctx context.Context, arch string) []string {
	b, code, err := output(ctx, c.Run, nil, "dpkg-query", "-W", "-f", "${Package}\t${Architecture}\t${Version}\t${db:Status-Abbrev}\n")
	if err != nil || code != 0 {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 4 || !strings.HasPrefix(f[3], "ii") || !strings.Contains(f[2], "pgdg") {
			continue
		}
		if f[1] != arch && f[1] != "all" {
			continue
		}
		out = append(out, f[0])
	}
	return sortedUnique(out)
}

// pgdgCoreName is a package of PostgreSQL itself, which Ubuntu ships for
// its own major version too.
func pgdgCoreName(p string) bool {
	m := rePgVersioned.FindStringSubmatch(p)
	if m == nil {
		return false
	}
	rest := strings.TrimPrefix(p, "postgresql-")
	for _, pre := range []string{"client-", "server-dev-", "plperl-", "plpython3-", "pltcl-"} {
		rest = strings.TrimPrefix(rest, pre)
	}
	return rest == m[1] || rest == m[1]+"-jit" || rest == m[1]+"-contrib"
}

// pgdgRelease is what apt.postgresql.org means for an upgrade from one
// Ubuntu release to the next: a blocker when it lacks PostgreSQL packages
// installed from it, and those packages, for the stranded list.
func (c PackageChecker) pgdgRelease(ctx context.Context, from, to, toName string) (blocker string, missing []string) {
	kept := pgdgKept(ubuntuCodenames[from])
	toCode := ubuntuCodenames[to]
	if len(kept) == 0 || toCode == "" {
		return "", nil
	}
	ab, code, err := output(ctx, c.Run, nil, "dpkg", "--print-architecture")
	arch := strings.TrimSpace(string(ab))
	if err != nil || code != 0 || arch == "" {
		return "", nil
	}
	installed := c.pgdgInstalled(ctx, arch)
	var protected []string
	for _, p := range installed {
		if reUpgraderDenied.MatchString(p) {
			protected = append(protected, p)
		}
	}
	if len(protected) == 0 {
		return "", nil
	}
	e := kept[0]
	comps := e.comps
	if len(comps) == 0 {
		comps = []string{"main"}
	}
	suite := toCode + "-pgdg"
	served, names, err := pgdgSuite(ctx, e.uri, suite, comps, arch)
	if err != nil {
		// Not knowing is not a reason to stop: the upgrader checks again.
		return "", nil
	}
	if !served {
		for _, p := range protected {
			if !pgdgCoreName(p) {
				missing = append(missing, p)
			}
		}
		if len(missing) == 0 {
			return "", nil
		}
		return fmt.Sprintf("apt.postgresql.org does not serve %s yet (it has no %s suite), and %d PostgreSQL "+
			"package%s installed from it (%s) would be left with no source. Ubuntu's upgrader stops rather than remove "+
			"%s. Wait until apt.postgresql.org publishes %s, or remove the ones nothing uses (below) and Check for updates",
			toName, suite, len(missing), plural(len(missing)), listSome(missing, 6), itOrThem(len(missing)), suite), missing
	}
	for _, p := range protected {
		if !names[p] {
			missing = append(missing, p)
		}
	}
	if len(missing) == 0 {
		return "", nil
	}
	return fmt.Sprintf("apt.postgresql.org's %s has no version of %d PostgreSQL package%s installed here (%s), "+
		"and Ubuntu's upgrader stops rather than remove %s. Remove the ones nothing uses (below) and Check for "+
		"updates; for one a database uses, wait until apt.postgresql.org publishes it for this release",
		suite, len(missing), plural(len(missing)), listSome(missing, 6), itOrThem(len(missing))), missing
}

func listSome(l []string, n int) string {
	if len(l) <= n {
		return strings.Join(l, ", ")
	}
	s := append([]string{}, l[:n]...)
	sort.Strings(s)
	return strings.Join(s, ", ") + fmt.Sprintf(" and %d more", len(l)-n)
}

func itOrThem(n int) string {
	if n == 1 {
		return "it"
	}
	return "them"
}

// libpqAhead is libpq5 installed in a version no source offers, ahead of
// every version a source does, which apt therefore never replaces: best is
// the sourced version to go back to, from its host, and pkgs the apt-get
// arguments that do it (libpq-dev with it, when installed). A leftover from
// another vendor's build (Percona's 2:15.8-1.jammy, its epoch above any
// PGDG or Ubuntu version) does that: psql from a newer PostgreSQL fails
// against it ("undefined symbol: PQsendPipelineSync"), and the upgrader
// cannot move it without a downgrade, which it does not do.
func (c PackageChecker) libpqAhead(ctx context.Context) (installed, best, from string, pkgs []string) {
	b, code, err := output(ctx, c.Run, aptEnv, "apt-cache", "policy", "libpq5")
	if err != nil || code != 0 {
		return "", "", "", nil
	}
	installed, best, from = parseLibpqPolicy(b)
	if installed == "" || best == "" {
		return "", "", "", nil
	}
	pkgs = []string{"libpq5=" + best}
	if s, code, err := output(ctx, c.Run, nil, "dpkg-query", "-W", "-f", "${db:Status-Abbrev}", "libpq-dev"); err == nil &&
		code == 0 && strings.HasPrefix(string(s), "ii") {
		pkgs = append(pkgs, "libpq-dev="+best)
	}
	return installed, best, from, pkgs
}

// fixLibpq puts the sourced libpq5 back before a release upgrade, when the
// installed one is ahead of every source (libpqAhead). It simulates first
// and goes on only if nothing would be removed.
func (a *PackageApplier) fixLibpq(ctx context.Context) error {
	installed, best, from, pkgs := a.libpqAhead(ctx)
	if installed == "" {
		return nil
	}
	by := "sudo apt-get install --allow-downgrades " + strings.Join(pkgs, " ")
	fmt.Fprintf(a.lw, "argus: libpq5 %s is from no apt source and ranks above %s's %s, so apt never replaces it "+
		"and newer psql fails against it; putting %s back\n", installed, from, best, best)
	a.update(func(s *PackageRunStatus) {
		s.Step, s.Message = "libpq", "putting "+from+"'s libpq5 "+best+" back in place of "+installed
	})
	stop := func(why string) error {
		msg := fmt.Sprintf("not upgraded, nothing was changed: libpq5 %s is from no apt source and ranks above "+
			"%s's %s, and %s. Run `%s` on the server, then Check for updates and ask again", installed, from, best,
			why, by)
		return &outcomeError{msg: msg, outcome: RunOutcome{Changed: ChangedNo, Why: why, Next: againSteps}}
	}
	args := append([]string{"-s", "-q", "-o", "Debug::NoLocking=1", "--allow-downgrades", "install"}, pkgs...)
	b, code, err := output(ctx, a.Run, aptEnv, "apt-get", args...)
	if err != nil || code != 0 {
		return stop("apt-get could not work out putting it back: " + tail(b, 300))
	}
	if sim := parseAptFullSimulate(b); len(sim.Remove) > 0 {
		return stop("putting it back would remove " + strings.Join(sim.Remove, ", "))
	}
	opts := append(append([]string{}, aptLock...), "-y", "-q", "--allow-downgrades", "-o",
		"Dpkg::Options::=--force-confold", "install")
	code, err = a.Run(ctx, a.lw, aptEnv, "apt-get", append(opts, pkgs...)...)
	a.lw.Flush()
	if err != nil {
		return err
	}
	if code != 0 {
		return a.aptPartWay(ctx, "apt-get install libpq5", code, nil, nil, "/var/log/apt/term.log", "")
	}
	a.caughtUp += len(pkgs)
	return nil
}

// parseLibpqPolicy reads apt-cache policy for one package: the installed
// version when only dpkg's status offers it, and the version sources offer
// that apt would pick if it were gone (the first listed), with its host.
func parseLibpqPolicy(b []byte) (installed, best, bestFrom string) {
	inst, ver := "", ""
	sourced := map[string]string{}
	var order []string
	localOnly := map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "Installed:"):
			inst = strings.TrimSpace(strings.TrimPrefix(t, "Installed:"))
		case strings.HasPrefix(t, "Candidate:"), strings.HasPrefix(t, "Version table:"), t == "",
			!strings.HasPrefix(line, " "):
		default:
			f := strings.Fields(strings.TrimPrefix(t, "*** "))
			if len(f) == 2 && !strings.Contains(f[1], "/") && !strings.Contains(f[1], ":") {
				ver = f[0]
				localOnly[ver] = true
				continue
			}
			if ver == "" || len(f) < 2 {
				continue
			}
			if f[1] == "/var/lib/dpkg/status" {
				continue
			}
			localOnly[ver] = false
			if _, ok := sourced[ver]; !ok {
				host := f[1]
				if u, err := url.Parse(f[1]); err == nil && u.Host != "" {
					host = u.Host
				}
				sourced[ver] = host
				order = append(order, ver)
			}
		}
	}
	if inst == "" || inst == "(none)" || !localOnly[inst] || len(order) == 0 {
		return "", "", ""
	}
	return inst, order[0], sourced[order[0]]
}
