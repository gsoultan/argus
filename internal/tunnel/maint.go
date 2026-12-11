package tunnel

import (
	"errors"
	"fmt"
	"strings"
)

/*
Database maintenance (the project's db-maintenance design): the routine work
that keeps a database healthy, run by the agent on the database's server as
the server's own admin account, and remembered by the control plane as runs
with progress, a cancel and a history.

A run is one statement on one target. The control plane asks for it through
a maint job (BackupJobMaint) on the backup service, which already carries
progress frames, a cancel and a result; the agent signs in as the admin
account, sends the statement and samples the engine's own progress view
while it runs. The statement is built here, by the same function on both
sides, so what was approved and recorded is what ran.

Postgres is first: ANALYZE, VACUUM, VACUUM (FREEZE) and REINDEX
CONCURRENTLY. Each kind has a weight, which decides who must approve it.
*/

// BackupJobMaint runs one maintenance statement on a database.
const BackupJobMaint = "maint"

// Maintenance kinds. The prefix is the engine.
const (
	// MaintPGAnalyze refreshes the planner's statistics of one table, or of
	// the whole database when no table is named.
	MaintPGAnalyze = "pg.analyze"
	// MaintPGVacuum removes dead rows from one table, or every table, so
	// their space is reused, and refreshes its statistics.
	MaintPGVacuum = "pg.vacuum"
	// MaintPGFreeze is VACUUM (FREEZE): it also freezes every old row, so
	// the table no longer counts toward transaction ID wraparound.
	MaintPGFreeze = "pg.freeze"
	// MaintPGReindex rebuilds one index, or every index of one table,
	// without blocking writes (Postgres 12 and later).
	MaintPGReindex = "pg.reindex"
)

// Weights: how much a kind disturbs the database, which decides who must
// approve it.
const (
	// MaintLight reads, or takes only brief locks.
	MaintLight = "light"
	// MaintHeavy keeps the table usable but costs I/O, CPU or replica lag.
	MaintHeavy = "heavy"
	// MaintLocks blocks reads or writes on the target while it runs.
	MaintLocks = "locks"
	// MaintDrops removes an object.
	MaintDrops = "drops"
)

// MaintKinds are the kinds this build runs, in the order the console offers
// them.
var MaintKinds = []string{MaintPGAnalyze, MaintPGVacuum, MaintPGFreeze, MaintPGReindex}

// MaintWeight is a kind's weight; empty for a kind this build does not know.
func MaintWeight(kind string) string {
	switch kind {
	case MaintPGAnalyze:
		return MaintLight
	case MaintPGVacuum, MaintPGFreeze, MaintPGReindex:
		return MaintHeavy
	}
	return ""
}

// MaintEngine is the engine a kind is for.
func MaintEngine(kind string) string {
	switch {
	case strings.HasPrefix(kind, "pg."):
		return EnginePostgres
	}
	return ""
}

// MaintTarget is what a run works on. Postgres names a schema and table,
// and for a reindex an index; an empty table is the whole database (for
// analyze and vacuum only).
type MaintTarget struct {
	Schema string `json:"schema,omitempty"`
	Table  string `json:"table,omitempty"`
	Index  string `json:"index,omitempty"`
}

// String is the target as a person reads it.
func (t MaintTarget) String() string {
	switch {
	case t.Index != "":
		return t.Schema + "." + t.Index
	case t.Table != "":
		return t.Schema + "." + t.Table
	}
	return "the whole database"
}

// GrantMaint is the one run a maint grant allows.
type GrantMaint struct {
	// RunID names the run. The agent tags its connection with it, which is
	// how the progress reader and a cancel find the statement.
	RunID  string      `json:"runId"`
	Kind   string      `json:"kind"`
	Target MaintTarget `json:"target"`
	// LockTimeoutMS bounds how long a statement that blocks others while it
	// waits (MaintBlocksWhileWaiting) waits for a lock before giving up,
	// instead of queueing every query behind it. Zero is the default,
	// MaintLockTimeoutMS; the rest wait as long as they need.
	LockTimeoutMS int `json:"lockTimeoutMs,omitempty"`
	// MinFreeBytes refuses a rebuild that would leave less than this free
	// on the data directory's disk, over and above the copy it makes.
	MinFreeBytes int64 `json:"minFreeBytes,omitempty"`
}

// MaintLockTimeoutMS is how long a maintenance statement that blocks others
// while it waits waits for a lock by default.
const MaintLockTimeoutMS = 5000

// MaintBlocksWhileWaiting says whether a kind's lock, while it waits for
// it, holds up other sessions' reads or writes. ANALYZE, VACUUM and REINDEX
// CONCURRENTLY take SHARE UPDATE EXCLUSIVE, which conflicts with neither, so
// they may wait as long as they need to (a concurrent rebuild waits for
// every older transaction before it can finish, which is a lock wait too):
// a lock timeout would only make them fail on a busy database. Kinds that
// lock the table out will give up after the timeout instead.
func MaintBlocksWhileWaiting(kind string) bool {
	return MaintWeight(kind) == MaintLocks
}

// MaintRunTag is the application_name of the connection that runs id: the
// progress reader and a cancel look for it, and pg_stat_activity shows
// whose it is.
func MaintRunTag(id string) string { return "argus-maint:" + id }

