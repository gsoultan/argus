package agent

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for p, body := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func aptHas(pkg, ver string) func(io.Writer, []string) int {
	return func(w io.Writer, _ []string) int {
		if ver == "" {
			ver = "(none)"
		}
		fmt.Fprintf(w, "%s:\n  Installed: (none)\n  Candidate: %s\n", pkg, ver)
		return 0
	}
}

func say(s string, code int) func(io.Writer, []string) int {
	return func(w io.Writer, _ []string) int { fmt.Fprint(w, s); return code }
}

// tdsHost is the server of 2026-11-28: 17 main, whose athena_db_etl uses
// tds_fdw, with apt offering 18 (which has tds_fdw) and 19 (which has not).
func tdsHost(t *testing.T, extra map[string]func(io.Writer, []string) int) *scriptRun {
	const q = "runuser -u postgres -- psql -X -A -t -q -p 5432 -d "
	on := map[string]func(io.Writer, []string) int{
		"apt-cache pkgnames postgresql-":               say("postgresql-17\npostgresql-18\npostgresql-19\n", 0),
		"apt-cache policy postgresql-18":               aptHas("postgresql-18", "18.1-1.pgdg26.04+1"),
		"apt-cache policy postgresql-18-tds-fdw":       aptHas("postgresql-18-tds-fdw", "2.0.5-2.pgdg26.04+2"),
		"apt-cache policy postgresql-18-unused":        aptHas("postgresql-18-unused", ""),
		"apt-cache policy postgresql-19-tds-fdw":       aptHas("postgresql-19-tds-fdw", ""),
		"apt-cache policy postgresql-19-unused":        aptHas("postgresql-19-unused", ""),
		"apt-cache policy timescaledb-2-postgresql-18": aptHas("timescaledb-2-postgresql-18", "2.24.0~ubuntu26.04"),
		"apt-cache policy timescaledb-2-postgresql-19": aptHas("timescaledb-2-postgresql-19", ""),
		q + "postgres -c select '@', datname":          say("@|postgres\n@|athena_db_etl\n", 0),
		q + "postgres -c select '@', extname":          say("@|plpgsql\n", 0),
		q + "athena_db_etl -c select '@', extname":     say("@|plpgsql\n@|pg_trgm\n@|tds_fdw\n@|handmade\n", 0),
		q + "postgres -c select '@', string_agg":       say("@|pg_stat_statements,$libdir/timescaledb\n", 0),
		"dpkg-query -S /usr/share/postgresql/17/extension/pg_trgm.control": say(
			"postgresql-17: /usr/share/postgresql/17/extension/pg_trgm.control\n", 0),
		"dpkg-query -S /usr/share/postgresql/17/extension/tds_fdw.control": say(
			"postgresql-17-tds-fdw:amd64: /usr/share/postgresql/17/extension/tds_fdw.control\n", 0),
		"dpkg-query -S /usr/share/postgresql/17/extension/handmade.control": say(
			"dpkg-query: no path found matching pattern\n", 1),
		"dpkg-query -S /usr/lib/postgresql/17/lib/pg_stat_statements.so": say(
			"postgresql-17: /usr/lib/postgresql/17/lib/pg_stat_statements.so\n", 0),
		"dpkg-query -S /usr/lib/postgresql/17/lib/timescaledb.so": say(
			"timescaledb-2-postgresql-17: /usr/lib/postgresql/17/lib/timescaledb.so\n", 0),
	}
	for k, v := range extra {
		on[k] = v
	}
	sr := pgHost(t, "1048576", on)
	writeFiles(t, pgClusterDir, map[string]string{"17/main/postgresql.conf": "port = 5432\n"})
	writeFiles(t, dpkgInfoDir, map[string]string{
		"postgresql-17-tds-fdw:amd64.list": "/usr/share/postgresql/17/extension/tds_fdw.control\n" +
			"/usr/lib/postgresql/17/lib/tds_fdw.so\n",
		"postgresql-17-unused:amd64.list": "/usr/share/postgresql/17/extension/unusedext.control\n",
	})
	// handmade was built by hand for 18 too, not for 19.
	writeFiles(t, pgFilesRoot, map[string]string{"usr/share/postgresql/18/extension/handmade.control": ""})
	return sr
}

