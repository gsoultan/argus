package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
SQL Server maintenance (tunnel/maint_mssql.go): one run, and the survey.

The agent signs in as the admin login twice: one connection, in the run's
database, sends the statement and blocks until SQL Server is done with it;
the other reads its progress every few seconds from sys.dm_exec_requests (and
sys.index_resumable_operations for a resumable rebuild, which is where a
rebuild says how far it is). A cancel is SQL Server's own: KILL of the first
connection's session, which rolls the statement back, or for a resumable
rebuild ALTER INDEX … PAUSE, which keeps what it has built for ms.resume.
*/

// msMaintTarget is what a run's target measures and where it lives.
type msMaintTarget struct {
	bytes int64
	free  int64
	disk  int64
}

// msMaint runs the grant's one statement and reports how it went.
func (j *backupJob) msMaint(ctx context.Context) tunnel.BackupResult {
	g := *j.b.Maint
	stmt, err := tunnel.MaintText(g.Kind, g.Target, g.Options)
	if err != nil {
		return j.fail("start", err)
	}
	res := tunnel.MaintResult{Statement: stmt}
	out := func(r tunnel.BackupResult) tunnel.BackupResult {
		r.Maint = &res
		return r
	}

	// 1. What it is now, and whether it may run here.
	j.progress("checking", "", -1)
	hctx, hcancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
	defer hcancel()
	mon, err := j.msMaintConn(hctx)
	if err != nil {
		return out(j.fail("checking", err))
	}
	defer mon.close()
	head, err := msSurveyHead(hctx, mon)
	if err != nil {
		return out(j.fail("checking", err))
	}
	if why := msMaintRefusal(g, head); why != "" {
		return out(j.fail("checking", errors.New(why)))
	}
	before, err := msMaintMeasure(hctx, mon, g)
	if err != nil {
		return out(j.fail("checking", err))
	}
	res.BytesBefore = before.bytes
	if msMaintCopies(g.Kind) {
		if why := msMaintRoom(before, g.MinFreeBytes); why != "" {
			return out(j.fail("checking", errors.New(why)))
		}
	}

	// 2. The statement, on its own connection, with progress read beside it.
	j.progress("running", "", -1)
	runCtx, stopRun := context.WithCancel(context.WithoutCancel(ctx))
	defer stopRun()
	run, err := j.msMaintConn(hctx)
	if err != nil {
		return out(j.fail("running", err))
	}
	defer run.close()
	// One session for the SET and the statement: the pool would reset
	// the session between them.
	rc, err := run.db.Conn(hctx)
	if err != nil {
		return out(j.fail("running", errors.New(mssqlMessage(err))))
	}
	defer rc.Close()
	var spid int
	if err := rc.QueryRowContext(hctx, `SELECT @@SPID`).Scan(&spid); err != nil {
		return out(j.fail("running", errors.New(mssqlMessage(err))))
	}
	lock := -1
	if tunnel.MaintBlocksWhileWaiting(g.Kind) {
		lock = g.LockTimeoutMS
		if lock == 0 {
			lock = tunnel.MaintLockTimeoutMS
		}
	}
	if _, err := rc.ExecContext(hctx, "SET LOCK_TIMEOUT "+strconv.Itoa(lock)); err != nil {
		return out(j.fail("running", errors.New(mssqlMessage(err))))
	}
	done := make(chan error, 1)
	go func() {
		_, err := rc.ExecContext(runCtx, stmt)
		done <- err
	}()

	tick := time.NewTicker(maintSample)
	defer tick.Stop()
	var ranErr error
	cancelled := false
wait:
	for {
		select {
		case ranErr = <-done:
			break wait
		case <-tick.C:
			pctx, pcancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
			if p, err := msMaintProgressOf(pctx, mon, g, spid); err == nil {
				j.maintProgress(p)
			}
			pcancel()
		case <-ctx.Done():
			cancelled = true
			j.progress("cancelling", "", -1)
			cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
			if tunnel.MaintResumable(g.Kind, g.Options) {
				res.Paused = mon.exec(cctx, msPauseText(g.Target)) == nil
			}
			if !res.Paused {
				_ = mon.exec(cctx, "KILL "+strconv.Itoa(spid))
			}
			ccancel()
			select {
			case ranErr = <-done:
			case <-time.After(maintCancelWait):
				stopRun()
				ranErr = <-done
			}
			break wait
		}
	}
	mctx, mcancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
	defer mcancel()
	if cancelled {
		res.Cancelled = true
		return out(tunnel.BackupResult{Stage: "cancelled", Error: "cancelled", ServerVersion: head.Version})
	}
	if ranErr != nil {
		// A resumable rebuild that reached its time limit pauses itself and
		// says so as an error: it did what was asked.
		if tunnel.MaintResumable(g.Kind, g.Options) && msPausedNow(mctx, mon, g.Target) {
			res.Paused = true
			return out(tunnel.BackupResult{OK: true, ServerVersion: head.Version})
		}
		return out(j.fail("running", errors.New(msMaintError(ranErr))))
	}

	// A resumable rebuild that reached its time limit may end quietly,
	// paused.
	if tunnel.MaintResumable(g.Kind, g.Options) && msPausedNow(mctx, mon, g.Target) {
		res.Paused = true
	}

	// 3. What it is after.
	j.progress("measuring", "", -1)
	if after, err := msMaintMeasure(mctx, mon, g); err == nil {
		res.BytesAfter = after.bytes
	}
	return out(tunnel.BackupResult{OK: true, ServerVersion: head.Version})
}