// Validate checks a grant before anything is built from it.
func (g *GrantMaint) Validate(engine string) error {
	if g == nil {
		return errors.New("the grant names no maintenance run")
	}
	if !validRunID(g.RunID) {
		return errors.New("the grant's run id is not one Argus makes")
	}
	if MaintWeight(g.Kind) == "" {
		return fmt.Errorf("unknown maintenance kind %q", g.Kind)
	}
	if e := MaintEngine(g.Kind); e != engine && !(e == EnginePostgres && engine == "") {
		return fmt.Errorf("%s is not for %s", g.Kind, engine)
	}
	if g.LockTimeoutMS < 0 || g.LockTimeoutMS > 600_000 {
		return errors.New("the lock timeout must be between 0 and 10 minutes")
	}
	if g.MinFreeBytes < 0 {
		return errors.New("the free space floor cannot be negative")
	}
	_, err := MaintText(g.Kind, g.Target)
	return err
}

// validRunID is a UUID as the control plane writes them, which is all that
// goes into application_name.
func validRunID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i, c := range id {
		switch {
		case i == 8 || i == 13 || i == 18 || i == 23:
			if c != '-' {
				return false
			}
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f':
		default:
			return false
		}
	}
	return true
}

// MaintText is the statement a run sends: what is recorded, shown and
// approved.
func MaintText(kind string, t MaintTarget) (string, error) {
	switch MaintEngine(kind) {
	case EnginePostgres:
		return pgMaintText(kind, t)
	}
	return "", fmt.Errorf("unknown maintenance kind %q", kind)
}

func pgMaintText(kind string, t MaintTarget) (string, error) {
	for _, n := range []string{t.Schema, t.Table, t.Index} {
		if n == "" {
			continue
		}
		if _, err := QuoteIdent(n); err != nil {
			return "", err
		}
	}
	if (t.Table != "" || t.Index != "") && t.Schema == "" {
		return "", errors.New("name the schema too")
	}
	if t.Table == "" && t.Index == "" && t.Schema != "" {
		return "", errors.New("name a table in " + t.Schema + ", or no schema for the whole database")
	}
	table := ""
	if t.Table != "" {
		table = " " + maintIdent(t.Schema) + "." + maintIdent(t.Table)
	}
	switch kind {
	case MaintPGAnalyze:
		if t.Index != "" {
			return "", errors.New("ANALYZE works on a table, not an index")
		}
		return "ANALYZE" + table, nil
	case MaintPGVacuum:
		if t.Index != "" {
			return "", errors.New("VACUUM works on a table, not an index")
		}
		return "VACUUM (ANALYZE)" + table, nil
	case MaintPGFreeze:
		if t.Index != "" {
			return "", errors.New("VACUUM works on a table, not an index")
		}
		return "VACUUM (FREEZE, ANALYZE)" + table, nil
	case MaintPGReindex:
		switch {
		case t.Index != "":
			return "REINDEX INDEX CONCURRENTLY " + maintIdent(t.Schema) + "." + maintIdent(t.Index), nil
		case t.Table != "":
			return "REINDEX TABLE CONCURRENTLY" + table, nil
		}
		return "", errors.New("name the index or the table to rebuild; Argus does not rebuild a whole database at once")
	}
	return "", fmt.Errorf("unknown maintenance kind %q", kind)
}

// maintIdent is PGIdent, except that public stays bare: it is not a
// reserved word, and "public".orders reads as if something were odd.
func maintIdent(n string) string {
	if n == "public" {
		return n
	}
	return PGIdent(n)
}

// MaintProgress is where a running statement is, from the engine's own
// progress view. Done and Total count Unit (blocks, tuples, tables);
// Total zero means the engine does not say how far it is.
type MaintProgress struct {
	Phase string `json:"phase,omitempty"`
	Done  int64  `json:"done,omitempty"`
	Total int64  `json:"total,omitempty"`
	Unit  string `json:"unit,omitempty"`
	// Table is the table a database-wide run is on now.
	Table string `json:"table,omitempty"`
	// Waiting is what the statement waits on, when it waits (a lock, or
	// older transactions before a concurrent rebuild can finish).
	Waiting string `json:"waiting,omitempty"`
	// PID is the server process running it.
	PID int `json:"pid,omitempty"`
}

// MaintResult is how a run ended, beyond OK and Error.
type MaintResult struct {
	// Statement is what was sent.
	Statement string `json:"statement"`
	// BytesBefore and BytesAfter are the target's size on disk (with its
	// indexes and TOAST for a table) before and after; zero when not
	// measured.
	BytesBefore int64 `json:"bytesBefore,omitempty"`
	BytesAfter  int64 `json:"bytesAfter,omitempty"`
	// Cancelled says the run was stopped on purpose.
	Cancelled bool `json:"cancelled,omitempty"`
	// CleanedUp are what Argus removed after a cancel or a failure: the
	// invalid copy a concurrent rebuild leaves behind.
	CleanedUp []string `json:"cleanedUp,omitempty"`
	// CleanupError says why the clean-up did not finish: the copies are
	// still there, and the console says so.
	CleanupError string `json:"cleanupError,omitempty"`
}
