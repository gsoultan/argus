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
SQL Server maintenance on the run model (maint.go): statistics, index
reorganize and rebuild, resuming or abandoning a paused resumable rebuild,
DBCC CHECKDB, clearing msdb's history and cycling the error log.

The statements are the ones the DBA panel's operations already send
(mssqldba.go), with what a run adds: an online rebuild waits for its lock
at low priority and gives up rather than block the table, and where the
edition allows it, is resumable, so a cancel or the end of a window pauses
it instead of throwing away what it built.

The agent connects to the database the run is for, so CHECKDB names none:
it checks the current database.
*/

// SQL Server maintenance kinds.
const (
	// MaintMSStats updates a table's statistics, or one of them.
	MaintMSStats = "ms.stats"
	// MaintMSReorganize compacts an index's leaf pages in place, page by
	// page. It is always online, and stopping it keeps what it has done.
	MaintMSReorganize = "ms.reorganize"
	// MaintMSRebuild rebuilds an index, or all of a table's, online: reads
	// and writes go on. With the resumable option (one index, SQL Server
	// 2017 Enterprise or Developer) a cancel pauses it.
	MaintMSRebuild = "ms.rebuild"
	// MaintMSRebuildOffline rebuilds without ONLINE, which is all Standard
	// and Express can do: the table is locked while it runs.
	MaintMSRebuildOffline = "ms.rebuild_offline"
	// MaintMSResume carries on a paused resumable rebuild.
	MaintMSResume = "ms.resume"
	// MaintMSAbort gives up a paused resumable rebuild, dropping what it
	// built; the index stays as it was before the rebuild.
	MaintMSAbort = "ms.abort"
	// MaintMSCheckDB checks the database for damage.
	MaintMSCheckDB = "ms.checkdb"
	// MaintMSHistory deletes msdb's backup and job history older than a
	// number of days, which otherwise grows without end.
	MaintMSHistory = "ms.history"
	// MaintMSErrorLog starts a new error log, so one file does not grow for
	// months.
	MaintMSErrorLog = "ms.errorlog"
)

// msMaintOptions are the options each SQL Server kind takes.
var msMaintOptions = map[string][]string{
	MaintMSStats:   {"sample"},
	MaintMSRebuild: {"resumable", "maxMinutes"},
	MaintMSResume:  {"maxMinutes"},
	MaintMSCheckDB: {"physicalOnly"},
	MaintMSHistory: {"days"},
}

// MaintMSHistoryDays is how much history ms.history keeps by default.
const MaintMSHistoryDays = 90

// MaintMSLowPriorityMin is how long an online rebuild waits, at low
// priority, for the brief lock it needs at its start and end, before it
// gives up instead of holding up the queries queued behind it.
const MaintMSLowPriorityMin = 1

func msMaintWeight(kind string) string {
	switch kind {
	case MaintMSStats, MaintMSAbort, MaintMSHistory, MaintMSErrorLog:
		return MaintLight
	case MaintMSReorganize, MaintMSRebuild, MaintMSResume, MaintMSCheckDB:
		return MaintHeavy
	case MaintMSRebuildOffline:
		return MaintLocks
	}
	return ""
}

// MaintResumable says a run is a resumable rebuild: cancelling it pauses
// it.
func MaintResumable(kind string, opts map[string]string) bool {
	return kind == MaintMSResume || (kind == MaintMSRebuild && opts["resumable"] == "on")
}