// msMaintConn signs in as the admin login, in the job's database: the
// connection is opened there, so the pool's reset between statements
// keeps it there too.
func (j *backupJob) msMaintConn(ctx context.Context) (*mssqlAdmin, error) {
	a, err := j.msConn(ctx)
	if err != nil {
		return nil, err
	}
	defer a.close()
	if _, err := mssqlNameOf(j.b.Name); err != nil {
		return nil, err
	}
	h, err := mssqlOpen(j.b.Host, j.b.Port, a.user, a.pw, j.b.Name)
	if err != nil {
		return nil, err
	}
	h.SetMaxOpenConns(1)
	h.SetMaxIdleConns(1)
	var here string
	if err := h.QueryRowContext(ctx, `SELECT DB_NAME()`).Scan(&here); err != nil {
		_ = h.Close()
		return nil, errors.New(mssqlMessage(err))
	}
	if here != j.b.Name {
		_ = h.Close()
		return nil, fmt.Errorf("SQL Server opened %s instead of %s", here, j.b.Name)
	}
	return &mssqlAdmin{db: h, version: a.version, edition: a.edition}, nil
}

// mssqlNameOf quotes a database name the grant carries.
func mssqlNameOf(name string) (string, error) {
	if name == "" {
		return "", errors.New("the grant names no database")
	}
	return tunnel.MSSQLIdent(name), nil
}

// msMaintCopies says a kind writes a second copy of what it rebuilds.
func msMaintCopies(kind string) bool {
	return kind == tunnel.MaintMSRebuild || kind == tunnel.MaintMSRebuildOffline || kind == tunnel.MaintMSResume
}

// msMaintRefusal says why a run may not start on this server.
func msMaintRefusal(g tunnel.GrantMaint, h msHead) string {
	if h.secondary {
		return "this database is a secondary replica here; maintenance runs on the primary, and reaches the secondaries through it"
	}
	if (g.Kind == tunnel.MaintMSRebuild || g.Kind == tunnel.MaintMSResume) && !h.online {
		return "rebuilding without locking the table needs SQL Server's Enterprise or Developer edition; this server is " +
			h.Edition + ": reorganize the index instead, or rebuild it offline in a window, which locks the table while it runs"
	}
	if tunnel.MaintResumable(g.Kind, g.Options) || g.Kind == tunnel.MaintMSAbort {
		if !h.resumable {
			return "pausing a rebuild needs SQL Server 2017 or later on Enterprise or Developer; this server runs " + h.Version
		}
	}
	return ""
}

