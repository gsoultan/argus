package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The change capture watch's half on a SQL Server (see tunnel/pgcdc.go).

status reads one database's change data capture: its two SQL Agent jobs,
whether each runs, each capture instance and the columns it misses, the
sessions reading change data now, the last log scan, and what the log waits
on. It changes nothing.

start-job starts the database's capture or cleanup job; start-agent starts
SQL Server Agent on Windows. Both start only what was already set up and is
turned on: a job someone disabled stays off. The control plane asks for them
when the server's "fix what loses nothing" setting is on, at most three
times an hour for one job.
*/

// msCDC runs a change capture step on the job's database.
func (j *backupJob) msCDC(ctx context.Context) tunnel.BackupResult {
	g := *j.b.CDC
	a, err := j.msConn(ctx)
	if err != nil {
		return j.fail(g.Op, err)
	}
	defer a.close()
	c, err := a.db.Conn(ctx)
	if err != nil {
		return j.fail(g.Op, errors.New(mssqlMessage(err)))
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, "USE "+tunnel.MSSQLIdent(j.b.Name)); err != nil {
		return j.fail(g.Op, errors.New(mssqlMessage(err)))
	}
	var st tunnel.MSCDCStatus
	switch g.Op {
	case tunnel.CDCStatus:
		st, err = msCDCStatus(ctx, c)
	case tunnel.CDCStartJob:
		st.Started, err = msCDCStartJob(ctx, c, g.Job)
	case tunnel.CDCStartAgent:
		st.Started, err = msCDCStartAgent(ctx, c)
	default:
		err = fmt.Errorf("SQL Server has no %s step", g.Op)
	}
	if err != nil {
		return j.fail(g.Op, err)
	}
	st.Version = a.version
	return tunnel.BackupResult{OK: true, ServerVersion: a.version, MSCDC: &st}
}

const msCDCJobsSQL = `SELECT j.job_type, s.name, s.enabled,
	CASE WHEN EXISTS (SELECT 1 FROM msdb.dbo.sysjobactivity a WHERE a.job_id = j.job_id
		AND a.session_id = (SELECT MAX(session_id) FROM msdb.dbo.syssessions)
		AND a.start_execution_date IS NOT NULL AND a.stop_execution_date IS NULL) THEN 1 ELSE 0 END,
	h.run_status, CONVERT(varchar(33), msdb.dbo.agent_datetime(h.run_date, h.run_time), 126), j.retention
FROM msdb.dbo.cdc_jobs j JOIN msdb.dbo.sysjobs s ON s.job_id = j.job_id
OUTER APPLY (SELECT TOP 1 run_status, run_date, run_time FROM msdb.dbo.sysjobhistory hh
	WHERE hh.job_id = j.job_id AND hh.step_id = 0 ORDER BY hh.instance_id DESC) h
WHERE j.database_id = DB_ID() ORDER BY j.job_type`

const msCDCInstancesSQL = `SELECT TOP 200 ct.capture_instance, QUOTENAME(SCHEMA_NAME(o.schema_id)) + '.' + QUOTENAME(o.name),
	(SELECT COUNT(*) FROM sys.columns c WHERE c.object_id = ct.source_object_id
		AND NOT EXISTS (SELECT 1 FROM cdc.captured_columns cc WHERE cc.object_id = ct.object_id AND cc.column_name = c.name)),
	(SELECT TOP 1 c.name FROM sys.columns c WHERE c.object_id = ct.source_object_id
		AND NOT EXISTS (SELECT 1 FROM cdc.captured_columns cc WHERE cc.object_id = ct.object_id AND cc.column_name = c.name)
		ORDER BY c.column_id),
	CONVERT(varchar(33), ct.create_date, 126)
FROM cdc.change_tables ct JOIN sys.objects o ON o.object_id = ct.source_object_id
ORDER BY ct.capture_instance`

