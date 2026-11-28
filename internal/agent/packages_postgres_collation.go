package agent

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

/*
PostgreSQL's collations after a release upgrade.

A database with the libc provider sorts text the way the operating
system's glibc does. A new release brings a new glibc (Ubuntu 24.04 to
26.04: 2.39 to 2.43), whose sort order can differ, and every index on text
built under the old one may then be out of order: lookups miss rows, and a
unique index can let a duplicate in. PostgreSQL notices and warns on every
connection ("database "postgres" has a collation version mismatch"), from
15 on, which records the version per database.

The check lists the databases whose recorded version is not the one the
system provides. A postgres_reindex run rebuilds every index of the
cluster's databases with reindexdb --concurrently, which keeps tables
readable and writable, and only once that has worked records the new
version (ALTER DATABASE ... REFRESH COLLATION VERSION), which ends the
warning. Recording it first would only hide the problem.
*/

// PgCollation is a cluster with databases whose collation version is not
// the system's any more.
type PgCollation struct {
	Version string `json:"version"`
	Cluster string `json:"cluster"`
	Port    int    `json:"port"`
	// Databases are the ones to rebuild, template0 included when it is one.
	Databases []string `json:"databases"`
	// Recorded is the version they were built with, Actual the system's.
	Recorded string `json:"recorded,omitempty"`
	Actual   string `json:"actual,omitempty"`
}

// Expect is how a run names the cluster: "17/main".
func (p PgCollation) Expect() string { return p.Version + "/" + p.Cluster }

// pgCollationQuery lists the databases whose collation version changed, as
// name|recorded|actual.
const pgCollationQuery = "select translate(datname, '|', '_') || '|' || datcollversion || '|' || " +
	"coalesce(pg_database_collation_actual_version(oid), '') from pg_database where datcollversion is not null " +
	"and datcollversion is distinct from pg_database_collation_actual_version(oid) order by datname"

// pgCollations asks every running cluster from 15 on which databases need
// rebuilding. A cluster that cannot be asked is left out.
func (c PackageChecker) pgCollations(ctx context.Context, clusters []PgCluster) []PgCollation {
	var out []PgCollation
	for _, cl := range clusters {
		n, _ := strconv.Atoi(cl.Version)
		if !cl.Online || n < 15 || !rePgClusterNm.MatchString(cl.Name) {
			continue
		}
		b, code, err := output(ctx, c.Run, nil, "runuser", "-u", "postgres", "--", "psql", "-X", "-A", "-t", "-q",
			"-p", strconv.Itoa(cl.Port), "-d", "postgres", "-c", pgCollationQuery)
		if err != nil || code != 0 {
			continue
		}
		p := PgCollation{Version: cl.Version, Cluster: cl.Name, Port: cl.Port}
		for _, line := range strings.Split(string(b), "\n") {
			// The connection's own warning comes on the same output.
			f := strings.Split(strings.TrimSpace(line), "|")
			if len(f) != 3 || f[0] == "" {
				continue
			}
			p.Databases = append(p.Databases, f[0])
			if p.Recorded == "" {
				p.Recorded, p.Actual = f[1], f[2]
			}
		}
		if len(p.Databases) > 0 {
			out = append(out, p)
		}
	}
	return out
}

// pgIdent quotes a name for SQL.
func pgIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// applyPostgresReindex rebuilds a cluster's indexes and records the
// system's collation version for its databases.
func (a *PackageApplier) applyPostgresReindex(ctx context.Context) PackageRunStatus {
	m := rePgClusterExpect.FindStringSubmatch(a.Plan.Expect)
	if m == nil {
		return a.nothingChanged("the run does not say which cluster to rebuild; nothing was changed")
	}
	ver, name := m[1], m[2]
	c := PackageChecker{Run: a.Run, Look: a.Look, Now: a.Now}
	a.update(func(s *PackageRunStatus) {
		s.Step, s.Message = "preflight", fmt.Sprintf("checking PostgreSQL %s %s's collations", ver, name)
	})
	installed, _ := c.pgInstalled(ctx)
	pu := c.postgres(ctx, installed)
	var col *PgCollation
	if pu != nil {
		for i := range pu.Collation {
			if pu.Collation[i].Expect() == a.Plan.Expect {
				col = &pu.Collation[i]
			}
		}
	}
	if col == nil {
		a.writeReportNow(ctx)
		return a.finish(RunDone, fmt.Sprintf("PostgreSQL %s %s's databases already match the system's collation "+
			"version; nothing was changed", ver, name), nil)
	}
	port := strconv.Itoa(col.Port)

	a.update(func(s *PackageRunStatus) {
		s.Step, s.Message = "reindex", fmt.Sprintf("rebuilding every index of PostgreSQL %s %s (reindexdb "+
			"--concurrently; the databases stay usable)", ver, name)
	})
	if code, err := a.Run(ctx, a.lw, nil, "runuser", "-u", "postgres", "--", pgBin(ver, "reindexdb"), "-p", port,
		"--all", "--concurrently"); err != nil || code != 0 {
		msg := fmt.Sprintf("reindexdb on PostgreSQL %s %s failed (exit %d%s); the collation version was not "+
			"recorded, so PostgreSQL keeps warning", ver, name, code, errSuffix(err))
		return a.failWith(msg, RunOutcome{Changed: ChangedUnknown, Why: msg, Next: []string{
			"Read the log below for the index it stopped on. An index rebuilt part way is left as INVALID and " +
				"unused; running again rebuilds it.",
			"Press Check for updates, then rebuild again."}})
	}

	a.update(func(s *PackageRunStatus) {
		s.Step, s.Message = "refresh", "recording the system's collation version for "+strings.Join(col.Databases, ", ")
	})
	var failed []string
	for _, db := range col.Databases {
		code, err := a.Run(ctx, a.lw, nil, "runuser", "-u", "postgres", "--", pgBin(ver, "psql"), "-X", "-q",
			"-p", port, "-d", "postgres", "-c", "ALTER DATABASE "+pgIdent(db)+" REFRESH COLLATION VERSION")
		if err != nil || code != 0 {
			failed = append(failed, db)
		}
	}
	a.writeReportNow(ctx)
	if len(failed) > 0 {
		msg := fmt.Sprintf("every index was rebuilt, but recording the collation version failed for %s",
			strings.Join(failed, ", "))
		return a.failWith(msg, RunOutcome{Changed: ChangedYes, Why: msg, Next: []string{
			"Run `ALTER DATABASE <name> REFRESH COLLATION VERSION` for each as postgres; the indexes are already " +
				"rebuilt."}})
	}
	return a.finish(RunDone, fmt.Sprintf("Rebuilt every index of PostgreSQL %s %s and recorded collation version "+
		"%s for %s, so the warning stops.", ver, name, col.Actual, strings.Join(col.Databases, ", ")), nil)
}