// msMaintRoom says why a rebuild may not start: it writes the index again
// beside the old one, so it needs that much free on the data file's disk on
// top of the reserve. Empty is room enough, or a disk SQL Server would not
// measure.
func msMaintRoom(t msMaintTarget, floor int64) string {
	if t.disk <= 0 {
		return ""
	}
	if floor <= 0 {
		floor = tunnel.DiskReserve(t.disk)
	}
	if need := t.bytes + floor; t.free < need {
		return fmt.Sprintf("rebuilding needs %s free for the new copy and %s to spare, %s in all; the data file's disk has %s",
			humanBytes(t.bytes), humanBytes(floor), humanBytes(need), humanBytes(t.free))
	}
	return ""
}

// msMaintMeasure is the target's size: the index, the table's indexes, the
// table, or the database's data files; and the data disk's free space.
func msMaintMeasure(ctx context.Context, a *mssqlAdmin, g tunnel.GrantMaint) (msMaintTarget, error) {
	var t msMaintTarget
	var free, disk sql.NullInt64
	_ = a.db.QueryRowContext(ctx, `SELECT TOP 1 vs.available_bytes, vs.total_bytes FROM sys.database_files f
		CROSS APPLY sys.dm_os_volume_stats(DB_ID(), f.file_id) vs WHERE f.type = 0`).Scan(&free, &disk)
	t.free, t.disk = free.Int64, disk.Int64

	tg := g.Target
	var (
		n   sql.NullInt64
		err error
	)
	table := ""
	if tg.Table != "" {
		table = tunnel.MSSQLIdent(tg.Schema) + "." + tunnel.MSSQLIdent(tg.Table)
	}
	switch {
	case table == "":
		err = a.db.QueryRowContext(ctx, `SELECT SUM(CAST(size AS bigint)) * 8192 FROM sys.database_files WHERE type = 0`).Scan(&n)
	case tg.Index != "" && g.Kind != tunnel.MaintMSStats:
		err = a.db.QueryRowContext(ctx, `SELECT SUM(ps.used_page_count) * 8192 FROM sys.dm_db_partition_stats ps
			JOIN sys.indexes i ON i.object_id = ps.object_id AND i.index_id = ps.index_id
			WHERE ps.object_id = OBJECT_ID(@p1) AND i.name = @p2`, table, tg.Index).Scan(&n)
	case g.Kind == tunnel.MaintMSStats:
		err = a.db.QueryRowContext(ctx, `SELECT SUM(used_page_count) * 8192 FROM sys.dm_db_partition_stats
			WHERE object_id = OBJECT_ID(@p1)`, table).Scan(&n)
	default:
		err = a.db.QueryRowContext(ctx, `SELECT SUM(used_page_count) * 8192 FROM sys.dm_db_partition_stats
			WHERE object_id = OBJECT_ID(@p1) AND index_id > 0`, table).Scan(&n)
	}
	if err != nil {
		return t, errors.New(mssqlMessage(err))
	}
	if !n.Valid {
		return t, fmt.Errorf("%s is not in this database (dropped or renamed since it was picked?)", tg)
	}
	t.bytes = n.Int64
	return t, nil
}

// msPauseText pauses the resumable rebuild of t's index.
func msPauseText(t tunnel.MaintTarget) string {
	return "ALTER INDEX " + tunnel.MSSQLIdent(t.Index) + " ON " + tunnel.MSSQLIdent(t.Schema) + "." + tunnel.MSSQLIdent(t.Table) + " PAUSE"
}

// msPausedNow says the rebuild of t's index is paused.
func msPausedNow(ctx context.Context, a *mssqlAdmin, t tunnel.MaintTarget) bool {
	var one int
	err := a.db.QueryRowContext(ctx, `SELECT 1 FROM sys.index_resumable_operations
		WHERE object_id = OBJECT_ID(@p1) AND name = @p2 AND state = 1`,
		tunnel.MSSQLIdent(t.Schema)+"."+tunnel.MSSQLIdent(t.Table), t.Index).Scan(&one)
	return err == nil
}

