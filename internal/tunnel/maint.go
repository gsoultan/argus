package tunnel

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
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
	// MaintPGVacuumFull rewrites a table into new files, giving its empty
	// space back to the disk. It locks the table out of reads and writes
	// for as long as it runs.
	MaintPGVacuumFull = "pg.vacuum_full"
	// MaintPGDropInvalid drops an index Postgres marks invalid, such as the
	// copy a cancelled REINDEX CONCURRENTLY leaves. The agent refuses it for
	// an index that is valid when it runs.
	MaintPGDropInvalid = "pg.drop_invalid"
	// MaintPGAutovacuum sets (or resets) a table's own autovacuum settings,
	// from the allowlist in MaintAutovacuumOptions.
	MaintPGAutovacuum = "pg.autovacuum"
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
var MaintKinds = []string{MaintPGAnalyze, MaintPGVacuum, MaintPGFreeze, MaintPGReindex,
	MaintPGAutovacuum, MaintPGVacuumFull, MaintPGDropInvalid, MaintPGCreateIndex, MaintPGDropIndex,
	MaintPGAsOwner,
	MaintMSStats, MaintMSReorganize, MaintMSRebuild, MaintMSResume, MaintMSAbort, MaintMSCheckDB,
	MaintMSHistory, MaintMSErrorLog, MaintMSRebuildOffline,
	MaintMyAnalyze, MaintMyHistogram, MaintMyOptimize, MaintMyCheck, MaintMyRebuildOffline,
	MaintMoValidate, MaintMoPlanCacheClear, MaintMoCompact, MaintMoCompactPrimary, MaintMoRebuildIndex,
	MaintCHOptimize, MaintCHMaterializeTTL, MaintCHOptimizeFinal, MaintCHKillMutation, MaintCHDropDetached,
	MaintRDMemoryPurge, MaintRDAOFRewrite, MaintRDDefrag}

// MaintWeight is a kind's weight; empty for a kind this build does not know.
func MaintWeight(kind string) string {
	switch kind {
	case MaintPGAnalyze:
		return MaintLight
	case MaintPGVacuum, MaintPGFreeze, MaintPGReindex:
		return MaintHeavy
	case MaintPGCreateIndex:
		// Builds without blocking writes, but it is a change to the
		// schema: it waits where the database's changes do.
		return MaintHeavy
	case MaintPGDropIndex:
		return MaintDrops
	case MaintPGAsOwner:
		// Most of what only an owner may do (ALTER TABLE, a trigger, a
		// policy) takes a lock that holds up the table's readers while it
		// waits; the lock timeout keeps that short. Like everything that
		// locks a table, and since Argus acts as someone else's role, it
		// waits for someone else to approve it everywhere.
		return MaintLocks
	case MaintPGAutovacuum:
		// A settings change: one brief lock, but it changes how the table
		// is looked after, so the control plane asks for approval where
		// changes wait for it (MaintIsChange).
		return MaintLight
	case MaintPGVacuumFull:
		return MaintLocks
	case MaintPGDropInvalid:
		return MaintDrops
	}
	if w := msMaintWeight(kind); w != "" {
		return w
	}
	if w := myMaintWeight(kind); w != "" {
		return w
	}
	if w := moMaintWeight(kind); w != "" {
		return w
	}
	if w := rdMaintWeight(kind); w != "" {
		return w
	}
	return chMaintWeight(kind)
}

// MaintIsChange says a kind changes the database's definition rather than
// only working on its data, so it waits for approval wherever changes do,
// whatever its weight.
func MaintIsChange(kind string) bool {
	return kind == MaintPGAutovacuum || kind == MaintPGCreateIndex
}

// MaintAutovacuumOptions are the table settings a pg.autovacuum run may
// set, each with its range. A value of "" resets the setting to the
// server's default.
var MaintAutovacuumOptions = map[string][2]float64{
	"autovacuum_vacuum_scale_factor":  {0, 100},
	"autovacuum_analyze_scale_factor": {0, 100},
	"autovacuum_vacuum_threshold":     {0, 2147483647},
	"autovacuum_analyze_threshold":    {0, 2147483647},
	"autovacuum_vacuum_cost_limit":    {-1, 10000},
	"autovacuum_vacuum_cost_delay":    {-1, 100},
}