var tdsInstalled = pgInstalledOn("postgresql-17", "postgresql-17-tds-fdw", "postgresql-17-unused", "postgresql-client-19")

// 19 lacks what athena_db_etl uses, so the offer is 18, which has it, and
// says why.
func TestPostgresUpgradeFollowsTheExtensions(t *testing.T) {
	sr := tdsHost(t, nil)
	pu := pgChecker(sr).postgres(context.Background(), tdsInstalled)
	if pu == nil || pu.Upgrade == nil {
		t.Fatalf("postgres = %+v", pu)
	}
	u := pu.Upgrade
	if u.Expect() != "17/main:18" || len(u.Blockers) != 0 ||
		strings.Join(u.Packages, ",") != "postgresql-18,postgresql-18-tds-fdw,timescaledb-2-postgresql-18" {
		t.Fatalf("upgrade = %+v", u)
	}
	notes := strings.Join(u.Notes, "\n")
	if want := "PostgreSQL 19 is out, but it has no postgresql-19-tds-fdw, the handmade extension, " +
		"timescaledb-2-postgresql-19 yet, so this moves to 18"; !strings.Contains(notes, want) {
		t.Errorf("missing %q in %s", want, notes)
	}
	if strings.Join(u.Unused, ",") != "postgresql-17-unused" {
		t.Errorf("unused = %q", u.Unused)
	}
}

// After a release upgrade every connection warns that the database's
// collation version does not match, on the same output as the rows. The
// warning's words used to be read as database names, so the cluster could
// not be asked what it uses, and every extension package without a build
// for the new version blocked the upgrade, one near-identical line each,
// over a size that read as 0 ("1 MB"). The warning is not a row.
func TestPostgresUpgradeReadsPastConnectionWarnings(t *testing.T) {
	const warn = "WARNING:  database \"postgres\" has a collation version mismatch\n" +
		"DETAIL:  The database was created using collation version 2.39, but the operating system provides version 2.41.\n"
	const q = "runuser -u postgres -- psql -X -A -t -q -p 5432 -d "
	sr := tdsHost(t, map[string]func(io.Writer, []string) int{
		q + "postgres -c select '@', datname":      say(warn+"@|postgres\n@|athena_db_etl\n", 0),
		q + "postgres -c select '@', extname":      say(warn+"@|plpgsql\n", 0),
		q + "athena_db_etl -c select '@', extname": say(warn+"@|plpgsql\n@|pg_trgm\n@|tds_fdw\n@|handmade\n", 0),
		q + "postgres -c select '@', string_agg":   say(warn+"@|pg_stat_statements,$libdir/timescaledb\n", 0),
		"runuser -u postgres -- psql -X -A -t -q -p 5432 -d postgres -c select '@', (select sum": say(
			warn+"@|25165824|f|0||\n", 0),
	})
	u := pgChecker(sr).postgres(context.Background(), tdsInstalled).Upgrade
	if u == nil || u.Expect() != "17/main:18" || len(u.Blockers) != 0 || u.SizeBytes != 25165824 {
		t.Fatalf("upgrade = %+v", u)
	}
	if strings.Join(u.Unused, ",") != "postgresql-17-unused" {
		t.Errorf("unused = %q", u.Unused)
	}
}

