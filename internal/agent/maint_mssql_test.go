//go:build !windows

package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
SQL Server maintenance against a real server (see mssql_test.go for the
container). Developer edition, as the container runs, rebuilds online and
can pause a rebuild.
*/

func msMaintGrant(m msService, name, kind string, target tunnel.MaintTarget, opts map[string]string) tunnel.Grant {
	g := msBackupGrant(tunnel.BackupJobMaint, m, name)
	g.Backup.Maint = &tunnel.GrantMaint{RunID: maintTestRun, Kind: kind, Target: target, Options: opts, MinFreeBytes: 1}
	return g
}

func TestMSSQLMaintenance(t *testing.T) {
	m := newMSService(t)
	pw, port := msTest(t)
	root := msRoot(t, pw, port)
	const name = "argus_t_maint"
	drop := func() {
		_, _ = root.Exec("IF DB_ID(N'" + name + "') IS NOT NULL BEGIN ALTER DATABASE [" + name + "] SET SINGLE_USER WITH ROLLBACK IMMEDIATE; DROP DATABASE [" + name + "] END")
	}
	drop()
	t.Cleanup(drop)
	// A table big enough that a rebuild of its wide index takes a few
	// seconds, with every other row deleted so the index is fragmented.
	msExec(t, root, "CREATE DATABASE ["+name+"]",
		"ALTER DATABASE ["+name+"] SET RECOVERY SIMPLE",
		"CREATE TABLE ["+name+"].dbo.orders (id int IDENTITY PRIMARY KEY, customer nvarchar(400) NOT NULL)",
		"INSERT INTO ["+name+"].dbo.orders (customer) SELECT TOP 600000 CONVERT(nvarchar(36), NEWID()) + REPLICATE(N'c', 300) "+
			"FROM sys.all_objects a CROSS JOIN sys.all_objects b",
		"CREATE INDEX ix_customer ON ["+name+"].dbo.orders (customer)",
		"DELETE FROM ["+name+"].dbo.orders WHERE id % 3 = 0",
		"INSERT INTO ["+name+"].dbo.orders (customer) SELECT TOP 100000 CONVERT(nvarchar(36), NEWID()) + REPLICATE(N'c', 300) "+
			"FROM sys.all_objects a CROSS JOIN sys.all_objects b")

	dir := t.TempDir()
	svc, pub, key := newBackupService(t, "postgres://x@/x", dir)
	ix := tunnel.MaintTarget{Schema: "dbo", Table: "orders", Index: "ix_customer"}
	tbl := tunnel.MaintTarget{Schema: "dbo", Table: "orders"}
	run := func(kind string, target tunnel.MaintTarget, opts map[string]string, during func(*backupHarness)) *backupHarness {
		t.Helper()
		h := runJob(t, svc, pub, key, msMaintGrant(m, name, kind, target, opts), during)
		if !h.answer.OK {
			t.Fatalf("%s refused: %s", kind, h.answer.Error)
		}
		if h.result.Maint == nil {
			t.Fatalf("%s: no maintenance result: %+v", kind, h.result)
		}
		return h
	}
	ok := func(h *backupHarness, kind string) {
		t.Helper()
		if !h.result.OK {
			t.Fatalf("%s failed at %s: %s", kind, h.result.Stage, h.result.Error)
		}
	}

	// The survey sees the fragmented index, the changed statistics, and no
	// clean CHECKDB yet.
	survey := func() *backupHarness {
		return runJob(t, svc, pub, key, msBackupGrant(tunnel.BackupJobMaintSurvey, m, name), nil)
	}
	h := survey()
	if !h.result.OK || h.result.MSMaintSurvey == nil {
		t.Fatalf("survey: %s %s", h.answer.Error, h.result.Error)
	}
	s := h.result.MSMaintSurvey
	if !s.Online || !s.Resumable || s.Secondary || s.DatabaseBytes <= 0 {
		t.Fatalf("survey head: %+v", s)
	}
	var found *tunnel.MSMaintIndex
	for i := range s.Indexes {
		if s.Indexes[i].Name == "ix_customer" {
			found = &s.Indexes[i]
		}
	}
	if found == nil || found.Pages < 1000 || found.Frag <= 5 || found.Clustered {
		t.Fatalf("survey indexes: %+v", s.Indexes)
	}
	if s.LastGoodCheckDB != nil {
		t.Fatalf("a new database has a clean CHECKDB at %v", s.LastGoodCheckDB)
	}
	if s.ErrorLogBytes <= 0 {
		t.Fatalf("no error log size: %+v", s)
	}

	// Reorganize and statistics: done, measured.
	h = run(tunnel.MaintMSReorganize, ix, nil, nil)
	ok(h, "reorganize")
	if h.result.Maint.BytesBefore <= 0 || !strings.HasSuffix(h.result.Maint.Statement, "REORGANIZE") {
		t.Fatalf("reorganize: %+v", h.result.Maint)
	}
	ok(run(tunnel.MaintMSStats, tbl, map[string]string{"sample": "fullscan"}, nil), "stats")

	// A resumable rebuild that is cancelled pauses: what it built is kept,
	// and resume finishes it. Pausing used to be the trap: KILL would have
	// rolled the whole rebuild back.
	h = run(tunnel.MaintMSRebuild, ix, map[string]string{"resumable": "on"}, func(h *backupHarness) {
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			var n int
			if root.QueryRow("SELECT COUNT(*) FROM ["+name+"].sys.index_resumable_operations WHERE state = 0").Scan(&n) == nil && n > 0 {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		_ = tunnel.WriteFrame(h.stream, tunnel.FrameBackupRequest, tunnel.EncodeBackupMessage(tunnel.BackupRequest{Op: "cancel"}))
	})
	if !h.result.Maint.Cancelled || !h.result.Maint.Paused {
		t.Fatalf("the rebuild was not paused: %+v %+v", h.result, h.result.Maint)
	}
	h = survey()
	if p := h.result.MSMaintSurvey.Paused; len(p) != 1 || p[0].Index != "ix_customer" {
		t.Fatalf("the survey does not show the paused rebuild: %+v", p)
	}
	ok(run(tunnel.MaintMSResume, ix, nil, nil), "resume")
	var left int
	_ = root.QueryRow("SELECT COUNT(*) FROM [" + name + "].sys.index_resumable_operations").Scan(&left)
	if left != 0 {
		t.Fatalf("%d resumable operations left after resume", left)
	}

	// A plain online rebuild that is cancelled is stopped, and nothing is
	// left running.
	h = run(tunnel.MaintMSRebuild, tbl, nil, func(h *backupHarness) {
		time.Sleep(300 * time.Millisecond)
		_ = tunnel.WriteFrame(h.stream, tunnel.FrameBackupRequest, tunnel.EncodeBackupMessage(tunnel.BackupRequest{Op: "cancel"}))
	})
	if !h.result.Maint.Cancelled || h.result.Maint.Paused {
		t.Fatalf("cancel: %+v %+v", h.result, h.result.Maint)
	}
	var running int
	_ = root.QueryRow("SELECT COUNT(*) FROM sys.dm_exec_requests WHERE command LIKE 'ALTER INDEX%'").Scan(&running)
	if running != 0 {
		t.Fatalf("an ALTER INDEX is still running after the cancel")
	}

	// CHECKDB records a clean check; the server-wide chores run.
	ok(run(tunnel.MaintMSCheckDB, tunnel.MaintTarget{}, map[string]string{"physicalOnly": "on"}, nil), "checkdb")
	ok(run(tunnel.MaintMSHistory, tunnel.MaintTarget{}, map[string]string{"days": "30"}, nil), "history")
	ok(run(tunnel.MaintMSErrorLog, tunnel.MaintTarget{}, nil, nil), "errorlog")
	ok(run(tunnel.MaintMSRebuildOffline, ix, nil, nil), "offline rebuild")
	h = survey()
	if c := h.result.MSMaintSurvey.LastGoodCheckDB; c == nil || time.Since(*c) > 10*time.Minute || time.Since(*c) < -time.Minute {
		t.Fatalf("the clean CHECKDB was not read back, or is in another time zone: %v", c)
	}
	if h.result.MSMaintSurvey.ErrorLogSince == nil {
		t.Fatal("the cycled error log has no start")
	}

	// A target that has gone is refused before anything runs.
	h = run(tunnel.MaintMSReorganize, tunnel.MaintTarget{Schema: "dbo", Table: "gone"}, nil, nil)
	if h.result.OK || !strings.Contains(h.result.Error, "not in this database") {
		t.Fatalf("a missing table: %+v", h.result)
	}
}

func TestMSMaintRefusal(t *testing.T) {
	std := msHead{Version: "16.0.4135.4", Edition: "Standard Edition (64-bit)", engineEdition: 2}
	g := tunnel.GrantMaint{Kind: tunnel.MaintMSRebuild}
	if why := msMaintRefusal(g, std); !strings.Contains(why, "Enterprise or Developer") {
		t.Fatalf("an online rebuild on Standard: %q", why)
	}
	if why := msMaintRefusal(tunnel.GrantMaint{Kind: tunnel.MaintMSRebuildOffline}, std); why != "" {
		t.Fatalf("an offline rebuild on Standard: %q", why)
	}
	old := msHead{Version: "13.0.6300.2", Edition: "Enterprise Edition", engineEdition: 3, online: true}
	if why := msMaintRefusal(tunnel.GrantMaint{Kind: tunnel.MaintMSRebuild, Options: map[string]string{"resumable": "on"}}, old); !strings.Contains(why, "2017") {
		t.Fatalf("a resumable rebuild on 2016: %q", why)
	}
	if why := msMaintRefusal(g, msHead{secondary: true, online: true}); !strings.Contains(why, "secondary") {
		t.Fatalf("on a secondary: %q", why)
	}
	room := msMaintRoom(msMaintTarget{bytes: 50 << 30, free: 40 << 30, disk: 100 << 30}, 0)
	if !strings.Contains(room, "needs") {
		t.Fatalf("a rebuild bigger than the free space: %q", room)
	}
}
