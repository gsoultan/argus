package tunnel

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

/*
MySQL and MariaDB maintenance on the run model (maint.go): statistics and
histograms, OPTIMIZE online or a rebuild that locks writes, and CHECK TABLE.

The target names the database (Schema) and a table in it: MySQL has no
schemas inside a database, and the agent refuses a run whose database is not
the one the grant is for. Each statement names the table in full.

ANALYZE and OPTIMIZE are written to the binary log, so replicas run them
too, unless the local option asks for NO_WRITE_TO_BINLOG: each replica then
keeps its own, and is maintained on its own. The rebuild that locks writes
is an ALTER TABLE, which is always replicated.
*/

// MySQL and MariaDB maintenance kinds.
const (
	// MaintMyAnalyze refreshes a table's index statistics. With the
	// persistent option on MariaDB, it also collects the engine-independent
	// statistics and histograms of every column.
	MaintMyAnalyze = "my.analyze"
	// MaintMyHistogram builds or refreshes MySQL 8's histograms on columns
	// that are not indexed, which the optimizer otherwise guesses about.
	MaintMyHistogram = "my.histogram"
	// MaintMyOptimize rebuilds an InnoDB table online to give back the
	// space deleted rows left: reads and writes go on, but for a moment at
	// its start and end.
	MaintMyOptimize = "my.optimize"
	// MaintMyRebuildOffline rebuilds a table by copying it, which any
	// engine can, with writes held until it ends: for a table OPTIMIZE
	// cannot rebuild online (a full-text index, MyISAM, Aria).
	MaintMyRebuildOffline = "my.rebuild_offline"
	// MaintMyCheck checks a table for damage. On InnoDB it holds writes
	// while it reads.
	MaintMyCheck = "my.check"
)

// myMaintOptions are the options each MySQL kind takes.
var myMaintOptions = map[string][]string{
	MaintMyAnalyze:   {"local", "persistent"},
	MaintMyHistogram: {"columns", "buckets", "local"},
	MaintMyOptimize:  {"local"},
	MaintMyCheck:     {"mode"},
}

// MaintMyBuckets is how many buckets a histogram gets unless told.
const MaintMyBuckets = 100

// MaintMyHistogramColumns is the most columns one histogram run names.
const MaintMyHistogramColumns = 16

func myMaintWeight(kind string) string {
	switch kind {
	case MaintMyAnalyze, MaintMyHistogram:
		return MaintLight
	case MaintMyOptimize:
		return MaintHeavy
	case MaintMyRebuildOffline, MaintMyCheck:
		return MaintLocks
	}
	return ""
}

// myOnOff checks an option that is "on" or left out.
func myOnOff(opts map[string]string, k string) (bool, error) {
	switch opts[k] {
	case "":
		return false, nil
	case "on":
		return true, nil
	}
	return false, fmt.Errorf(`%s is "on" or left out`, k)
}

func myMaintText(kind string, t MaintTarget, opts map[string]string) (string, error) {
	allowed := myMaintOptions[kind]
	for _, k := range slices.Sorted(maps.Keys(opts)) {
		if !slices.Contains(allowed, k) {
			return "", fmt.Errorf("%s takes no %s option", kind, k)
		}
	}
	if t.Schema == "" {
		return "", errors.New("name the database the table is in")
	}
	if t.Table == "" {
		return "", errors.New("name the table")
	}
	if t.Index != "" {
		return "", errors.New("MySQL maintenance works on a table, not an index")
	}
	if err := myDatabaseName(t.Schema); err != nil {
		return "", err
	}
	if err := myObjectName(t.Table); err != nil {
		return "", err
	}
	table := MySQLIdent(t.Schema) + "." + MySQLIdent(t.Table)
	local, err := myOnOff(opts, "local")
	if err != nil {
		return "", err
	}
	verb := func(v string) string {
		if local {
			return v + " NO_WRITE_TO_BINLOG TABLE " + table
		}
		return v + " TABLE " + table
	}
	switch kind {
	case MaintMyAnalyze:
		persistent, err := myOnOff(opts, "persistent")
		if err != nil {
			return "", err
		}
		s := verb("ANALYZE")
		if persistent {
			s += " PERSISTENT FOR ALL"
		}
		return s, nil
	case MaintMyHistogram:
		cols, err := myColumns(opts["columns"])
		if err != nil {
			return "", err
		}
		buckets := MaintMyBuckets
		if v := opts["buckets"]; v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 1024 {
				return "", errors.New("a histogram has 1 to 1024 buckets")
			}
			buckets = n
		}
		quoted := make([]string, len(cols))
		for i, c := range cols {
			quoted[i] = MySQLIdent(c)
		}
		return verb("ANALYZE") + " UPDATE HISTOGRAM ON " + strings.Join(quoted, ", ") + " WITH " + strconv.Itoa(buckets) + " BUCKETS", nil
	case MaintMyOptimize:
		return verb("OPTIMIZE"), nil
	case MaintMyRebuildOffline:
		return "ALTER TABLE " + table + " FORCE, ALGORITHM = COPY", nil
	case MaintMyCheck:
		s := "CHECK TABLE " + table
		switch opts["mode"] {
		case "":
		case "quick":
			s += " QUICK"
		case "extended":
			s += " EXTENDED"
		default:
			return "", errors.New(`mode is "quick", "extended" or left out`)
		}
		return s, nil
	}
	return "", fmt.Errorf("unknown maintenance kind %q", kind)
}