// A reader is a session in this database whose last statement read change
// data: Debezium and its kind poll the cdc functions over a connection they
// keep open.
const msCDCReadersSQL = `SELECT TOP 50 s.program_name, s.host_name, s.login_name, CONVERT(varchar(33), s.last_request_end_time, 126)
FROM sys.dm_exec_sessions s JOIN sys.dm_exec_connections c ON c.session_id = s.session_id
CROSS APPLY sys.dm_exec_sql_text(c.most_recent_sql_handle) t
WHERE s.database_id = DB_ID() AND s.session_id <> @@SPID AND s.is_user_process = 1
	AND s.program_name NOT LIKE 'SQLAgent%'
	AND (t.text LIKE '%cdc.fn[_]cdc[_]get%' OR t.text LIKE '%sys.fn[_]cdc[_]%' OR t.text LIKE '%cdc.lsn[_]time[_]mapping%'
		OR t.text LIKE '%cdc.change[_]tables%')
ORDER BY s.last_request_end_time DESC`

var msJobOutcome = map[int64]string{0: "failed", 1: "succeeded", 2: "retrying", 3: "cancelled", 4: "running"}

func msCDCStatus(ctx context.Context, c *sql.Conn) (tunnel.MSCDCStatus, error) {
	st := tunnel.MSCDCStatus{LatencyS: -1, Jobs: []tunnel.MSCDCJob{}, Instances: []tunnel.MSCDCInstance{}, Readers: []tunnel.MSCDCReader{}}
	var platform sql.NullString
	if err := c.QueryRowContext(ctx, `SELECT d.is_cdc_enabled, d.log_reuse_wait_desc, d.recovery_model_desc,
		(SELECT TOP 1 host_platform FROM sys.dm_os_host_info),
		(SELECT CAST(used_log_space_in_percent AS float) FROM sys.dm_db_log_space_usage)
		FROM sys.databases d WHERE d.database_id = DB_ID()`).Scan(&st.Enabled, &st.LogReuseWait, &st.Recovery, &platform, &st.LogUsedPct); err != nil {
		return st, errors.New(mssqlMessage(err))
	}
	st.Platform = platform.String
	// Agent's state; the view needs VIEW SERVER STATE, which the admin
	// login has, and a session of Agent's own says the same where it is
	// not filled in.
	var agent sql.NullString
	_ = c.QueryRowContext(ctx, `SELECT TOP 1 status_desc FROM sys.dm_server_services WHERE servicename LIKE 'SQL Server Agent%'`).Scan(&agent)
	st.AgentState = agent.String
	if st.AgentState == "" {
		var n int
		if err := c.QueryRowContext(ctx, `SELECT COUNT(*) FROM sys.dm_exec_sessions WHERE program_name LIKE 'SQLAgent%'`).Scan(&n); err == nil {
			st.AgentState = map[bool]string{true: "Running", false: "Stopped"}[n > 0]
		}
	}
	if !st.Enabled {
		return st, nil
	}

	rows, err := c.QueryContext(ctx, msCDCJobsSQL)
	if err != nil {
		return st, fmt.Errorf("reading the capture jobs: %s", mssqlMessage(err))
	}
	for rows.Next() {
		var (
			jb      tunnel.MSCDCJob
			running int
			outcome sql.NullInt64
			at      sql.NullString
			ret     sql.NullInt64
		)
		if err := rows.Scan(&jb.Type, &jb.Name, &jb.Enabled, &running, &outcome, &at, &ret); err != nil {
			rows.Close()
			return st, errors.New(mssqlMessage(err))
		}
		jb.Running = running == 1
		if outcome.Valid {
			jb.LastOutcome = msJobOutcome[outcome.Int64]
		}
		jb.LastRunAt, jb.RetentionMin = at.String, int(ret.Int64)
		st.Jobs = append(st.Jobs, jb)
	}
	rows.Close()

	rows, err = c.QueryContext(ctx, msCDCInstancesSQL)
	if err != nil {
		return st, fmt.Errorf("reading the capture instances: %s", mssqlMessage(err))
	}
	for rows.Next() {
		var (
			in      tunnel.MSCDCInstance
			col, at sql.NullString
		)
		if err := rows.Scan(&in.Name, &in.Source, &in.Missing, &col, &at); err != nil {
			rows.Close()
			return st, errors.New(mssqlMessage(err))
		}
		in.MissingCol, in.CreatedAt = col.String, at.String
		st.Instances = append(st.Instances, in)
	}
	rows.Close()

	// Readers need VIEW SERVER STATE too; none read is said as none.
	if rows, err = c.QueryContext(ctx, msCDCReadersSQL); err == nil {
		for rows.Next() {
			var app, host, login, at sql.NullString
			if rows.Scan(&app, &host, &login, &at) == nil {
				st.Readers = append(st.Readers, tunnel.MSCDCReader{App: app.String, Host: host.String, Login: login.String, LastAt: at.String})
			}
		}
		rows.Close()
	}

	var (
		latency sql.NullInt64
		scanAt  sql.NullString
		errs    sql.NullInt64
	)
	if err := c.QueryRowContext(ctx, `SELECT TOP 1 latency, CONVERT(varchar(33), end_time, 126), error_count
		FROM sys.dm_cdc_log_scan_sessions WHERE session_id > 0 ORDER BY session_id DESC`).Scan(&latency, &scanAt, &errs); err == nil {
		if latency.Valid {
			st.LatencyS = int(latency.Int64)
		}
		st.LastScanAt, st.ScanErrors = scanAt.String, int(errs.Int64)
	}
	var last sql.NullString
	if err := c.QueryRowContext(ctx, `SELECT CONVERT(varchar(33), sys.fn_cdc_map_lsn_to_time(sys.fn_cdc_get_max_lsn()), 126)`).Scan(&last); err == nil {
		st.LastChangeAt = last.String
	}
	return st, nil
}

