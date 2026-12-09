package agent

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
)

/*
What a cluster's databases use, through a major upgrade.

pg_upgradecluster recreates every extension a database has in the new
version. One the new version does not have stops it part way: on
2026-11-28 a dump of 17 main stopped at `CREATE EXTENSION "tds_fdw"` with
"extension "tds_fdw" is not available", and pg_upgradecluster removed the
new cluster and started 17 again. The check and the run look at what the
databases use, not only at which packages are installed:

  - an extension or preloaded library from a postgresql-17-* package needs
    the same package for the new version; one apt does not have stops the
    offer, naming the database that uses it;
  - one from another package (timescaledb-2-postgresql-17, say) needs that
    package with the new version in its name;
  - one installed by hand, from no package, needs a person to build it for
    the new version first;
  - a postgresql-17-* package nothing uses does not stop the offer: it is not
    carried over, and goes when 17 is removed.

When the newest PostgreSQL apt has lacks something a database uses, the
offer is the newest version that has everything, if there is one.

The run checks again once the new packages are in, before anything touches
the cluster: every extension the databases have and every library the
settings preload must be there for the new version.
*/

// pgFilesRoot is where the PostgreSQL files are looked for, "" for the
// server's own. Replaced in tests.
var pgFilesRoot = ""

// pgExtControl and pgLibFile are where a version keeps an extension's
// control file and a loadable library.
func pgExtControl(ver, ext string) string {
	return "/usr/share/postgresql/" + ver + "/extension/" + ext + ".control"
}

func pgLibFile(ver, lib string) string { return "/usr/lib/postgresql/" + ver + "/lib/" + lib + ".so" }

func pgHasFile(path string) bool {
	_, err := os.Stat(pgFilesRoot + path)
	return err == nil
}

// pgPackageFor is pkg's name for another major version: the version is
// replaced where it is a whole part of the name (postgresql-17-postgis-3,
// timescaledb-2-postgresql-17). "" when the name does not carry it.
func pgPackageFor(pkg, from, to string) string {
	parts := strings.Split(pkg, "-")
	hit := false
	for i, p := range parts {
		if p == from {
			parts[i], hit = to, true
		}
	}
	if !hit {
		return ""
	}
	return strings.Join(parts, "-")
}

// pgOwner is the installed package a file belongs to, "" for none.
func (c PackageChecker) pgOwner(ctx context.Context, path string) string {
	out, code, err := output(ctx, c.Run, nil, "dpkg-query", "-S", path)
	if err != nil || code != 0 {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "diversion ") {
			continue
		}
		name, _, ok := strings.Cut(line, ": ")
		if !ok {
			continue
		}
		name, _, _ = strings.Cut(strings.TrimSpace(name), ",")
		name, _, _ = strings.Cut(name, ":")
		return strings.TrimSpace(name)
	}
	return ""
}

// pgPackageUse says what of ver's databases and settings uses pkg, "" for
// nothing, and the program it installs, which Argus cannot tell is unused.
func pgPackageUse(pkg, ver string, exts map[string]string, libs map[string]bool) (why, program string) {
	for _, f := range packageFiles(pkg) {
		if m := rePgExtFile.FindStringSubmatch(f); m != nil && m[1] == ver {
			if db := exts[m[2]]; db != "" {
				return fmt.Sprintf("database %s uses its %s extension", db, m[2]), ""
			}
		}
		if m := rePgLibFile.FindStringSubmatch(f); m != nil && m[1] == ver && libs[m[2]] {
			return fmt.Sprintf("PostgreSQL %s preloads its %s library", ver, m[2]), ""
		}
		if program == "" && rePgProgram.MatchString(f) {
			program = f
		}
	}
	return "", program
}

// pgExtensionsFor works out the packages u needs for what the cluster's
// databases use, and what stands in the way. known is whether the cluster
// could be asked; without it, every installed extension package is taken as
// needed, as before.
func (c PackageChecker) pgExtensionsFor(ctx context.Context, u *PgUpgrade, installed map[string]string) {
	known, unasked, noBuild := c.pgExtensionPackagesFor(ctx, u, installed)
	noBuild = append(noBuild, c.pgCompanionsFor(ctx, u, installed, known)...)
	if len(noBuild) > 0 {
		// One reason, one list: the same sentence a dozen times over hid
		// that the cause was Argus not hearing from the cluster.
		u.Blockers = append(u.Blockers, fmt.Sprintf("%s; it cannot tell whether anything needs %s, which apt has "+
			"no PostgreSQL %s build of: %s. Check again once Argus can reach the cluster; packages no database uses "+
			"then stop being in the way", unasked, pluralThese(len(noBuild), "this package", "these packages"), u.To,
			strings.Join(noBuild, ", ")))
	}
}