// A cluster Argus cannot ask is one blocker that says why, with the
// packages in one list, not a line per package each telling a person to
// find out by hand what Argus could not.
func TestPostgresUpgradeUnaskedIsOneBlocker(t *testing.T) {
	const q = "runuser -u postgres -- psql -X -A -t -q -p 5432 -d "
	sr := tdsHost(t, map[string]func(io.Writer, []string) int{
		q + "athena_db_etl -c select '@', extname": say("psql: error: connection to server failed: FATAL:  too many "+
			"connections\n", 2),
		"apt-cache policy postgresql-18-tds-fdw": aptHas("postgresql-18-tds-fdw", ""),
		"apt-cache policy postgresql-18-unused":  aptHas("postgresql-18-unused", ""),
	})
	u := pgChecker(sr).postgres(context.Background(), tdsInstalled).Upgrade
	if u == nil {
		t.Fatal("no upgrade")
	}
	var mine []string
	for _, b := range u.Blockers {
		if strings.Contains(b, "postgresql-17-") {
			mine = append(mine, b)
		}
	}
	if len(mine) != 1 || !strings.Contains(mine[0], "could not ask database athena_db_etl on PostgreSQL 17") ||
		!strings.Contains(mine[0], "too many connections") ||
		!strings.HasSuffix(strings.SplitN(mine[0], "build of: ", 2)[1],
			"postgresql-17-tds-fdw, postgresql-17-unused. Check again once Argus can reach the cluster; packages no "+
				"database uses then stop being in the way") {
		t.Fatalf("blockers = %q", u.Blockers)
	}
	if len(u.Unused) != 0 {
		t.Errorf("unused = %q, but nothing is known to be unused", u.Unused)
	}
}

// When no version has everything, the newest is shown with what is missing,
// named by the database that uses it.
func TestPostgresUpgradeSaysWhoUsesIt(t *testing.T) {
	sr := tdsHost(t, map[string]func(io.Writer, []string) int{
		"apt-cache policy postgresql-18-tds-fdw": aptHas("postgresql-18-tds-fdw", ""),
	})
	u := pgChecker(sr).postgres(context.Background(), tdsInstalled).Upgrade
	if u == nil || u.To != "19" {
		t.Fatalf("upgrade = %+v", u)
	}
	all := strings.Join(u.Blockers, "\n")
	for _, want := range []string{
		"database athena_db_etl uses its tds_fdw extension (from postgresql-17-tds-fdw), and apt has no " +
			"postgresql-19-tds-fdw for PostgreSQL 19 yet",
		"database athena_db_etl uses the handmade extension, which was not installed with apt",
		"PostgreSQL 17 preloads the timescaledb library (from timescaledb-2-postgresql-17), and apt has no " +
			"timescaledb-2-postgresql-19",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in %s", want, all)
		}
	}
	if strings.Contains(all, "unused") || strings.Contains(all, "pg_trgm") || strings.Contains(all, "pg_stat_statements") {
		t.Errorf("blocked on something unused or the server's own: %s", all)
	}
}

// The run looks again once the packages are in, and stops before the
// cluster is touched when the new version still lacks something.
func TestApplyPostgresUpgradeChecksExtensionsFirst(t *testing.T) {
	sr := tdsHost(t, map[string]func(io.Writer, []string) int{
		"dpkg-query -W -f ${Package}\t${db:Status-Abbrev}\t${Version}\n postgresql*": say(
			"postgresql-17\tii \t17.12-1.pgdg26.04+1\npostgresql-17-tds-fdw\tii \t2.0.5-2.pgdg26.04+2\n"+
				"postgresql-17-unused\tii \t1-1.pgdg26.04+1\n", 0),
	})
	// The packages "installed" everything but tds_fdw.
	writeFiles(t, pgFilesRoot, map[string]string{
		"usr/share/postgresql/18/extension/pg_trgm.control": "",
		"usr/lib/postgresql/18/lib/pg_stat_statements.so":   "",
		"usr/lib/postgresql/18/lib/timescaledb.so":          "",
	})
	st := pgApplier(t, sr, PackagesPostgresUpgrade, "17/main:18").Apply(context.Background())
	if st.State == RunDone || !strings.Contains(st.Message, "PostgreSQL 18 was installed, but it still lacks the tds_fdw "+
		"extension, which database athena_db_etl uses; PostgreSQL 17 main was not touched") {
		t.Fatalf("run = %+v\n%q", st, sr.calls)
	}
	if !sr.ran("apt-get install -y") || sr.ran("pg_dropcluster") || sr.ran("pg_upgradecluster") {
		t.Errorf("calls = %q", sr.calls)
	}

	// With tds_fdw there, it goes on to the upgrade. postgresql-17-unused
	// has no 18 build and no database uses it, which pg_upgradecluster's
	// own package check would stop at, so it is told to go on without it.
	writeFiles(t, pgFilesRoot, map[string]string{"usr/share/postgresql/18/extension/tds_fdw.control": ""})
	sr.calls = nil
	pgApplier(t, sr, PackagesPostgresUpgrade, "17/main:18").Apply(context.Background())
	if !sr.ran("pg_upgradecluster -v 18 -m dump --force-packages 17 main") {
		t.Errorf("did not upgrade: %q", sr.calls)
	}
}