// MaintEngine is the engine a kind is for.
func MaintEngine(kind string) string {
	switch {
	case strings.HasPrefix(kind, "pg."):
		return EnginePostgres
	case strings.HasPrefix(kind, "ms."):
		return EngineMSSQL
	case strings.HasPrefix(kind, "my."):
		return EngineMySQL
	case strings.HasPrefix(kind, "mo."):
		return EngineMongoDB
	case strings.HasPrefix(kind, "ch."):
		return EngineClickHouse
	case strings.HasPrefix(kind, "rd."):
		return EngineRedis
	}
	return ""
}

// MaintTarget is what a run works on. Postgres names a schema and table,
// and for a reindex an index; an empty table is the whole database (for
// analyze and vacuum only). SQL Server names the table and, for an index
// or statistics, its name on that table; an empty index is all of them.
// MySQL names the database as the schema, and a table in it. MongoDB names
// the database as the schema, a collection as the table, and for a rebuild
// an index. ClickHouse names the database as the schema and a table in it;
// a partition, mutation or detached part comes as an option. Redis and
// Valkey name nothing: their maintenance is the whole server's.
type MaintTarget struct {
	Schema string `json:"schema,omitempty"`
	Table  string `json:"table,omitempty"`
	Index  string `json:"index,omitempty"`
	// Object is, for a pg.as_owner run, what it acts as the owner of:
	// OwnerOfRelation (Schema and Table), OwnerOfSchema (Schema) or
	// OwnerOfRole (Role). Other kinds leave it and Role empty.
	Object string `json:"object,omitempty"`
	Role   string `json:"role,omitempty"`
}