// msMaintProgressOf reads where the run's session is: what it waits on, and
// how far it is, from the request (reorganize, CHECKDB) or from the
// resumable operation (a resumable rebuild says it there only).
func msMaintProgressOf(ctx context.Context, a *mssqlAdmin, g tunnel.GrantMaint, spid int) (tunnel.MaintProgress, error) {
	p := tunnel.MaintProgress{PID: spid}
	var (
		cmd, wait string
		pct       float64
		blocker   int
	)
	err := a.db.QueryRowContext(ctx, `SELECT r.command, CAST(r.percent_complete AS float), ISNULL(r.wait_type, ''), ISNULL(r.blocking_session_id, 0)
		FROM sys.dm_exec_requests r WHERE r.session_id = @p1`, spid).Scan(&cmd, &pct, &wait, &blocker)
	if errors.Is(err, sql.ErrNoRows) {
		p.Phase = "running"
		return p, nil
	}
	if err != nil {
		return p, err
	}
	p.Phase = strings.ToLower(strings.TrimSpace(cmd))
	if tunnel.MaintResumable(g.Kind, g.Options) {
		var rp sql.NullFloat64
		if a.db.QueryRowContext(ctx, `SELECT CAST(percent_complete AS float) FROM sys.index_resumable_operations
			WHERE object_id = OBJECT_ID(@p1) AND name = @p2`,
			tunnel.MSSQLIdent(g.Target.Schema)+"."+tunnel.MSSQLIdent(g.Target.Table), g.Target.Index).Scan(&rp) == nil && rp.Valid {
			pct = rp.Float64
		}
	}
	if pct > 0 {
		p.Done, p.Total, p.Unit = int64(pct*10), 1000, "percent"
	}
	switch {
	case blocker > 0:
		p.Waiting = fmt.Sprintf("a lock session %d holds (%s)", blocker, wait)
	case strings.HasPrefix(wait, "LCK_M_"):
		p.Waiting = "a lock (" + wait + ")"
	}
	return p, nil
}

// msMaintError words what SQL Server said for the console.
func msMaintError(err error) string {
	e := mssqlMessage(err)
	for _, m := range msErrors(err) {
		switch m.Number {
		case 1222:
			return "it waited longer than its lock limit for a lock another session holds, and gave up rather than make every query queue behind it: " + e
		case 1505:
			return "the rebuilt index found duplicate rows, so the table already breaks its unique rule; the old index is still in place: " + e
		case 8928, 8939, 8976, 8978, 2533, 2534, 8909, 8906:
			return "CHECKDB found damage. Restore from a backup rather than repair, which loses data: " + e
		}
	}
	return e
}

/* ── The survey ─────────────────────────────────────────────────────────── */

// msHead is what every SQL Server maintenance step reads first.
type msHead struct {
	Version, Edition  string
	engineEdition     int
	online, resumable bool
	secondary         bool
	bytes             int64
	// offset is the server's clock, minutes east of UTC: SQL Server's
	// datetime columns carry no zone.
	offset int
}

