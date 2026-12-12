package tunnel

import (
	"strings"
	"testing"
)

func TestMSMaintText(t *testing.T) {
	tbl := MaintTarget{Schema: "dbo", Table: "orders"}
	ix := MaintTarget{Schema: "dbo", Table: "orders", Index: "ix_orders_customer"}
	low := "ONLINE = ON (WAIT_AT_LOW_PRIORITY (MAX_DURATION = 1 MINUTES, ABORT_AFTER_WAIT = SELF))"
	cases := []struct {
		kind string
		t    MaintTarget
		opts map[string]string
		want string
		err  string
	}{
		{MaintMSStats, tbl, nil, "UPDATE STATISTICS [dbo].[orders]", ""},
		{MaintMSStats, ix, map[string]string{"sample": "fullscan"}, "UPDATE STATISTICS [dbo].[orders] [ix_orders_customer] WITH FULLSCAN", ""},
		{MaintMSStats, tbl, map[string]string{"sample": "25"}, "UPDATE STATISTICS [dbo].[orders] WITH SAMPLE 25 PERCENT", ""},
		{MaintMSStats, tbl, map[string]string{"sample": "0"}, "", "1 to 100"},
		{MaintMSStats, MaintTarget{}, nil, "", "name the table"},
		{MaintMSReorganize, tbl, nil, "ALTER INDEX ALL ON [dbo].[orders] REORGANIZE", ""},
		{MaintMSReorganize, ix, nil, "ALTER INDEX [ix_orders_customer] ON [dbo].[orders] REORGANIZE", ""},
		// An online rebuild never queues the table's queries behind its lock.
		{MaintMSRebuild, tbl, nil, "ALTER INDEX ALL ON [dbo].[orders] REBUILD WITH (" + low + ")", ""},
		{MaintMSRebuild, ix, map[string]string{"resumable": "on", "maxMinutes": "170"},
			"ALTER INDEX [ix_orders_customer] ON [dbo].[orders] REBUILD WITH (" + low + ", RESUMABLE = ON, MAX_DURATION = 170 MINUTES)", ""},
		// SQL Server refuses ALL with RESUMABLE (error 11433).
		{MaintMSRebuild, tbl, map[string]string{"resumable": "on"}, "", "one index"},
		{MaintMSRebuild, ix, map[string]string{"maxMinutes": "60"}, "", "only a resumable rebuild"},
		{MaintMSRebuild, ix, map[string]string{"resumable": "on", "maxMinutes": "0"}, "", "1 to 10080"},
		{MaintMSRebuildOffline, ix, nil, "ALTER INDEX [ix_orders_customer] ON [dbo].[orders] REBUILD", ""},
		{MaintMSResume, ix, map[string]string{"maxMinutes": "30"}, "ALTER INDEX [ix_orders_customer] ON [dbo].[orders] RESUME WITH (MAX_DURATION = 30 MINUTES)", ""},
		{MaintMSResume, tbl, nil, "", "name the index"},
		{MaintMSAbort, ix, nil, "ALTER INDEX [ix_orders_customer] ON [dbo].[orders] ABORT", ""},
		{MaintMSCheckDB, MaintTarget{}, nil, "DBCC CHECKDB WITH NO_INFOMSGS, ALL_ERRORMSGS", ""},
		{MaintMSCheckDB, MaintTarget{}, map[string]string{"physicalOnly": "on"}, "DBCC CHECKDB WITH NO_INFOMSGS, ALL_ERRORMSGS, PHYSICAL_ONLY", ""},
		{MaintMSCheckDB, tbl, nil, "", "not on a table"},
		{MaintMSHistory, MaintTarget{}, map[string]string{"days": "30"}, "DECLARE @before datetime = DATEADD(day, -30, GETDATE());\n" +
			"EXEC msdb.dbo.sp_delete_backuphistory @oldest_date = @before;\nEXEC msdb.dbo.sp_purge_jobhistory @oldest_date = @before;", ""},
		{MaintMSHistory, MaintTarget{}, map[string]string{"days": "1; DROP DATABASE x"}, "", "7 to 3650"},
		{MaintMSErrorLog, MaintTarget{}, nil, "EXEC sys.sp_cycle_errorlog", ""},
		// A name that would end the statement is quoted, never run.
		{MaintMSReorganize, MaintTarget{Schema: "dbo", Table: "x]; DROP TABLE y; --"}, nil, "ALTER INDEX ALL ON [dbo].[x]]; DROP TABLE y; --] REORGANIZE", ""},
		{MaintMSReorganize, tbl, map[string]string{"sample": "10"}, "", "takes no sample option"},
		{MaintMSReorganize, MaintTarget{Schema: "dbo", Table: "t\x00"}, nil, "", "control characters"},
	}
	for _, c := range cases {
		got, err := MaintText(c.kind, c.t, c.opts)
		switch {
		case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
			t.Errorf("%s %v %v: error %v, want one saying %q", c.kind, c.t, c.opts, err, c.err)
		case c.err == "" && err != nil:
			t.Errorf("%s %v %v: %v", c.kind, c.t, c.opts, err)
		case got != c.want:
			t.Errorf("%s %v %v:\n got %q\nwant %q", c.kind, c.t, c.opts, got, c.want)
		}
	}
}

func TestMSMaintWeightAndGrant(t *testing.T) {
	for kind, w := range map[string]string{MaintMSStats: MaintLight, MaintMSReorganize: MaintHeavy, MaintMSRebuild: MaintHeavy,
		MaintMSRebuildOffline: MaintLocks, MaintMSCheckDB: MaintHeavy, MaintMSHistory: MaintLight, MaintMSErrorLog: MaintLight} {
		if got := MaintWeight(kind); got != w {
			t.Errorf("%s weighs %q, want %q", kind, got, w)
		}
		if MaintEngine(kind) != EngineMSSQL {
			t.Errorf("%s is not SQL Server's", kind)
		}
	}
	if !MaintResumable(MaintMSRebuild, map[string]string{"resumable": "on"}) || MaintResumable(MaintMSRebuild, nil) {
		t.Error("only a rebuild with resumable on pauses")
	}
	g := &GrantMaint{RunID: testRunID, Kind: MaintMSCheckDB}
	if err := g.Validate(EngineMSSQL); err != nil {
		t.Errorf("a CHECKDB grant for SQL Server: %v", err)
	}
	if err := g.Validate(EnginePostgres); err == nil {
		t.Error("a SQL Server kind was accepted for Postgres")
	}
}