func msMaintText(kind string, t MaintTarget, opts map[string]string) (string, error) {
	allowed := msMaintOptions[kind]
	for _, k := range slices.Sorted(maps.Keys(opts)) {
		if !slices.Contains(allowed, k) {
			return "", fmt.Errorf("%s takes no %s option", kind, k)
		}
	}
	table := ""
	if t.Table != "" || t.Schema != "" {
		var err error
		if table, err = msTable(&MSSQLDBASpec{Schema: t.Schema, Table: t.Table}); err != nil {
			return "", err
		}
	}
	index := "ALL"
	if t.Index != "" {
		var err error
		if index, err = mssqlName("the index", t.Index); err != nil {
			return "", err
		}
		if table == "" {
			return "", errors.New("name the table the index is on")
		}
	}
	whole := func() error {
		if table != "" {
			return fmt.Errorf("%s works on the whole database or server, not on a table", kind)
		}
		return nil
	}
	needTable := func() error {
		if table == "" {
			return errors.New("name the table")
		}
		return nil
	}
	needIndex := func() error {
		if t.Index == "" {
			return errors.New("name the index: a paused rebuild is of one index")
		}
		return nil
	}
	minutes := func() (string, error) {
		v := opts["maxMinutes"]
		if v == "" {
			return "", nil
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 10080 {
			return "", errors.New("the time limit is 1 to 10080 minutes")
		}
		return "MAX_DURATION = " + strconv.Itoa(n) + " MINUTES", nil
	}
	switch kind {
	case MaintMSStats:
		if err := needTable(); err != nil {
			return "", err
		}
		s := "UPDATE STATISTICS " + table
		if t.Index != "" {
			s += " " + index
		}
		switch v := opts["sample"]; v {
		case "":
		case "fullscan":
			s += " WITH FULLSCAN"
		default:
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 100 {
				return "", errors.New(`the sample is 1 to 100 percent, or "fullscan"`)
			}
			s += " WITH SAMPLE " + strconv.Itoa(n) + " PERCENT"
		}
		return s, nil
	case MaintMSReorganize:
		if err := needTable(); err != nil {
			return "", err
		}
		return "ALTER INDEX " + index + " ON " + table + " REORGANIZE", nil
	case MaintMSRebuild:
		if err := needTable(); err != nil {
			return "", err
		}
		with := []string{fmt.Sprintf("ONLINE = ON (WAIT_AT_LOW_PRIORITY (MAX_DURATION = %d MINUTES, ABORT_AFTER_WAIT = SELF))", MaintMSLowPriorityMin)}
		switch opts["resumable"] {
		case "":
			if opts["maxMinutes"] != "" {
				return "", errors.New("only a resumable rebuild takes a time limit")
			}
		case "on":
			if err := needIndex(); err != nil {
				return "", errors.New("a resumable rebuild is of one index; name it")
			}
			with = append(with, "RESUMABLE = ON")
			m, err := minutes()
			if err != nil {
				return "", err
			}
			if m != "" {
				with = append(with, m)
			}
		default:
			return "", errors.New(`resumable is "on" or left out`)
		}
		return "ALTER INDEX " + index + " ON " + table + " REBUILD WITH (" + strings.Join(with, ", ") + ")", nil
	case MaintMSRebuildOffline:
		if err := needTable(); err != nil {
			return "", err
		}
		return "ALTER INDEX " + index + " ON " + table + " REBUILD", nil
	case MaintMSResume:
		if err := needIndex(); err != nil {
			return "", err
		}
		s := "ALTER INDEX " + index + " ON " + table + " RESUME"
		m, err := minutes()
		if err != nil {
			return "", err
		}
		if m != "" {
			s += " WITH (" + m + ")"
		}
		return s, nil
	case MaintMSAbort:
		if err := needIndex(); err != nil {
			return "", err
		}
		return "ALTER INDEX " + index + " ON " + table + " ABORT", nil
	case MaintMSCheckDB:
		if err := whole(); err != nil {
			return "", err
		}
		s := "DBCC CHECKDB WITH NO_INFOMSGS, ALL_ERRORMSGS"
		switch opts["physicalOnly"] {
		case "":
		case "on":
			s += ", PHYSICAL_ONLY"
		default:
			return "", errors.New(`physicalOnly is "on" or left out`)
		}
		return s, nil
	case MaintMSHistory:
		if err := whole(); err != nil {
			return "", err
		}
		days := MaintMSHistoryDays
		if v := opts["days"]; v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 7 || n > 3650 {
				return "", errors.New("keep 7 to 3650 days of history")
			}
			days = n
		}
		return "DECLARE @before datetime = DATEADD(day, -" + strconv.Itoa(days) + ", GETDATE());\n" +
			"EXEC msdb.dbo.sp_delete_backuphistory @oldest_date = @before;\n" +
			"EXEC msdb.dbo.sp_purge_jobhistory @oldest_date = @before;", nil
	case MaintMSErrorLog:
		if err := whole(); err != nil {
			return "", err
		}
		return "EXEC sys.sp_cycle_errorlog", nil
	}
	return "", fmt.Errorf("unknown maintenance kind %q", kind)
}