// pgExtensionPackagesFor is pgExtensionsFor's part for the postgresql-<from>-*
// packages and what the databases use. When the cluster could not be asked,
// known is false, why says so, and noBuild are the packages apt has no new
// build of, which Argus then cannot tell are unused.
func (c PackageChecker) pgExtensionPackagesFor(ctx context.Context, u *PgUpgrade,
	installed map[string]string) (known bool, why string, noBuild []string) {
	from, to := u.From, u.To
	use := c.postgresUse(ctx)
	exts, known := use.extensions[from]
	libs := use.libraries[from]
	if use.unasked[from] != "" {
		known = false
	}
	if known {
		u.exts, u.libs = exts, libs
	}
	add := func(p string) {
		if !hasString(u.Packages, p) {
			u.Packages = append(u.Packages, p)
		}
	}
	can := func(p string) bool {
		_, have := installed[p]
		return have || c.aptCandidate(ctx, p) != ""
	}
	missing := func(why, want string) {
		u.missingFor = append(u.missingFor, want)
		u.Blockers = append(u.Blockers, fmt.Sprintf("%s, and apt has no %s for PostgreSQL %s yet. If it is no "+
			"longer needed, drop it from there first; otherwise wait until its maker ships it for %s", why, want, to, to))
	}

	// The installed postgresql-<from>-* packages apt has no <to> build of.
	for _, p := range pgVersionPackages(installed, from) {
		if p == "postgresql-"+from {
			continue
		}
		want := "postgresql-" + to + strings.TrimPrefix(p, "postgresql-"+from)
		if can(want) {
			add(want)
			continue
		}
		if !known {
			u.missingFor = append(u.missingFor, want)
			noBuild = append(noBuild, p)
			continue
		}
		why, program := pgPackageUse(p, from, exts, libs)
		switch {
		case why != "":
			missing(why+" (from "+p+")", want)
		case program != "":
			u.Unused = append(u.Unused, p)
			u.Blockers = append(u.Blockers, fmt.Sprintf("%s installs %s, which Argus cannot tell is unused, and apt "+
				"has no %s for PostgreSQL %s. If nothing needs it, remove it", p, program, want, to))
		default:
			u.Unused = append(u.Unused, p)
		}
	}
	if !known {
		why := use.unasked[from]
		if why == "" {
			why = fmt.Sprintf("Argus found no %s/%s/*/postgresql.conf, so it could not ask PostgreSQL %s what its "+
				"databases use", pgClusterDir, from, from)
		}
		return false, why, noBuild
	}

	// What the databases use that no postgresql-<from>-* package brought.
	type need struct{ what, file, newFile, who string }
	var needs []need
	for _, ext := range sortedKeys(exts) {
		if ext == "plpgsql" {
			continue
		}
		needs = append(needs, need{"the " + ext + " extension", pgExtControl(from, ext), pgExtControl(to, ext),
			"database " + exts[ext] + " uses"})
	}
	for _, lib := range sortedKeys(libs) {
		needs = append(needs, need{"the " + lib + " library", pgLibFile(from, lib), pgLibFile(to, lib),
			"PostgreSQL " + from + " preloads"})
	}
	for _, n := range needs {
		if pgHasFile(n.newFile) {
			continue
		}
		owner := c.pgOwner(ctx, n.file)
		switch {
		case owner == "postgresql-"+from || owner == "postgresql-contrib-"+from:
			// The server's own, which the new server brings.
		case strings.HasPrefix(owner, "postgresql-"+from+"-"):
			// Said above, with the package.
		case owner == "":
			u.missingFor = append(u.missingFor, n.what)
			u.Blockers = append(u.Blockers, fmt.Sprintf("%s %s, which was not installed with apt, so Argus cannot "+
				"install it for PostgreSQL %s. Build and install it for %s first, or drop it from there if it is no "+
				"longer needed", n.who, n.what, to, to))
		default:
			if want := pgPackageFor(owner, from, to); want != "" && can(want) {
				add(want)
			} else if want != "" {
				missing(n.who+" "+n.what+" (from "+owner+")", want)
			}
			// A package whose name has no version (one build for every
			// version) is checked by the run, once it is installed.
		}
	}
	return true, "", nil
}

// pgNotThere is what the cluster's databases use that the new version still
// lacks once its packages are in.
func (u PgUpgrade) pgNotThere() []string {
	var out []string
	for _, ext := range sortedKeys(u.exts) {
		if ext != "plpgsql" && !pgHasFile(pgExtControl(u.To, ext)) {
			out = append(out, fmt.Sprintf("the %s extension, which database %s uses", ext, u.exts[ext]))
		}
	}
	for _, lib := range sortedKeys(u.libs) {
		if !pgHasFile(pgLibFile(u.To, lib)) {
			out = append(out, fmt.Sprintf("the %s library, which PostgreSQL %s preloads", lib, u.From))
		}
	}
	return out
}

func pluralThese(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
