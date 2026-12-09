package agent

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
)

// What pg_upgradecluster printed on 2026-12-09, after Argus had backed the
// cluster up and installed postgresql-19 and postgresql-19-tds-fdw.
const pgPackageCheckFailed = "postgresql-19 is already the newest version (19.0-2.pgdg26.04+1).\n" +
	"0 upgraded, 0 newly installed, 0 to remove and 27 not upgraded.\n" +
	"Error: pg_upgradecluster pre-upgrade checks failed\n" +
	"postgresql-server-dev-17 is installed, but postgresql-server-dev-19 is missing\n" +
	"1 package(s) from version 17 missing for version 19\n" +
	"Install the missing packages and try pg_upgradecluster again. To ignore the issue, use --force-packages\n"

// The list is pg_upgradecluster's own (postgresql-common 297): the pattern
// postgresql*-17*, -dbgsym and -doc left out, contrib merged into the server
// from 10, and the first "-17" made "-19".
func TestPgCompanions(t *testing.T) {
	got := pgCompanions(pgInstalledOn("postgresql-17", "postgresql-17-tds-fdw", "postgresql-server-dev-17",
		"postgresql-plperl-17", "postgresql-client-17", "postgresql-doc-17", "postgresql-17-dbgsym",
		"postgresql-contrib-17", "postgresql-common", "postgresql-client-common", "postgresql-16",
		"timescaledb-2-postgresql-17", "libpq5"), "17", "19")
	want := map[string]string{
		"postgresql-17":            "postgresql-19",
		"postgresql-17-tds-fdw":    "postgresql-19-tds-fdw",
		"postgresql-server-dev-17": "postgresql-server-dev-19",
		"postgresql-plperl-17":     "postgresql-plperl-19",
		"postgresql-client-17":     "postgresql-client-19",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("companions = %v, want %v", got, want)
	}
}

func TestPgUpgradeclusterMissing(t *testing.T) {
	got := pgUpgradeclusterMissing([]byte(pgPackageCheckFailed))
	if fmt.Sprint(got) != "map[postgresql-server-dev-17:postgresql-server-dev-19]" {
		t.Errorf("missing = %v", got)
	}
	// Another failure is not read as one about packages, even with the same
	// words further up in someone's data.
	if got := pgUpgradeclusterMissing([]byte("x is installed, but y is missing\nError: could not connect\n")); got != nil {
		t.Errorf("missing = %v from another failure", got)
	}
	// Names are only ever package names.
	if got := pgUpgradeclusterMissing([]byte("Error: " + pgPreUpgradeFailed + "\n" +
		"postgresql-x-17 is installed, but $(reboot) is missing\n")); got != nil {
		t.Errorf("missing = %v", got)
	}
}

// devHost is the server of 2026-12-09: 17 main with the headers for
// building extensions installed, apt offering 19.
func devHost(t *testing.T, dev19 bool, extra map[string]func(io.Writer, []string) int) (*scriptRun, *int) {
	upgrades := 0
	upgraded := false
	listing := func(w io.Writer, _ []string) int {
		if upgraded {
			fmt.Fprint(w, "17 main 5433 down postgres /a /b\n19 main 5432 online postgres /c /d\n")
		} else {
			fmt.Fprint(w, lsclusters17)
		}
		return 0
	}
	candidate := ""
	if dev19 {
		candidate = "19.0-2.pgdg26.04+1"
	}
	on := map[string]func(io.Writer, []string) int{
		"pg_lsclusters --no-header": listing,
		"dpkg-query -W -f ${Package}\t${db:Status-Abbrev}\t${Version}\n postgresql*": say(
			"postgresql-17\tii \t17.12-1.pgdg26.04+1\npostgresql-server-dev-17\tii \t17.12-1.pgdg26.04+1\n"+
				"postgresql-client-19\tii \t19.0-2.pgdg26.04+1\n", 0),
		"apt-cache policy postgresql-server-dev-19":              aptHas("postgresql-server-dev-19", candidate),
		"pg_upgradecluster":                                      func(io.Writer, []string) int { upgrades++; upgraded = true; return 0 },
		"runuser -u postgres -- /usr/lib/postgresql/19/bin/psql": say("PostgreSQL 19.0 on x86_64-pc-linux-gnu\n", 0),
	}
	for k, v := range extra {
		on[k] = v
	}
	sr := pgHost(t, "1024", on)
	return sr, &upgrades
}

