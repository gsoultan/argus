//go:build !windows

package agent

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

// The watch must see a capture job that stopped, start it again only while
// it is turned on, see a column added after the capture instance was made,
// and see a session polling change data as a reader.
func TestMSSQLCDCStatusAndStart(t *testing.T) {
	pw, port := msTest(t)
	root := msRoot(t, pw, port)
	ctx := context.Background()
	var agent string
	if err := root.QueryRow(`SELECT COUNT(*) FROM sys.dm_exec_sessions WHERE program_name LIKE 'SQLAgent%'`).Scan(&agent); err != nil || agent == "0" {
		t.Skip("SQL Server Agent is not running (MSSQL_AGENT_ENABLED=true)")
	}
	msExec(t, root, `IF DB_ID('argus_t_cdc') IS NOT NULL BEGIN ALTER DATABASE argus_t_cdc SET SINGLE_USER WITH ROLLBACK IMMEDIATE; DROP DATABASE argus_t_cdc END`,
		`CREATE DATABASE argus_t_cdc`)
	t.Cleanup(func() {
		_, _ = root.Exec(`ALTER DATABASE argus_t_cdc SET SINGLE_USER WITH ROLLBACK IMMEDIATE; DROP DATABASE argus_t_cdc`)
	})
	conn := func(t *testing.T) *sql.Conn {
		db, err := sql.Open("sqlserver", mssqlDSN("127.0.0.1", port, "sa", pw, "argus_t_cdc"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	c := conn(t)
	for _, q := range []string{
		`CREATE TABLE dbo.orders (id int PRIMARY KEY, note nvarchar(50))`,
		`EXEC sys.sp_cdc_enable_db`,
		`EXEC sys.sp_cdc_enable_table @source_schema = N'dbo', @source_name = N'orders', @role_name = NULL`,
		`ALTER TABLE dbo.orders ADD extra int`,
	} {
		if _, err := c.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	st, err := msCDCStatus(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Enabled || st.AgentState != "Running" || len(st.Jobs) != 2 {
		t.Fatalf("status: %+v", st)
	}
	if len(st.Instances) != 1 || st.Instances[0].Name != "dbo_orders" || st.Instances[0].Missing != 1 || st.Instances[0].MissingCol != "extra" {
		t.Errorf("instances: %+v", st.Instances)
	}
	var cleanup int
	for _, j := range st.Jobs {
		if j.Type == "cleanup" {
			cleanup = j.RetentionMin
		}
	}
	if cleanup != 4320 {
		t.Errorf("cleanup retention %d min, want the default 3 days", cleanup)
	}

	// A reader polling the change functions is seen.
	r := conn(t)
	if _, err := r.ExecContext(ctx, `SELECT sys.fn_cdc_get_max_lsn()`); err != nil {
		t.Fatal(err)
	}
	st, _ = msCDCStatus(ctx, c)
	if len(st.Readers) == 0 {
		t.Errorf("the polling session was not seen as a reader")
	}

	// Stopped, the capture job is started again; turned off, it is left off.
	waitJob(t, c, true)
	if _, err := c.ExecContext(ctx, `EXEC sys.sp_cdc_stop_job @job_type = N'capture'`); err != nil {
		t.Fatal(err)
	}
	waitJob(t, c, false)
	if name, err := msCDCStartJob(ctx, c, "capture"); err != nil || name != "cdc.argus_t_cdc_capture" {
		t.Fatalf("start: %q %v", name, err)
	}
	waitJob(t, c, true)
	if _, err := c.ExecContext(ctx, `EXEC sys.sp_cdc_stop_job @job_type = N'capture';
		EXEC msdb.dbo.sp_update_job @job_name = N'cdc.argus_t_cdc_capture', @enabled = 0`); err != nil {
		t.Fatal(err)
	}
	if _, err := msCDCStartJob(ctx, c, "capture"); err == nil {
		t.Error("a capture job someone turned off was started")
	}
	if _, err := msCDCStartAgent(ctx, c); err == nil {
		t.Error("Agent was started on Linux, where it cannot be started alone")
	}
}

func waitJob(t *testing.T, c *sql.Conn, running bool) {
	t.Helper()
	for range 40 {
		st, err := msCDCStatus(context.Background(), c)
		if err != nil {
			t.Fatal(err)
		}
		for _, j := range st.Jobs {
			if j.Type == "capture" && j.Running == running {
				return
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("the capture job never became running=%v", running)
}
