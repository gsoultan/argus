package agent

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strings"
)

/*
The packages pg_upgradecluster itself asks for.

Since postgresql-common 269, pg_upgradecluster checks, before it touches
anything, that every package of the old version is there for the new one:
each installed or held package matching postgresql*-<old>*, but -dbgsym and
-doc ones and postgresql-contrib-*, with its first "-<old>" made "-<new>".
One missing stops it:

	postgresql-server-dev-17 is installed, but postgresql-server-dev-19 is missing
	1 package(s) from version 17 missing for version 19
	Install the missing packages and try pg_upgradecluster again. To ignore the issue, use --force-packages

That stopped a run on 2026-12-09, after the backup, over the headers for
building extensions: a package no database uses. The extension packages
(postgresql-17-*) were already followed; the rest of that pattern was not.

So Argus follows the same rule:

  - the check installs the new version of every such package apt has, as it
    does for the extensions;
  - one apt has no build of is either something a database uses (the
    extension check already stops the offer over it, naming the database),
    or something it does not: development headers, an unused language or
    extension package. Those stay installed for the old version, go when it
    is removed, and are said in the offer;
  - the run asks the same question again once the new packages are in. When
    what is still missing is only what the offer said it would leave behind,
    it passes --force-packages, and says so. Argus has by then checked the
    narrower thing pg_upgradecluster's package list stands for: every
    extension the databases have and every library they preload is there for
    the new version (pgNotThere). Anything else missing stops the run before
    the cluster is touched;
  - if pg_upgradecluster still stops at its package check, which leaves the
    cluster as it was, the run reads the packages it names, installs those
    apt has, and tries once more.
*/

// pgUpgradeclusterPattern is the dpkg pattern pg_upgradecluster lists a
// version's packages with.
func pgUpgradeclusterPattern(ver string) string { return "postgresql*-" + ver + "*" }

// pgCompanions are the installed packages pg_upgradecluster wants a new
// version of, each with that new version's name, as its pre_upgrade_check
// works them out.
func pgCompanions(installed map[string]string, from, to string) map[string]string {
	out := map[string]string{}
	for p := range installed {
		if ok, _ := path.Match(pgUpgradeclusterPattern(from), p); !ok {
			continue
		}
		if strings.Contains(p, "-dbgsym") || strings.Contains(p, "-doc") {
			continue
		}
		want := strings.Replace(p, "-"+from, "-"+to, 1)
		if strings.HasPrefix(want, "postgresql-contrib-") && !versionNewer("10", to) {
			continue
		}
		out[p] = want
	}
	return out
}

// pgNeverLoaded says whether pkg holds nothing a database can load: the
// headers for building extensions, and the documentation.
func pgNeverLoaded(pkg, ver string) bool {
	return pkg == "postgresql-server-dev-"+ver || pkg == "postgresql-doc-"+ver
}

// pgCompanionsFor adds what the extension check leaves out of
// pg_upgradecluster's list: postgresql-server-dev-17, postgresql-plperl-17
// and the like. postgresql-<from>-* packages are the extension check's. When
// the cluster could not be asked (known false), unsure are those apt has no
// new build of that a database might load.
func (c PackageChecker) pgCompanionsFor(ctx context.Context, u *PgUpgrade, installed map[string]string,
	known bool) (unsure []string) {
	from, to := u.From, u.To
	comp := pgCompanions(installed, from, to)
	for _, old := range sortedKeys(comp) {
		want := comp[old]
		if old == "postgresql-"+from || strings.HasPrefix(old, "postgresql-"+from+"-") || hasString(u.Packages, want) {
			continue
		}
		if _, have := installed[want]; have {
			continue
		}
		if c.aptCandidate(ctx, want) != "" {
			u.Packages = append(u.Packages, want)
			continue
		}
		// No build for the new version. Whether a database needs it is the
		// extension check's to say: it looks at what the databases use and
		// which package each came from, this one included.
		if !known && !pgNeverLoaded(old, from) {
			u.missingFor = append(u.missingFor, want)
			unsure = append(unsure, old)
			continue
		}
		if hasString(u.missingFor, want) {
			continue
		}
		if why := pgCompanionUse(old, from, u.exts, u.libs); why != "" {
			u.missingFor = append(u.missingFor, want)
			u.Blockers = append(u.Blockers, fmt.Sprintf("%s (from %s), and apt has no %s for PostgreSQL %s yet. If "+
				"it is no longer needed, drop it from there first; otherwise wait until it is shipped for %s", why, old,
				want, to, to))
			continue
		}
		u.leftBehind = append(u.leftBehind, old)
	}
	if len(u.leftBehind) > 0 {
		u.Notes = append(u.Notes, fmt.Sprintf("apt has no PostgreSQL %s build of %s, and nothing the databases use "+
			"comes from %s, so the upgrade goes on without %s: %s stays installed for %s and goes when %s is "+
			"removed. pg_upgradecluster is told so with --force-packages, after Argus has checked that every "+
			"extension and library the databases use is there for %s", to, strings.Join(u.leftBehind, ", "),
			pluralThese(len(u.leftBehind), "it", "them"), pluralThese(len(u.leftBehind), "it", "them"),
			pluralThese(len(u.leftBehind), "it", "they"), from, from, to))
	}
	return unsure
}