func msSurveyHead(ctx context.Context, a *mssqlAdmin) (msHead, error) {
	var h msHead
	var bytes sql.NullInt64
	var secondary int
	err := a.db.QueryRowContext(ctx, `SELECT CAST(SERVERPROPERTY('ProductVersion') AS nvarchar(128)),
		CAST(SERVERPROPERTY('Edition') AS nvarchar(128)), CAST(SERVERPROPERTY('EngineEdition') AS int),
		(SELECT SUM(CAST(size AS bigint)) * 8192 FROM sys.database_files WHERE type = 0),
		CASE WHEN EXISTS (SELECT 1 FROM sys.dm_hadr_database_replica_states s
			WHERE s.database_id = DB_ID() AND s.is_local = 1 AND s.is_primary_replica = 0) THEN 1 ELSE 0 END,
		DATEPART(TZOFFSET, SYSDATETIMEOFFSET())`).Scan(&h.Version, &h.Edition, &h.engineEdition, &bytes, &secondary, &h.offset)
	if err != nil {
		return h, errors.New(mssqlMessage(err))
	}
	h.bytes, h.secondary = bytes.Int64, secondary == 1
	// Enterprise and Developer report 3; Azure SQL Database 5 and Managed
	// Instance 8 have every edition feature.
	h.online = h.engineEdition == 3 || h.engineEdition == 5 || h.engineEdition == 8
	maj, _ := versionParts(h.Version)
	h.resumable = h.online && (maj >= 14 || h.engineEdition != 3)
	return h, nil
}

// msMaintSurvey reads what a SQL Server database's upkeep depends on. It
// reads catalog views and DMVs, and scans no data: index fragmentation is a
// LIMITED scan of the 500 largest indexes, which reads their upper levels
// only.
func (j *backupJob) msMaintSurvey(ctx context.Context) tunnel.BackupResult {
	j.progress("reading", "", -1)
	sctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	a, err := j.msMaintConn(sctx)
	if err != nil {
		return j.fail("reading", err)
	}
	defer a.close()
	s, err := msMaintSurveyOf(sctx, a)
	if err != nil {
		return j.fail("reading", err)
	}
	return tunnel.BackupResult{OK: true, ServerVersion: s.Version, MSMaintSurvey: &s}
}