/* ── Survey ─────────────────────────────────────────────────────────────── */

// MSMaintSurvey is what a SQL Server survey found, for the database it was
// run in.
type MSMaintSurvey struct {
	Version string `json:"version"`
	Edition string `json:"edition"`
	// Online says the edition rebuilds indexes online (Enterprise,
	// Developer, Azure); Resumable that it can pause a rebuild (and is
	// SQL Server 2017 or later).
	Online    bool `json:"online"`
	Resumable bool `json:"resumable"`
	// Secondary says this database is a secondary replica of an
	// availability group here: maintenance runs on the primary.
	Secondary     bool  `json:"secondary,omitempty"`
	DatabaseBytes int64 `json:"databaseBytes"`
	// DataFreeBytes and DataDiskBytes are the disk the database's data
	// file is on; zero when SQL Server did not say.
	DataFreeBytes int64 `json:"dataFreeBytes,omitempty"`
	DataDiskBytes int64 `json:"dataDiskBytes,omitempty"`
	// LastGoodCheckDB is when CHECKDB last found the database clean; nil
	// when it never has.
	LastGoodCheckDB *time.Time        `json:"lastGoodCheckDb,omitempty"`
	SuspectPages    []MSSuspectPage   `json:"suspectPages"`
	Indexes         []MSMaintIndex    `json:"indexes"`
	Stats           []MSMaintStat     `json:"stats"`
	Paused          []MSPausedRebuild `json:"paused"`
	// BackupHistoryRows and JobHistoryRows count msdb's history, and
	// HistoryOldest is its oldest backup.
	BackupHistoryRows int64      `json:"backupHistoryRows"`
	JobHistoryRows    int64      `json:"jobHistoryRows"`
	HistoryOldest     *time.Time `json:"historyOldest,omitempty"`
	// ErrorLogBytes is the size of the current error log, and
	// ErrorLogSince when it was started (when the last one was cycled).
	ErrorLogBytes int64      `json:"errorLogBytes"`
	ErrorLogSince *time.Time `json:"errorLogSince,omitempty"`
	Truncated     bool       `json:"truncated,omitempty"`
}

// MSSuspectPage is a page SQL Server found damaged.
type MSSuspectPage struct {
	File       int       `json:"file"`
	Page       int64     `json:"page"`
	Event      string    `json:"event"`
	Errors     int       `json:"errors"`
	LastUpdate time.Time `json:"lastUpdate"`
}

// MSMaintIndex is one index's size and fragmentation, from a LIMITED scan.
type MSMaintIndex struct {
	Schema string `json:"schema"`
	Table  string `json:"table"`
	Name   string `json:"name"`
	// Clustered is the table itself; the rest are its other indexes.
	Clustered bool    `json:"clustered,omitempty"`
	Pages     int64   `json:"pages"`
	Frag      float64 `json:"frag"`
	// NoOnline says an online rebuild is refused for it (an XML or
	// spatial index, or one on a column such as text or image).
	NoOnline bool `json:"noOnline,omitempty"`
}

// MSMaintStat is one statistics object with changes since its update.
type MSMaintStat struct {
	Schema        string     `json:"schema"`
	Table         string     `json:"table"`
	Name          string     `json:"name"`
	Rows          int64      `json:"rows"`
	Modifications int64      `json:"modifications"`
	Updated       *time.Time `json:"updated,omitempty"`
}

// MSPausedRebuild is a resumable rebuild left paused.
type MSPausedRebuild struct {
	Schema   string    `json:"schema"`
	Table    string    `json:"table"`
	Index    string    `json:"index"`
	Percent  float64   `json:"percent"`
	PausedAt time.Time `json:"pausedAt"`
}
