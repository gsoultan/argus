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
MySQL and MariaDB maintenance (tunnel/maint_mysql.go): one run, and the
survey.

The agent signs in as the administrator twice, in the run's database: one
connection sends the statement and reads the rows ANALYZE, OPTIMIZE and
CHECK TABLE answer with (they report a failure as a row, not as an error);
the other reads its progress every few seconds and, to cancel, sends KILL
QUERY for the first, which rolls the statement back.

Progress: MariaDB keeps a percentage for ALTER, OPTIMIZE and CHECK in its
process list. MySQL keeps one in performance_schema's stage events, which
are off unless the server turned them on; Argus does not change that, so
without them a run says what it is doing but not how far it is.

Every run waits at most a few seconds for its metadata lock
(lock_wait_timeout): a statement queued for one holds up every query behind
it on that table.
*/

// myMaintTarget is a table's size and engine, and the data disk's room.
type myMaintTarget struct {
	engine   string
	bytes    int64
	fulltext bool
	free     int64
	disk     int64
}

// myMaintHead is what every MySQL maintenance step reads first.
type myMaintHead struct {
	version       string
	mariaDB       bool
	readOnly      bool
	histograms    bool
	filePerTable  bool
	dataDir       string
	databaseBytes int64
}

// myMaintConn is the administrator's pool, in the job's database, with one
// connection held for the caller.
type myMaintConn struct {
	pool *sql.DB
	c    *sql.Conn
}

func (m *myMaintConn) close() {
	_ = m.c.Close()
	_ = m.pool.Close()
}

func (m *myMaintConn) exec(ctx context.Context, q string, args ...any) error {
	_, err := m.c.ExecContext(ctx, q, args...)
	return err
}

// myMaintOpen signs in as the administrator, in the job's database, and
// holds one connection: a SET stays on the session it was made in.
func (j *backupJob) myMaintOpen(ctx context.Context) (*myMaintConn, error) {
	if err := j.myMaintDatabase(); err != nil {
		return nil, err
	}
	a, err := j.myConn(ctx)
	if err != nil {
		return nil, err
	}
	w := a.way
	a.close()
	pool := w.open(w.user, w.pw, j.b.Name)
	pool.SetMaxOpenConns(1)
	c, err := pool.Conn(ctx)
	if err != nil {
		_ = pool.Close()
		return nil, errors.New(mysqlMessage(err))
	}
	m := &myMaintConn{pool: pool, c: c}
	var here sql.NullString
	if err := c.QueryRowContext(ctx, `SELECT DATABASE()`).Scan(&here); err != nil {
		m.close()
		return nil, errors.New(mysqlMessage(err))
	}
	if here.String != j.b.Name {
		m.close()
		return nil, fmt.Errorf("MySQL opened %q instead of %s", here.String, j.b.Name)
	}
	// MySQL 8 caches table sizes for a day unless told: the sizes before
	// and after a rebuild must be today's.
	_ = m.exec(ctx, `SET SESSION information_schema_stats_expiry = 0`)
	return m, nil
}

// myMaintDatabase checks the database name the grant carries.
func (j *backupJob) myMaintDatabase() error {
	if j.b.Name == "" {
		return errors.New("the grant names no database")
	}
	return nil
}