func msMaintSurveyOf(ctx context.Context, a *mssqlAdmin) (tunnel.MSMaintSurvey, error) {
	h, err := msSurveyHead(ctx, a)
	if err != nil {
		return tunnel.MSMaintSurvey{}, err
	}
	utc := func(t time.Time) time.Time {
		return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC).
			Add(-time.Duration(h.offset) * time.Minute)
	}
	s := tunnel.MSMaintSurvey{Version: h.Version, Edition: h.Edition, Online: h.online, Resumable: h.resumable,
		Secondary: h.secondary, DatabaseBytes: h.bytes,
		SuspectPages: []tunnel.MSSuspectPage{}, Indexes: []tunnel.MSMaintIndex{}, Stats: []tunnel.MSMaintStat{}, Paused: []tunnel.MSPausedRebuild{}}
	var free, disk sql.NullInt64
	_ = a.db.QueryRowContext(ctx, `SELECT TOP 1 vs.available_bytes, vs.total_bytes FROM sys.database_files f
		CROSS APPLY sys.dm_os_volume_stats(DB_ID(), f.file_id) vs WHERE f.type = 0`).Scan(&free, &disk)
	s.DataFreeBytes, s.DataDiskBytes = free.Int64, disk.Int64

	if t, ok, err := msLastGoodCheckDB(ctx, a); err != nil {
		return s, err
	} else if ok {
		t = utc(t)
		s.LastGoodCheckDB = &t
	}

	rows, err := a.db.QueryContext(ctx, `SELECT file_id, page_id, event_type, error_count, last_update_date
		FROM msdb.dbo.suspect_pages WHERE database_id = DB_ID() AND event_type IN (1, 2, 3) ORDER BY last_update_date DESC`)
	if err != nil {
		return s, errors.New(mssqlMessage(err))
	}
	for rows.Next() {
		var p tunnel.MSSuspectPage
		var ev int
		if err := rows.Scan(&p.File, &p.Page, &ev, &p.Errors, &p.LastUpdate); err != nil {
			rows.Close()
			return s, err
		}
		p.Event = map[int]string{1: "read error (823 or 824)", 2: "bad checksum", 3: "torn page"}[ev]
		p.LastUpdate = utc(p.LastUpdate)
		s.SuspectPages = append(s.SuspectPages, p)
	}
	rows.Close()

	rows, err = a.db.QueryContext(ctx, msSurveyIndexesSQL, tunnel.MaintSurveyMax)
	if err != nil {
		return s, errors.New(mssqlMessage(err))
	}
	for rows.Next() {
		var x tunnel.MSMaintIndex
		var typ, noOnline int
		var frag sql.NullFloat64
		if err := rows.Scan(&x.Schema, &x.Table, &x.Name, &typ, &x.Pages, &frag, &noOnline); err != nil {
			rows.Close()
			return s, err
		}
		x.Clustered, x.Frag, x.NoOnline = typ == 1, frag.Float64, noOnline == 1
		s.Indexes = append(s.Indexes, x)
	}
	rows.Close()

	rows, err = a.db.QueryContext(ctx, msSurveyStatsSQL, tunnel.MaintSurveyMax)
	if err != nil {
		return s, errors.New(mssqlMessage(err))
	}
	for rows.Next() {
		var x tunnel.MSMaintStat
		var upd sql.NullTime
		if err := rows.Scan(&x.Schema, &x.Table, &x.Name, &x.Rows, &x.Modifications, &upd); err != nil {
			rows.Close()
			return s, err
		}
		if upd.Valid {
			t := utc(upd.Time)
			x.Updated = &t
		}
		s.Stats = append(s.Stats, x)
	}
	rows.Close()
	s.Truncated = len(s.Indexes) >= tunnel.MaintSurveyMax || len(s.Stats) >= tunnel.MaintSurveyMax

	if maj, _ := versionParts(h.Version); maj >= 14 || h.engineEdition != 3 {
		rows, err = a.db.QueryContext(ctx, `SELECT sc.name, o.name, r.name, CAST(r.percent_complete AS float), r.last_pause_time
			FROM sys.index_resumable_operations r JOIN sys.objects o ON o.object_id = r.object_id
			JOIN sys.schemas sc ON sc.schema_id = o.schema_id WHERE r.state = 1`)
		if err != nil {
			return s, errors.New(mssqlMessage(err))
		}
		for rows.Next() {
			var x tunnel.MSPausedRebuild
			var at sql.NullTime
			if err := rows.Scan(&x.Schema, &x.Table, &x.Index, &x.Percent, &at); err != nil {
				rows.Close()
				return s, err
			}
			if at.Valid {
				x.PausedAt = utc(at.Time)
			}
			s.Paused = append(s.Paused, x)
		}
		rows.Close()
	}

	var oldest sql.NullTime
	if err := a.db.QueryRowContext(ctx, `SELECT (SELECT COUNT_BIG(*) FROM msdb.dbo.backupset), (SELECT COUNT_BIG(*) FROM msdb.dbo.sysjobhistory),
		(SELECT MIN(backup_finish_date) FROM msdb.dbo.backupset)`).Scan(&s.BackupHistoryRows, &s.JobHistoryRows, &oldest); err != nil {
		return s, errors.New(mssqlMessage(err))
	}
	if oldest.Valid {
		t := utc(oldest.Time)
		s.HistoryOldest = &t
	}
	if b, since, err := msErrorLog(ctx, a); err == nil {
		s.ErrorLogBytes = b
		if since != nil {
			t := utc(*since)
			s.ErrorLogSince = &t
		}
	}
	return s, nil
}