// msCDCStartJob starts the database's capture or cleanup job, when it is
// on and not running already.
func msCDCStartJob(ctx context.Context, c *sql.Conn, kind string) (string, error) {
	var (
		id      string
		name    string
		enabled bool
		running int
	)
	err := c.QueryRowContext(ctx, `SELECT CONVERT(varchar(36), j.job_id), s.name, s.enabled,
		CASE WHEN EXISTS (SELECT 1 FROM msdb.dbo.sysjobactivity a WHERE a.job_id = j.job_id
			AND a.session_id = (SELECT MAX(session_id) FROM msdb.dbo.syssessions)
			AND a.start_execution_date IS NOT NULL AND a.stop_execution_date IS NULL) THEN 1 ELSE 0 END
		FROM msdb.dbo.cdc_jobs j JOIN msdb.dbo.sysjobs s ON s.job_id = j.job_id
		WHERE j.database_id = DB_ID() AND j.job_type = @p1`, kind).Scan(&id, &name, &enabled, &running)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("this database has no %s job", kind)
	}
	if err != nil {
		return "", errors.New(mssqlMessage(err))
	}
	if !enabled {
		return "", fmt.Errorf("%s is turned off; Argus starts only a job that is on", name)
	}
	if running == 1 {
		return name, nil
	}
	if _, err := c.ExecContext(ctx, `EXEC msdb.dbo.sp_start_job @job_id = @p1`, id); err != nil {
		return "", fmt.Errorf("starting %s: %s", name, mssqlMessage(err))
	}
	return name, nil
}

// msCDCStartAgent starts SQL Server Agent where it is a service of its own.
func msCDCStartAgent(ctx context.Context, c *sql.Conn) (string, error) {
	var platform sql.NullString
	_ = c.QueryRowContext(ctx, `SELECT TOP 1 host_platform FROM sys.dm_os_host_info`).Scan(&platform)
	if !strings.EqualFold(platform.String, "Windows") {
		return "", errors.New("on Linux SQL Server Agent is part of the server: turn it on with mssql-conf set sqlagent.enabled true and restart SQL Server")
	}
	actx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if _, err := c.ExecContext(actx, `EXEC master.dbo.xp_servicecontrol N'START', N'SQLServerAGENT'`); err != nil {
		return "", fmt.Errorf("starting SQL Server Agent: %s", mssqlMessage(err))
	}
	return "SQL Server Agent", nil
}