// myDatabaseName checks a database name a target carries.
func myDatabaseName(n string) error {
	if err := myObjectName(n); err != nil {
		return fmt.Errorf("%q is not a database name", n)
	}
	return nil
}

// myColumns is a histogram's comma-separated column list, each checked.
func myColumns(v string) ([]string, error) {
	var cols []string
	for c := range strings.SplitSeq(v, ",") {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if err := myObjectName(c); err != nil {
			return nil, fmt.Errorf("%q is not a column name", c)
		}
		if slices.Contains(cols, c) {
			return nil, fmt.Errorf("%s is named twice", c)
		}
		cols = append(cols, c)
	}
	switch {
	case len(cols) == 0:
		return nil, errors.New("name the columns to build histograms on")
	case len(cols) > MaintMyHistogramColumns:
		return nil, fmt.Errorf("at most %d columns at a time", MaintMyHistogramColumns)
	}
	return cols, nil
}

/* ── Survey ─────────────────────────────────────────────────────────────── */

// MyMaintSurvey is what a MySQL or MariaDB survey found, for the database it
// was run in.
type MyMaintSurvey struct {
	// Database is the database surveyed, which a target names.
	Database string `json:"database"`
	Version  string `json:"version"`
	// MariaDB says the server is MariaDB, whose statistics and progress
	// differ from MySQL's.
	MariaDB bool `json:"mariadb,omitempty"`
	// Histograms says ANALYZE … UPDATE HISTOGRAM is there (MySQL 8.0+).
	Histograms bool `json:"histograms,omitempty"`
	// ReadOnly says the server takes no writes (read_only or
	// super_read_only, as on a replica): maintenance runs on its source.
	ReadOnly bool `json:"readOnly,omitempty"`
	// FilePerTable says InnoDB keeps each table in its own file, so the
	// space OPTIMIZE frees goes back to the disk; otherwise it stays in
	// the shared tablespace for InnoDB to reuse.
	FilePerTable  bool  `json:"filePerTable"`
	DatabaseBytes int64 `json:"databaseBytes"`
	// Modified says the modification counters were readable (they need
	// the PROCESS privilege); without them stale statistics are not judged.
	Modified  bool           `json:"modified,omitempty"`
	Tables    []MyMaintTable `json:"tables"`
	Truncated bool           `json:"truncated,omitempty"`
}

// MyMaintTable is one table's size, free space and changes since its
// statistics were last computed.
type MyMaintTable struct {
	Name   string `json:"name"`
	Engine string `json:"engine"`
	Rows   int64  `json:"rows"`
	// DataBytes and IndexBytes are what it holds, and FreeBytes the space
	// allocated to it that holds nothing (DATA_FREE).
	DataBytes  int64 `json:"dataBytes"`
	IndexBytes int64 `json:"indexBytes"`
	FreeBytes  int64 `json:"freeBytes"`
	// Fulltext says it has a FULLTEXT index, which OPTIMIZE cannot
	// rebuild online.
	Fulltext bool `json:"fulltext,omitempty"`
	// Modified is InnoDB's count of rows changed since the statistics were
	// last computed; -1 when unknown.
	Modified int64 `json:"modified"`
	// StatsUpdated is when InnoDB's persistent statistics were last
	// computed, where it keeps them.
	StatsUpdated *time.Time `json:"statsUpdated,omitempty"`
}

// MyOnlineOptimize says OPTIMIZE rebuilds the table online: InnoDB without
// a FULLTEXT index. Anything else is copied with writes held.
func (t MyMaintTable) OnlineOptimize() bool {
	return strings.EqualFold(t.Engine, "InnoDB") && !t.Fulltext
}