// myMaint runs the grant's one statement and reports how it went.
func (j *backupJob) myMaint(ctx context.Context) tunnel.BackupResult {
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
	mon, err := j.myMaintOpen(hctx)
	if err != nil {
		return out(j.fail("checking", err))
	}
	defer mon.close()
	head, err := mySurveyHead(hctx, mon)
	if err != nil {
		return out(j.fail("checking", err))
	}
	if g.Target.Schema != j.b.Name {
		return out(j.fail("checking", fmt.Errorf("the run is for %s, but this grant is for the database %s", g.Target.Schema, j.b.Name)))
	}
	before, err := myMaintMeasure(hctx, mon, g.Target, head)
	if err != nil {
		return out(j.fail("checking", err))
	}
	if why := myMaintRefusal(g, j.b.Name, head, before); why != "" {
		return out(j.fail("checking", errors.New(why)))
	}
	res.BytesBefore = before.bytes

	// 2. The statement, on its own connection, with progress read beside it.
	j.progress("running", "", -1)
	run, err := j.myMaintOpen(hctx)
	if err != nil {
		return out(j.fail("running", err))
	}
	defer run.close()
	var id int64
	if err := run.c.QueryRowContext(hctx, `SELECT CONNECTION_ID()`).Scan(&id); err != nil {
		return out(j.fail("running", errors.New(mysqlMessage(err))))
	}
	wait := g.LockTimeoutMS
	if wait == 0 {
		wait = tunnel.MaintLockTimeoutMS
	}
	if err := run.exec(hctx, "SET SESSION lock_wait_timeout = "+strconv.Itoa(max(1, wait/1000))); err != nil {
		return out(j.fail("running", errors.New(mysqlMessage(err))))
	}
	runCtx, stopRun := context.WithCancel(context.WithoutCancel(ctx))
	defer stopRun()
	done := make(chan error, 1)
	go func() { done <- myMaintSend(runCtx, run, stmt) }()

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
			if p, err := myMaintProgressOf(pctx, mon, head, id); err == nil {
				j.maintProgress(p)
			}
			pcancel()
		case <-ctx.Done():
			cancelled = true
			j.progress("cancelling", "", -1)
			cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
			_ = mon.exec(cctx, "KILL QUERY "+strconv.FormatInt(id, 10))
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
	if cancelled {
		res.Cancelled = true
		return out(tunnel.BackupResult{Stage: "cancelled", Error: "cancelled", ServerVersion: head.version})
	}
	if ranErr != nil {
		return out(j.fail("running", ranErr))
	}

	// 3. What it is after.
	j.progress("measuring", "", -1)
	mctx, mcancel := context.WithTimeout(context.WithoutCancel(ctx), maintHelperWait)
	defer mcancel()
	if after, err := myMaintMeasure(mctx, mon, g.Target, head); err == nil {
		res.BytesAfter = after.bytes
	}
	return out(tunnel.BackupResult{OK: true, ServerVersion: head.version})
}