// pgCompanionUse says what of ver's databases uses pkg, "" for nothing: an
// extension or preloaded library it ships, or a library named for an
// extension a database has, as a procedural language's is (plperl.so).
func pgCompanionUse(pkg, ver string, exts map[string]string, libs map[string]bool) string {
	if why, _ := pgPackageUse(pkg, ver, exts, libs); why != "" {
		return why
	}
	for _, f := range packageFiles(pkg) {
		if m := rePgLibFile.FindStringSubmatch(f); m != nil && m[1] == ver && exts[m[2]] != "" {
			return fmt.Sprintf("database %s uses its %s extension", exts[m[2]], m[2])
		}
	}
	return ""
}

// pgMayLeave are the packages of the old version the run may go on without:
// what the offer said would stay behind, and the extension packages no
// database uses.
func (u PgUpgrade) pgMayLeave() []string {
	return append(append([]string{}, u.leftBehind...), u.Unused...)
}

// pgPackageGap is what pg_upgradecluster's package check would still find
// missing, as old package to new: installed is read again, with what the
// run just installed counted in.
func pgPackageGap(installed map[string]string, up PgUpgrade) map[string]string {
	have := map[string]string{}
	for k, v := range installed {
		have[k] = v
	}
	for _, p := range up.Packages {
		if _, ok := have[p]; !ok {
			have[p] = "installed by this run"
		}
	}
	gap := map[string]string{}
	for old, want := range pgCompanions(have, up.From, up.To) {
		if _, ok := have[want]; !ok {
			gap[old] = want
		}
	}
	return gap
}

var (
	rePgUpgradeMissing = regexp.MustCompile(`(?m)^(\S+) is installed, but (\S+) is missing\s*$`)
	reDebPackage       = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]{1,127}$`)
)

const pgPreUpgradeFailed = "pg_upgradecluster pre-upgrade checks failed"

// pgUpgradeclusterMissing reads the packages pg_upgradecluster's package
// check names, old to new, when that check is what stopped it. nil when it
// stopped for anything else.
func pgUpgradeclusterMissing(out []byte) map[string]string {
	if !bytes.Contains(out, []byte(pgPreUpgradeFailed)) {
		return nil
	}
	got := map[string]string{}
	for _, m := range rePgUpgradeMissing.FindAllSubmatch(out, -1) {
		old, want := string(m[1]), string(m[2])
		if reDebPackage.MatchString(old) && reDebPackage.MatchString(want) {
			got[old] = want
		}
	}
	if len(got) == 0 {
		return nil
	}
	return got
}

// pgCloseGap installs what apt has of gap and says what is left: may are the
// packages the run may go on without (with --force-packages), stray the
// ones it may not. A failed install is err.
func (a *PackageApplier) pgCloseGap(ctx context.Context, c PackageChecker, up PgUpgrade,
	gap map[string]string) (may, stray []string, err error) {
	var get []string
	for _, old := range sortedKeys(gap) {
		want := gap[old]
		switch {
		case hasString(up.pgMayLeave(), old):
			may = append(may, old)
		case c.aptCandidate(ctx, want) != "":
			get = append(get, want)
		default:
			stray = append(stray, old)
		}
	}
	if len(get) > 0 {
		a.update(func(s *PackageRunStatus) {
			s.Step, s.Message = "install", "installing what pg_upgradecluster also wants: "+strings.Join(get, ", ")
		})
		args := append(append([]string{"install", "-y", "-o", "Dpkg::Options::=--force-confdef",
			"-o", "Dpkg::Options::=--force-confold"}, aptLock...), get...)
		if code, rerr := a.Run(ctx, a.lw, aptEnv, "apt-get", args...); rerr != nil || code != 0 {
			return may, stray, fmt.Errorf("installing %s failed (exit %d%s)", strings.Join(get, ", "), code,
				errSuffix(rerr))
		}
	}
	sort.Strings(may)
	return may, stray, nil
}

// pgUpgradecluster runs pg_upgradecluster, passing --force-packages when
// force is set, and keeps what it says for reading.
func (a *PackageApplier) pgUpgradecluster(ctx context.Context, up PgUpgrade, force bool) ([]byte, int, error) {
	args := []string{"-v", up.To, "-m", up.Method}
	if force {
		args = append(args, "--force-packages")
	}
	args = append(args, up.From, up.Cluster)
	var buf bytes.Buffer
	code, err := a.Run(ctx, io.MultiWriter(a.lw, &buf), nil, "pg_upgradecluster", args...)
	return buf.Bytes(), code, err
}

// pgLeftLine is the run log's line on going on without some packages.
func pgLeftLine(may []string, to string) string {
	return fmt.Sprintf("argus: apt has no PostgreSQL %s build of %s, and nothing the databases use comes from %s; "+
		"passing --force-packages so pg_upgradecluster goes on without %s", to, strings.Join(may, ", "),
		pluralThese(len(may), "it", "them"), pluralThese(len(may), "it", "them"))
}

// pgStrayMessage says which packages stop the run, and why.
func pgStrayMessage(stray []string, gap map[string]string, to string) string {
	var parts []string
	for _, old := range stray {
		parts = append(parts, fmt.Sprintf("%s (apt has no %s)", old, gap[old]))
	}
	return fmt.Sprintf("pg_upgradecluster wants every PostgreSQL package of the old version for %s too, and apt "+
		"has none for %s. Argus cannot tell these are safe to leave behind", to, strings.Join(parts, ", "))
}
