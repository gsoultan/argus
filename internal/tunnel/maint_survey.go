package tunnel

import (
	"errors"
	"time"
)

/*
The maintenance survey: a fixed set of read-only catalog queries the agent
runs as the server's admin account, so the control plane can say what a
database needs (the Due list) and ring the bell when something is close to
going wrong, with nobody signed in. It reads statistics Postgres already
keeps; it scans no table. What it returns is bounded, so a database with a
hundred thousand tables answers with its largest ones.
*/

// BackupJobMaintSurvey reads what a database's maintenance depends on.
const BackupJobMaintSurvey = "maint-survey"

// MaintSurveyMax bounds each list in a survey.
const MaintSurveyMax = 500

// GrantMaintSurvey asks for one survey. It carries nothing but the engine,
// which the grant already names; the struct is there so a grant says what
// it is for.
type GrantMaintSurvey struct{}

// ValidateMaintSurvey checks that a survey is for an engine this build
// surveys.
func ValidateMaintSurvey(engine string) error {
	switch engine {
	case "", EnginePostgres, EngineMSSQL, EngineMySQL, EngineMongoDB, EngineClickHouse, EngineRedis:
	default:
		return errors.New("maintenance surveys are for Postgres, SQL Server, MySQL, MongoDB, ClickHouse and Redis in this version")
	}
	return nil
}

// PGMaintSurvey is what a Postgres survey found.
type PGMaintSurvey struct {
	VersionNum int  `json:"versionNum"`
	InRecovery bool `json:"inRecovery"`
	BlockSize  int  `json:"blockSize"`
	// DatabaseXIDAge is age(datfrozenxid) of this database: how close the
	// oldest unfrozen row is to transaction ID wraparound.
	DatabaseXIDAge int64 `json:"databaseXidAge"`
	// FreezeMaxAge is autovacuum_freeze_max_age: past it, autovacuum
	// freezes the table whatever else it is doing.
	FreezeMaxAge int64 `json:"freezeMaxAge"`
	// AutovacuumOn is the server's autovacuum setting.
	AutovacuumOn bool `json:"autovacuumOn"`
	// AutovacuumWorkers is autovacuum_max_workers; AutovacuumBusy how many
	// are working now.
	AutovacuumWorkers int `json:"autovacuumWorkers"`
	AutovacuumBusy    int `json:"autovacuumBusy"`
	// DataFreeBytes is free space on the data directory's disk; zero when
	// the agent could not read it.
	DataFreeBytes int64 `json:"dataFreeBytes,omitempty"`

	Tables    []PGMaintTable    `json:"tables"`
	Indexes   []PGMaintIndex    `json:"indexes"`
	Sequences []PGMaintSequence `json:"sequences"`
	// Holders are the sessions holding back the oldest snapshot (xmin) for
	// more than five minutes: while they do, VACUUM cannot remove what
	// they may still see.
	Holders []PGMaintHolder `json:"holders"`
	// Truncated says a list was cut at MaintSurveyMax.
	Truncated bool `json:"truncated,omitempty"`
}

// PGMaintTable is one table's maintenance statistics.
type PGMaintTable struct {
	Schema          string  `json:"schema"`
	Name            string  `json:"name"`
	Live            int64   `json:"live"`
	Dead            int64   `json:"dead"`
	ModSinceAnalyze int64   `json:"modSinceAnalyze"`
	TotalBytes      int64   `json:"totalBytes"`
	HeapBytes       int64   `json:"heapBytes"`
	Pages           int64   `json:"pages"`
	Tuples          float64 `json:"tuples"`
	// RowWidth is the sum of the columns' average widths from pg_stats;
	// zero when the table has never been analyzed.
	RowWidth   int `json:"rowWidth"`
	FillFactor int `json:"fillFactor"`
	// XIDAge is age(relfrozenxid).
	XIDAge          int64      `json:"xidAge"`
	LastVacuum      *time.Time `json:"lastVacuum,omitempty"`
	LastAutovacuum  *time.Time `json:"lastAutovacuum,omitempty"`
	LastAnalyze     *time.Time `json:"lastAnalyze,omitempty"`
	LastAutoanalyze *time.Time `json:"lastAutoanalyze,omitempty"`
	// AutovacuumCount is how many times autovacuum vacuumed it since the
	// statistics were reset.
	AutovacuumCount int64 `json:"autovacuumCount"`
	// Options are the table's own storage parameters, "name=value".
	Options []string `json:"options,omitempty"`
}

// PGMaintIndex is one index's size and state.
type PGMaintIndex struct {
	Schema  string  `json:"schema"`
	Table   string  `json:"table"`
	Name    string  `json:"name"`
	Bytes   int64   `json:"bytes"`
	Pages   int64   `json:"pages"`
	Tuples  float64 `json:"tuples"`
	Valid   bool    `json:"valid"`
	Primary bool    `json:"primary,omitempty"`
	Unique  bool    `json:"unique,omitempty"`
	// Method is the access method (btree, gin, …).
	Method string `json:"method"`
	// KeyWidth is the sum of the key columns' average widths; zero for an
	// expression index or one whose table has never been analyzed, which
	// leaves its bloat unknown.
	KeyWidth   int   `json:"keyWidth"`
	FillFactor int   `json:"fillFactor"`
	Scans      int64 `json:"scans"`
}

// PGMaintSequence is a sequence past half its range.
type PGMaintSequence struct {
	Schema string `json:"schema"`
	Name   string `json:"name"`
	Last   int64  `json:"last"`
	// Max is the smaller of the sequence's own maximum and the maximum of
	// the column it fills, which is where it really runs out.
	Max int64 `json:"max"`
	// Column is "table.column" of type ColumnType when the sequence fills
	// one whose type is smaller than the sequence's.
	Column     string `json:"column,omitempty"`
	ColumnType string `json:"columnType,omitempty"`
}

// PGMaintHolder is a session holding back the oldest snapshot.
type PGMaintHolder struct {
	PID         int    `json:"pid"`
	User        string `json:"user"`
	Application string `json:"application,omitempty"`
	State       string `json:"state"`
	// AgeS is how long its transaction has been open.
	AgeS  int64  `json:"ageS"`
	Query string `json:"query,omitempty"`
}