var devInstalled = pgInstalledOn("postgresql-17", "postgresql-server-dev-17", "postgresql-client-19")

// The headers for 19 are installed with the server, so pg_upgradecluster's
// package check has nothing to stop at.
func TestPostgresUpgradeBringsTheHeaders(t *testing.T) {
	sr, upgrades := devHost(t, true, nil)
	u := pgChecker(sr).postgres(context.Background(), devInstalled).Upgrade
	if u == nil || len(u.Blockers) != 0 || strings.Join(u.Packages, ",") != "postgresql-19,postgresql-server-dev-19" {
		t.Fatalf("upgrade = %+v", u)
	}
	st := pgApplier(t, sr, PackagesPostgresUpgrade, "17/main:19").Apply(context.Background())
	if st.State != RunDone || *upgrades != 1 {
		t.Fatalf("run = %+v\n%q", st, sr.calls)
	}
	if !sr.ran("apt-get install -y -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold "+
		"-o DPkg::Lock::Timeout=120 postgresql-19 postgresql-server-dev-19") ||
		!sr.ran("pg_upgradecluster -v 19 -m dump 17 main") {
		t.Errorf("calls = %q", sr.calls)
	}
}

// Without a 19 build of the headers, which no database loads, the offer
// says they stay behind, and the run tells pg_upgradecluster to go on.
func TestPostgresUpgradeLeavesTheHeadersBehind(t *testing.T) {
	sr, _ := devHost(t, false, nil)
	u := pgChecker(sr).postgres(context.Background(), devInstalled).Upgrade
	if u == nil || len(u.Blockers) != 0 || strings.Join(u.Packages, ",") != "postgresql-19" {
		t.Fatalf("upgrade = %+v", u)
	}
	if notes := strings.Join(u.Notes, "\n"); !strings.Contains(notes, "apt has no PostgreSQL 19 build of "+
		"postgresql-server-dev-17, and nothing the databases use comes from it") {
		t.Errorf("notes = %s", notes)
	}
	st := pgApplier(t, sr, PackagesPostgresUpgrade, "17/main:19").Apply(context.Background())
	if st.State != RunDone || !sr.ran("pg_upgradecluster -v 19 -m dump --force-packages 17 main") {
		t.Fatalf("run = %+v\n%q", st, sr.calls)
	}
}

// When pg_upgradecluster's check names a package Argus did not foresee, the
// run installs it and tries once more: the check runs before anything is
// touched, so the cluster is as it was.
func TestApplyPostgresUpgradeRetriesThePackageCheck(t *testing.T) {
	for _, tc := range []struct {
		name    string
		apt     string
		retried bool
	}{
		{"apt has it", "19.0-2.pgdg26.04+1", true},
		{"apt has not", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := true
			sr, upgrades := devHost(t, true, map[string]func(io.Writer, []string) int{
				"apt-cache policy postgresql-mystery-19": aptHas("postgresql-mystery-19", tc.apt),
			})
			sr.on["pg_upgradecluster"] = func(w io.Writer, _ []string) int {
				*upgrades++
				if first {
					first = false
					fmt.Fprint(w, strings.ReplaceAll(pgPackageCheckFailed, "server-dev", "mystery"))
					return 1
				}
				sr.on["pg_lsclusters --no-header"] = say("17 main 5433 down postgres /a /b\n"+
					"19 main 5432 online postgres /c /d\n", 0)
				return 0
			}
			st := pgApplier(t, sr, PackagesPostgresUpgrade, "17/main:19").Apply(context.Background())
			if !tc.retried {
				if st.State == RunDone || *upgrades != 1 || st.Outcome == nil || st.Outcome.Changed != ChangedYes ||
					!strings.Contains(st.Message, "postgresql-mystery-17 (apt has no postgresql-mystery-19)") ||
					!strings.HasSuffix(st.Message, "PostgreSQL 17 main was not touched") {
					t.Fatalf("run = %+v\n%q", st, sr.calls)
				}
				return
			}
			if st.State != RunDone || *upgrades != 2 || !sr.ran("apt-get install -y -o Dpkg::Options::=--force-confdef "+
				"-o Dpkg::Options::=--force-confold -o DPkg::Lock::Timeout=120 postgresql-mystery-19") {
				t.Fatalf("run = %+v\n%q", st, sr.calls)
			}
		})
	}
}