// String is the target as a person reads it.
func (t MaintTarget) String() string {
	switch {
	case t.Object == OwnerOfRole:
		return "role " + t.Role
	case t.Object == OwnerOfSchema:
		return "schema " + t.Schema
	case t.Index != "" && t.Table != "":
		return t.Schema + "." + t.Table + " (" + t.Index + ")"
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
	// Options are a kind's settings: for pg.autovacuum, table storage
	// parameters from MaintAutovacuumOptions, "" to reset one; for SQL
	// Server, those in msMaintOptions; for MySQL, those in myMaintOptions; for ClickHouse, those in
	// chMaintOptions; for Redis, those in rdMaintOptions.
	Options map[string]string `json:"options,omitempty"`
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
	// ALTER TABLE SET takes SHARE UPDATE EXCLUSIVE too, but behind a
	// running vacuum it would wait for the whole vacuum: better to say so
	// at once than to sit in the queue.
	return MaintWeight(kind) == MaintLocks || kind == MaintPGAutovacuum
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
	_, err := MaintText(g.Kind, g.Target, g.Options)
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
func MaintText(kind string, t MaintTarget, opts map[string]string) (string, error) {
	switch MaintEngine(kind) {
	case EnginePostgres:
		if kind == MaintPGCreateIndex || kind == MaintPGDropIndex {
			return pgIndexText(kind, t, opts)
		}
		if kind == MaintPGAsOwner {
			return pgOwnerText(t, opts)
		}
		if t.Object != "" || t.Role != "" {
			return "", fmt.Errorf("%s names no owner's object", kind)
		}
		if len(opts) > 0 && kind != MaintPGAutovacuum {
			return "", fmt.Errorf("%s takes no options", kind)
		}
		return pgMaintText(kind, t, opts)
	case EngineMSSQL:
		return msMaintText(kind, t, opts)
	case EngineMySQL:
		return myMaintText(kind, t, opts)
	case EngineMongoDB:
		return moMaintText(kind, t, opts)
	case EngineClickHouse:
		return chMaintText(kind, t, opts)
	case EngineRedis:
		return rdMaintText(kind, t, opts)
	}
	return "", fmt.Errorf("unknown maintenance kind %q", kind)
}

func pgMaintText(kind string, t MaintTarget, opts map[string]string) (string, error) {
	for _, n := range []string{t.Schema, t.Table, t.Index} {
		if n == "" {
			continue
		}
		if _, err := QuoteIdent(n); err != nil {
			return "", err
		}
		if strings.ContainsAny(n, "\r\n") {
			return "", errors.New("a name with a line break in it is not one Argus runs maintenance on")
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
	case MaintPGVacuumFull:
		if t.Table == "" || t.Index != "" {
			return "", errors.New("VACUUM FULL locks what it rewrites, so it runs on one named table only")
		}
		return "VACUUM (FULL, ANALYZE)" + table, nil
	case MaintPGDropInvalid:
		if t.Index == "" || t.Table != "" {
			return "", errors.New("name the invalid index to drop")
		}
		return "DROP INDEX CONCURRENTLY " + maintIdent(t.Schema) + "." + maintIdent(t.Index), nil
	case MaintPGAutovacuum:
		if t.Table == "" || t.Index != "" {
			return "", errors.New("autovacuum settings are set on one named table")
		}
		return pgAutovacuumText(table, opts)
	}
	return "", fmt.Errorf("unknown maintenance kind %q", kind)
}

// pgAutovacuumText is ALTER TABLE … SET (…) for the settings with a value
// and RESET (…) for those set to "", in name order: one statement each, as
// one string, for the record.
func pgAutovacuumText(table string, opts map[string]string) (string, error) {
	if len(opts) == 0 {
		return "", errors.New("choose at least one autovacuum setting")
	}
	var set, reset []string
	for _, k := range slices.Sorted(maps.Keys(opts)) {
		r, ok := MaintAutovacuumOptions[k]
		if !ok {
			return "", fmt.Errorf("%s is not an autovacuum setting Argus changes", k)
		}
		v := strings.TrimSpace(opts[k])
		if v == "" {
			reset = append(reset, k)
			continue
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f < r[0] || f > r[1] || strings.ContainsAny(v, "eE") {
			return "", fmt.Errorf("%s must be a number from %g to %g", k, r[0], r[1])
		}
		if strings.HasSuffix(k, "_threshold") || strings.HasSuffix(k, "_cost_limit") {
			if f != float64(int64(f)) {
				return "", fmt.Errorf("%s must be a whole number", k)
			}
		}
		set = append(set, k+" = "+strconv.FormatFloat(f, 'f', -1, 64))
	}
	var out []string
	if len(set) > 0 {
		out = append(out, "ALTER TABLE"+table+" SET ("+strings.Join(set, ", ")+");")
	}
	if len(reset) > 0 {
		out = append(out, "ALTER TABLE"+table+" RESET ("+strings.Join(reset, ", ")+");")
	}
	return strings.Join(out, "\n"), nil
}

// MaintStatements splits a run's text into the statements to send, one at
// a time: only a settings change has more than one.
func MaintStatements(text string) []string {
	if !strings.HasPrefix(text, "ALTER TABLE ") {
		return []string{text}
	}
	var out []string
	for _, l := range strings.Split(text, "\n") {
		out = append(out, strings.TrimSuffix(l, ";"))
	}
	return out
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
	// Before are, for pg.autovacuum, each setting as it was before the run
	// ("" for one the table did not set): the settings that undo it.
	Before map[string]string `json:"before,omitempty"`
	// Paused says a resumable SQL Server rebuild was paused rather than
	// stopped: what it built is kept, and ms.resume carries on from there.
	Paused bool `json:"paused,omitempty"`
	// RanAs is, for pg.as_owner, the owner the statement ran as; for a
	// hand-over (ALTER … OWNER TO), the admin account that ran Argus's own
	// text.
	RanAs string `json:"ranAs,omitempty"`
	// HandedFrom is, for a hand-over, who owned the object before.
	HandedFrom string `json:"handedFrom,omitempty"`
}