// msSurveyIndexesSQL: the largest indexes of at least 1,000 pages (8 MB),
// with their fragmentation from a LIMITED scan, and whether an online
// rebuild is refused for them: a clustered index of a table with a text,
// ntext or image column, or an XML or spatial index.
const msSurveyIndexesSQL = `WITH big AS (
	SELECT TOP (@p1) i.object_id, i.index_id, SUM(ps.used_page_count) AS pages
	FROM sys.indexes i
	JOIN sys.dm_db_partition_stats ps ON ps.object_id = i.object_id AND ps.index_id = i.index_id
	JOIN sys.objects o ON o.object_id = i.object_id
	WHERE o.type = 'U' AND o.is_ms_shipped = 0 AND i.index_id > 0 AND i.is_disabled = 0 AND i.is_hypothetical = 0
	GROUP BY i.object_id, i.index_id
	HAVING SUM(ps.used_page_count) >= 1000
	ORDER BY pages DESC)
SELECT sc.name, o.name, i.name, i.type, b.pages, f.frag,
	CASE WHEN i.type IN (3, 4) OR (i.type = 1 AND EXISTS (SELECT 1 FROM sys.columns c
		WHERE c.object_id = i.object_id AND c.system_type_id IN (34, 35, 99))) THEN 1 ELSE 0 END
FROM big b
JOIN sys.indexes i ON i.object_id = b.object_id AND i.index_id = b.index_id
JOIN sys.objects o ON o.object_id = b.object_id
JOIN sys.schemas sc ON sc.schema_id = o.schema_id
CROSS APPLY (SELECT MAX(avg_fragmentation_in_percent) AS frag
	FROM sys.dm_db_index_physical_stats(DB_ID(), b.object_id, b.index_id, NULL, 'LIMITED')
	WHERE alloc_unit_type_desc = 'IN_ROW_DATA') f
WHERE i.type IN (1, 2)
ORDER BY b.pages DESC`

// msSurveyStatsSQL: the statistics with the most changes since their
// update.
const msSurveyStatsSQL = `SELECT TOP (@p1) sc.name, o.name, st.name, ISNULL(sp.rows, 0), sp.modification_counter, sp.last_updated
FROM sys.stats st
JOIN sys.objects o ON o.object_id = st.object_id
JOIN sys.schemas sc ON sc.schema_id = o.schema_id
CROSS APPLY sys.dm_db_stats_properties(st.object_id, st.stats_id) sp
WHERE o.type = 'U' AND o.is_ms_shipped = 0 AND sp.modification_counter > 0
ORDER BY sp.modification_counter DESC`

// msLastGoodCheckDB reads when CHECKDB last found the current database
// clean, from the boot page: DBCC DBINFO is what every SQL Server 2016 has
// (DATABASEPROPERTYEX only gained it in later updates). Never is false.
func msLastGoodCheckDB(ctx context.Context, a *mssqlAdmin) (time.Time, bool, error) {
	rows, err := a.db.QueryContext(ctx, `DBCC DBINFO WITH TABLERESULTS, NO_INFOMSGS`)
	if err != nil {
		return time.Time{}, false, errors.New(mssqlMessage(err))
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var best time.Time
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return time.Time{}, false, err
		}
		if len(vals) < 4 || vals[2].String != "dbi_dbccLastKnownGood" {
			continue
		}
		t, err := time.Parse("2006-01-02 15:04:05.000", strings.TrimSpace(vals[3].String))
		if err == nil && t.After(best) {
			best = t
		}
	}
	if best.Year() <= 1900 {
		return time.Time{}, false, rows.Err()
	}
	return best, true, rows.Err()
}

// msErrorLog is the current error log's size and when it began: when the
// one before it was last written. sp_enumerrorlogs gives that date as text
// in the session's language; one it does not recognize reads as unknown.
func msErrorLog(ctx context.Context, a *mssqlAdmin) (int64, *time.Time, error) {
	rows, err := a.db.QueryContext(ctx, `EXEC sys.sp_enumerrorlogs`)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	var size int64
	var since *time.Time
	for rows.Next() {
		var n int
		var at string
		var b int64
		if err := rows.Scan(&n, &at, &b); err != nil {
			return 0, nil, err
		}
		switch n {
		case 0:
			size = b
		case 1:
			if t, ok := msLogDate(at); ok {
				since = &t
			}
		}
	}
	return size, since, rows.Err()
}

// msLogDate reads sp_enumerrorlogs's date, as us_english and ISO write it.
func msLogDate(s string) (time.Time, bool) {
	s = strings.Join(strings.Fields(s), " ")
	for _, f := range []string{"01/02/2006 15:04", "2006-01-02 15:04", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(f, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}