// A procedural language a database uses is not left behind: plperl.so is
// what CREATE EXTENSION plperl loads.
func TestPostgresUpgradeKeepsAUsedLanguage(t *testing.T) {
	const q = "runuser -u postgres -- psql -X -A -t -q -p 5432 -d "
	sr := tdsHost(t, map[string]func(io.Writer, []string) int{
		q + "athena_db_etl -c select '@', extname": say("@|plpgsql\n@|pg_trgm\n@|tds_fdw\n@|handmade\n@|plperl\n", 0),
		"dpkg-query -S /usr/share/postgresql/17/extension/plperl.control": say(
			"postgresql-17: /usr/share/postgresql/17/extension/plperl.control\n", 0),
	})
	writeFiles(t, dpkgInfoDir, map[string]string{
		"postgresql-plperl-17:amd64.list": "/usr/lib/postgresql/17/lib/plperl.so\n"})
	u := pgChecker(sr).postgres(context.Background(), pgInstalledOn("postgresql-17", "postgresql-17-tds-fdw",
		"postgresql-plperl-17", "postgresql-client-19")).Upgrade
	if u == nil || !strings.Contains(strings.Join(u.Blockers, "\n"), "database athena_db_etl uses its plperl "+
		"extension (from postgresql-plperl-17), and apt has no postgresql-plperl-") {
		t.Fatalf("upgrade = %+v", u)
	}
	if hasString(u.leftBehind, "postgresql-plperl-17") {
		t.Errorf("left behind a language a database uses: %q", u.leftBehind)
	}
}

// When the cluster cannot be asked, a language package without a new build
// joins the one list of what Argus cannot judge; the headers do not, since
// no database loads them.
func TestPostgresUpgradeUnaskedCompanions(t *testing.T) {
	const q = "runuser -u postgres -- psql -X -A -t -q -p 5432 -d "
	sr := tdsHost(t, map[string]func(io.Writer, []string) int{
		q + "athena_db_etl -c select '@', extname": say("psql: error: FATAL:  too many connections\n", 2),
		"apt-cache policy postgresql-18-tds-fdw":   aptHas("postgresql-18-tds-fdw", ""),
	})
	u := pgChecker(sr).postgres(context.Background(), pgInstalledOn("postgresql-17", "postgresql-17-tds-fdw",
		"postgresql-plperl-17", "postgresql-server-dev-17", "postgresql-client-19")).Upgrade
	if u == nil {
		t.Fatal("no upgrade")
	}
	var lists []string
	for _, b := range u.Blockers {
		if strings.Contains(b, "it cannot tell whether anything needs") {
			lists = append(lists, b)
		}
	}
	if len(lists) != 1 || !strings.Contains(lists[0], "postgresql-17-tds-fdw, postgresql-plperl-17. Check again") ||
		strings.Contains(lists[0], "server-dev") {
		t.Fatalf("blockers = %q", u.Blockers)
	}
	if !hasString(u.leftBehind, "postgresql-server-dev-17") {
		t.Errorf("left behind = %q", u.leftBehind)
	}
}