func TestPgPackageFor(t *testing.T) {
	for in, want := range map[string]string{
		"postgresql-17-postgis-3":     "postgresql-18-postgis-3",
		"timescaledb-2-postgresql-17": "timescaledb-2-postgresql-18",
		"pgbackrest":                  "",
		"postgresql-17-h3-17":         "postgresql-18-h3-18",
	} {
		if got := pgPackageFor(in, "17", "18"); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

// After 24.04 to 26.04 every database warns of a collation version
// mismatch: the check lists them, and the run rebuilds first and records
// the version only once that worked.
func TestPostgresCollationRebuild(t *testing.T) {
	fixed := false
	rows := func(w io.Writer, _ []string) int {
		fmt.Fprintln(w, "WARNING:  database \"postgres\" has a collation version mismatch")
		if !fixed {
			fmt.Fprint(w, "athena_db_etl|2.39|2.43\npostgres|2.39|2.43\ntemplate0|2.39|2.43\n")
		}
		return 0
	}
	reindex := 0
	sr := pgHost(t, "1048576", map[string]func(io.Writer, []string) int{
		"runuser -u postgres -- psql -X -A -t -q -p 5432 -d postgres -c select translate(datname": rows,
		"dpkg-query -W -f ${Package}\t${db:Status-Abbrev}\t${Version}\n postgresql*": say(
			"postgresql-17\tii \t17.12-1.pgdg26.04+1\n", 0),
		"runuser -u postgres -- /usr/lib/postgresql/17/bin/reindexdb -p 5432 --all --concurrently": func(io.Writer, []string) int {
			reindex++
			return 1
		},
	})
	pu := pgChecker(sr).postgres(context.Background(), pgInstalledOn("postgresql-17"))
	if pu == nil || len(pu.Collation) != 1 {
		t.Fatalf("postgres = %+v", pu)
	}
	col := pu.Collation[0]
	if col.Expect() != "17/main" || strings.Join(col.Databases, ",") != "athena_db_etl,postgres,template0" ||
		col.Recorded != "2.39" || col.Actual != "2.43" {
		t.Fatalf("collation = %+v", col)
	}

	// reindexdb fails: nothing is recorded, so the warning stays.
	st := pgApplier(t, sr, PackagesPostgresReindex, "17/main").Apply(context.Background())
	if st.State == RunDone || reindex != 1 || sr.ran("runuser -u postgres -- /usr/lib/postgresql/17/bin/psql") {
		t.Fatalf("run = %+v\n%q", st, sr.calls)
	}

	sr.on["runuser -u postgres -- /usr/lib/postgresql/17/bin/reindexdb -p 5432 --all --concurrently"] =
		func(io.Writer, []string) int { reindex++; fixed = true; return 0 }
	sr.calls = nil
	st = pgApplier(t, sr, PackagesPostgresReindex, "17/main").Apply(context.Background())
	if st.State != RunDone || !strings.Contains(st.Message, "recorded collation version 2.43 for athena_db_etl, "+
		"postgres, template0") || !sr.ran("runuser -u postgres -- /usr/lib/postgresql/17/bin/psql -X -q -p 5432 -d "+
		"postgres -c ALTER DATABASE \"athena_db_etl\" REFRESH COLLATION VERSION") {
		t.Fatalf("run = %+v\n%q", st, sr.calls)
	}
}