// myMaintSend sends the statement and reads its answer. ANALYZE, OPTIMIZE
// and CHECK TABLE say how each table went as rows of Msg_type and Msg_text,
// so a failure there is a row; ALTER TABLE answers like any statement.
func myMaintSend(ctx context.Context, m *myMaintConn, stmt string) error {
	rows, err := m.c.QueryContext(ctx, stmt)
	if err != nil {
		return errors.New(myMaintError(err))
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil || len(cols) < 4 {
		// No answer rows: ALTER TABLE.
		for rows.Next() {
		}
		if err := rows.Err(); err != nil {
			return errors.New(myMaintError(err))
		}
		return nil
	}
	var problems []string
	status := ""
	for rows.Next() {
		var tbl, op, typ, text sql.NullString
		dest := []any{&tbl, &op, &typ, &text}
		for len(dest) < len(cols) {
			dest = append(dest, new(sql.RawBytes))
		}
		if err := rows.Scan(dest...); err != nil {
			return errors.New(myMaintError(err))
		}
		switch strings.ToLower(typ.String) {
		case "error":
			problems = append(problems, text.String)
		case "status":
			status = text.String
		}
	}
	if err := rows.Err(); err != nil {
		return errors.New(myMaintError(err))
	}
	return myMaintAnswer(strings.HasPrefix(stmt, "CHECK TABLE"), status, problems)
}

// myMaintAnswer turns the answer rows into how the run went. A CHECK TABLE
// whose status is not OK found damage, whatever else it said.
func myMaintAnswer(check bool, status string, problems []string) error {
	if check && !strings.EqualFold(status, "OK") && status != "" {
		problems = append(problems, status)
	}
	if len(problems) == 0 {
		return nil
	}
	msg := strings.Join(problems, "; ")
	if check {
		return errors.New("CHECK TABLE found the table damaged. Restore it from a backup, or rebuild it if the server says so: " + msg)
	}
	return errors.New(msg)
}

// myMaintError words what MySQL said for the console.
func myMaintError(err error) string {
	e := mysqlMessage(err)
	switch mysqlErrNo(err) {
	case 1205:
		return "it waited longer than its lock limit for the table, which another session is using, and gave up rather than make every query queue behind it: " + e
	case 1317:
		return "it was stopped: " + e
	case 1146:
		return "the table is not there (dropped or renamed since it was picked?): " + e
	}
	return e
}

// myMaintRefusal says why a run may not start on this server.
func myMaintRefusal(g tunnel.GrantMaint, database string, h myMaintHead, t myMaintTarget) string {
	if g.Target.Schema != database {
		return fmt.Sprintf("the run is for %s, but this grant is for the database %s", g.Target.Schema, database)
	}
	if h.readOnly {
		return "this server takes no writes (read_only), as a replica does; run maintenance on its source, which replicas follow"
	}
	switch g.Kind {
	case tunnel.MaintMyHistogram:
		if !h.histograms {
			if h.mariaDB {
				return "MariaDB builds histograms with ANALYZE … PERSISTENT FOR ALL: update the statistics with that option instead"
			}
			return "histograms need MySQL 8.0 or later; this server runs " + h.version
		}
	case tunnel.MaintMyAnalyze:
		if g.Options["persistent"] == "on" && !h.mariaDB {
			return "PERSISTENT FOR ALL is MariaDB's; on MySQL, build histograms instead"
		}
	case tunnel.MaintMyOptimize:
		if !(tunnel.MyMaintTable{Engine: t.engine, Fulltext: t.fulltext}).OnlineOptimize() {
			why := "it has a FULLTEXT index"
			if !strings.EqualFold(t.engine, "InnoDB") {
				why = "it is " + t.engine + ", not InnoDB"
			}
			return "OPTIMIZE cannot rebuild " + g.Target.String() + " online: " + why + ", so it would copy the table with writes held. " +
				"Use the rebuild that locks writes, in a quiet hour"
		}
	}
	if (g.Kind == tunnel.MaintMyOptimize || g.Kind == tunnel.MaintMyRebuildOffline) && t.disk > 0 {
		floor := g.MinFreeBytes
		if floor <= 0 {
			floor = tunnel.DiskReserve(t.disk)
		}
		if need := t.bytes + floor; t.free < need {
			return fmt.Sprintf("rebuilding needs %s free for the new copy and %s to spare, %s in all; the data directory's disk has %s",
				humanBytes(t.bytes), humanBytes(floor), humanBytes(need), humanBytes(t.free))
		}
	}
	return ""
}

// myMaintMeasure is the table's size and engine, and whether it has a
// FULLTEXT index; and the data directory's disk, when it is on this
// machine.
func myMaintMeasure(ctx context.Context, m *myMaintConn, t tunnel.MaintTarget, h myMaintHead) (myMaintTarget, error) {
	var r myMaintTarget
	var engine sql.NullString
	var data, index, free sql.NullInt64
	err := m.c.QueryRowContext(ctx, `SELECT ENGINE, DATA_LENGTH, INDEX_LENGTH, DATA_FREE FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND TABLE_TYPE = 'BASE TABLE'`, t.Schema, t.Table).Scan(&engine, &data, &index, &free)
	if errors.Is(err, sql.ErrNoRows) {
		return r, fmt.Errorf("%s is not a table in this database (dropped or renamed since it was picked?)", t)
	}
	if err != nil {
		return r, errors.New(mysqlMessage(err))
	}
	r.engine, r.bytes = engine.String, data.Int64+index.Int64
	var n int
	if err := m.c.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.STATISTICS
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND INDEX_TYPE = 'FULLTEXT'`, t.Schema, t.Table).Scan(&n); err != nil {
		return r, errors.New(mysqlMessage(err))
	}
	r.fulltext = n > 0
	if h.dataDir != "" {
		r.free, r.disk = diskSpaceOS(h.dataDir)
	}
	return r, nil
}

// myMaintProgressOf reads where the run's connection is: MariaDB's
// percentage, MySQL's stage events where they are on, and otherwise the
// process list's state.
func myMaintProgressOf(ctx context.Context, m *myMaintConn, h myMaintHead, id int64) (tunnel.MaintProgress, error) {
	p := tunnel.MaintProgress{PID: int(id)}
	var state sql.NullString
	var pct sql.NullFloat64
	if h.mariaDB {
		var stage, maxStage sql.NullInt64
		err := m.c.QueryRowContext(ctx, `SELECT STATE, PROGRESS, STAGE, MAX_STAGE FROM information_schema.PROCESSLIST WHERE ID = ?`, id).
			Scan(&state, &pct, &stage, &maxStage)
		if err != nil {
			return p, err
		}
		if maxStage.Int64 > 1 {
			p.Phase = fmt.Sprintf("stage %d of %d", stage.Int64, maxStage.Int64)
		}
	} else {
		if err := m.c.QueryRowContext(ctx, `SELECT STATE FROM information_schema.PROCESSLIST WHERE ID = ?`, id).Scan(&state); err != nil {
			return p, err
		}
		var event sql.NullString
		var doneN, total sql.NullInt64
		if m.c.QueryRowContext(ctx, `SELECT s.EVENT_NAME, s.WORK_COMPLETED, s.WORK_ESTIMATED
			FROM performance_schema.events_stages_current s JOIN performance_schema.threads t ON t.THREAD_ID = s.THREAD_ID
			WHERE t.PROCESSLIST_ID = ?`, id).Scan(&event, &doneN, &total) == nil {
			p.Phase = strings.TrimPrefix(strings.TrimPrefix(event.String, "stage/innodb/"), "stage/sql/")
			if total.Int64 > 0 {
				pct = sql.NullFloat64{Float64: 100 * float64(doneN.Int64) / float64(total.Int64), Valid: true}
			}
		}
	}
	st := strings.ToLower(state.String)
	if p.Phase == "" {
		p.Phase = st
	}
	if p.Phase == "" {
		p.Phase = "running"
	}
	if pct.Valid && pct.Float64 > 0 {
		p.Done, p.Total, p.Unit = int64(min(pct.Float64, 100)*10), 1000, "percent"
	}
	if strings.Contains(st, "metadata lock") || strings.Contains(st, "table lock") {
		p.Waiting = "a lock on the table another session holds (" + state.String + ")"
	}
	return p, nil
}

/* ── The survey ─────────────────────────────────────────────────────────── */

func mySurveyHead(ctx context.Context, m *myMaintConn) (myMaintHead, error) {
	var h myMaintHead
	var ro, fpt int
	var dir sql.NullString
	var bytes sql.NullInt64
	err := m.c.QueryRowContext(ctx, `SELECT VERSION(), @@read_only, @@innodb_file_per_table, @@datadir,
		(SELECT SUM(DATA_LENGTH + INDEX_LENGTH) FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE())`).
		Scan(&h.version, &ro, &fpt, &dir, &bytes)
	if err != nil {
		return h, errors.New(mysqlMessage(err))
	}
	h.mariaDB = strings.Contains(strings.ToLower(h.version), "mariadb")
	h.readOnly, h.filePerTable, h.dataDir, h.databaseBytes = ro == 1, fpt == 1, dir.String, bytes.Int64
	if !h.mariaDB {
		var sro int
		if m.c.QueryRowContext(ctx, `SELECT @@super_read_only`).Scan(&sro) == nil && sro == 1 {
			h.readOnly = true
		}
		maj, _ := versionParts(h.version)
		h.histograms = maj >= 8
	}
	return h, nil
}

// myMaintSurveyMax is the most tables a survey lists, largest first.
const myMaintSurveyMax = 500

// myMaintSurvey reads what a MySQL database's upkeep depends on, from the
// catalog: no table is read.
func (j *backupJob) myMaintSurvey(ctx context.Context) tunnel.BackupResult {
	j.progress("reading", "", -1)
	sctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	m, err := j.myMaintOpen(sctx)
	if err != nil {
		return j.fail("reading", err)
	}
	defer m.close()
	s, err := myMaintSurveyOf(sctx, m)
	if err != nil {
		return j.fail("reading", err)
	}
	return tunnel.BackupResult{OK: true, ServerVersion: s.Version, MyMaintSurvey: &s}
}

func myMaintSurveyOf(ctx context.Context, m *myMaintConn) (tunnel.MyMaintSurvey, error) {
	h, err := mySurveyHead(ctx, m)
	if err != nil {
		return tunnel.MyMaintSurvey{}, err
	}
	var database sql.NullString
	if err := m.c.QueryRowContext(ctx, `SELECT DATABASE()`).Scan(&database); err != nil {
		return tunnel.MyMaintSurvey{}, errors.New(mysqlMessage(err))
	}
	s := tunnel.MyMaintSurvey{Database: database.String, Version: h.version, MariaDB: h.mariaDB, Histograms: h.histograms, ReadOnly: h.readOnly,
		FilePerTable: h.filePerTable, DatabaseBytes: h.databaseBytes, Tables: []tunnel.MyMaintTable{}}
	rows, err := m.c.QueryContext(ctx, `SELECT t.TABLE_NAME, IFNULL(t.ENGINE, ''), IFNULL(t.TABLE_ROWS, 0), IFNULL(t.DATA_LENGTH, 0),
		IFNULL(t.INDEX_LENGTH, 0), IFNULL(t.DATA_FREE, 0),
		EXISTS (SELECT 1 FROM information_schema.STATISTICS x WHERE x.TABLE_SCHEMA = t.TABLE_SCHEMA AND x.TABLE_NAME = t.TABLE_NAME
			AND x.INDEX_TYPE = 'FULLTEXT')
		FROM information_schema.TABLES t WHERE t.TABLE_SCHEMA = DATABASE() AND t.TABLE_TYPE = 'BASE TABLE'
		ORDER BY IFNULL(t.DATA_LENGTH, 0) + IFNULL(t.INDEX_LENGTH, 0) + IFNULL(t.DATA_FREE, 0) DESC LIMIT ?`, myMaintSurveyMax+1)
	if err != nil {
		return s, errors.New(mysqlMessage(err))
	}
	for rows.Next() {
		t := tunnel.MyMaintTable{Modified: -1}
		var ft int
		if err := rows.Scan(&t.Name, &t.Engine, &t.Rows, &t.DataBytes, &t.IndexBytes, &t.FreeBytes, &ft); err != nil {
			rows.Close()
			return s, errors.New(mysqlMessage(err))
		}
		t.Fulltext = ft == 1
		s.Tables = append(s.Tables, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return s, errors.New(mysqlMessage(err))
	}
	if len(s.Tables) > myMaintSurveyMax {
		s.Tables, s.Truncated = s.Tables[:myMaintSurveyMax], true
	}
	at := make(map[string]int, len(s.Tables))
	for i, t := range s.Tables {
		at[t.Name] = i
	}

	// InnoDB's count of rows changed since the statistics were computed.
	// It needs PROCESS; without it, stale statistics are not judged.
	view := "information_schema.INNODB_TABLESTATS"
	if h.mariaDB {
		view = "information_schema.INNODB_SYS_TABLESTATS"
	}
	if rows, err := m.c.QueryContext(ctx, `SELECT NAME, MODIFIED_COUNTER FROM `+view+` WHERE NAME LIKE CONCAT(DATABASE(), '/%')`); err == nil {
		s.Modified = true
		for rows.Next() {
			var name string
			var n int64
			if rows.Scan(&name, &n) != nil {
				continue
			}
			_, tbl, _ := strings.Cut(name, "/")
			if i, ok := at[tbl]; ok {
				s.Tables[i].Modified = n
			}
		}
		rows.Close()
	}

	// When InnoDB's persistent statistics were last computed.
	if rows, err := m.c.QueryContext(ctx, `SELECT table_name, UNIX_TIMESTAMP(last_update) FROM mysql.innodb_table_stats
		WHERE database_name = DATABASE()`); err == nil {
		for rows.Next() {
			var name string
			var at2 sql.NullInt64
			if rows.Scan(&name, &at2) != nil || !at2.Valid {
				continue
			}
			if i, ok := at[name]; ok {
				u := time.Unix(at2.Int64, 0).UTC()
				s.Tables[i].StatsUpdated = &u
			}
		}
		rows.Close()
	}
	return s, nil
}
