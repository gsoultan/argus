//go:build !windows

package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
MySQL and MariaDB maintenance against a real server: ARGUS_TEST_MYSQL_SOCKET
as for the mysql service's tests (mysql_test.go). It runs on either; what
only one of them has (histograms, PERSISTENT FOR ALL) is checked both ways.
*/

func TestMySQLMaintenance(t *testing.T) {
	sock, port := myTest(t)
	root := myRoot(t, sock)
	const name = "argus_t_maint"
	q := tunnel.MySQLIdent(name)
	drop := func() { _, _ = root.Exec("DROP DATABASE IF EXISTS " + q) }
	drop()
	t.Cleanup(drop)
	// A table big enough that a copy of it takes a few seconds, with most
	// rows deleted so it holds free space; and one with a FULLTEXT index.
	myExec(t, root, "CREATE DATABASE "+q,
		"CREATE TABLE "+q+".orders (id int AUTO_INCREMENT PRIMARY KEY, status varchar(20) NOT NULL, note varchar(600) NOT NULL) ENGINE=InnoDB",
		"INSERT INTO "+q+".orders (status, note) VALUES ('new', REPEAT('n', 600))")
	for range 17 {
		myExec(t, root, "INSERT INTO "+q+".orders (status, note) SELECT ELT(1 + id % 3, 'new', 'paid', 'sent'), note FROM "+q+".orders")
	}
	myExec(t, root, "DELETE FROM "+q+".orders WHERE id % 4 <> 0",
		"CREATE TABLE "+q+".docs (id int PRIMARY KEY, body text, FULLTEXT KEY ft_body (body)) ENGINE=InnoDB",
		"INSERT INTO "+q+".docs VALUES (1, 'one'), (2, 'two')")
	var version string
	_ = root.QueryRow("SELECT VERSION()").Scan(&version)
	maria := strings.Contains(strings.ToLower(version), "mariadb")

	dir := t.TempDir()
	svc, pub, key := newBackupService(t, "postgres://x@/x", dir)
	grant := func(job string) tunnel.Grant {
		g := backupGrant(job, sock, port, name)
		g.Backup.Engine, g.Backup.AdminUser = tunnel.EngineMySQL, ""
		return g
	}
	orders := tunnel.MaintTarget{Schema: name, Table: "orders"}
	run := func(kind string, target tunnel.MaintTarget, opts map[string]string, during func(*backupHarness)) *backupHarness {
		t.Helper()
		g := grant(tunnel.BackupJobMaint)
		g.Backup.Maint = &tunnel.GrantMaint{RunID: maintTestRun, Kind: kind, Target: target, Options: opts, MinFreeBytes: 1}
		h := runJob(t, svc, pub, key, g, during)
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
	refused := func(h *backupHarness, kind, says string) {
		t.Helper()
		if h.result.OK || !strings.Contains(h.result.Error, says) {
			t.Fatalf("%s: want a refusal saying %q, got %+v", kind, says, h.result)
		}
	}

	// The survey sees both tables, the free space the delete left, and the
	// rows changed since the statistics.
	survey := func() *tunnel.MyMaintSurvey {
		t.Helper()
		h := runJob(t, svc, pub, key, grant(tunnel.BackupJobMaintSurvey), nil)
		if !h.result.OK || h.result.MyMaintSurvey == nil {
			t.Fatalf("survey: %s %s", h.answer.Error, h.result.Error)
		}
		return h.result.MyMaintSurvey
	}
	s := survey()
	if s.MariaDB != maria || s.Histograms == maria || s.ReadOnly || s.DatabaseBytes <= 0 || !s.FilePerTable || !s.Modified {
		t.Fatalf("survey head: %+v", s)
	}
	var o, d *tunnel.MyMaintTable
	for i := range s.Tables {
		switch s.Tables[i].Name {
		case "orders":
			o = &s.Tables[i]
		case "docs":
			d = &s.Tables[i]
		}
	}
	if o == nil || d == nil || !o.OnlineOptimize() || d.OnlineOptimize() || !d.Fulltext || o.DataBytes <= 0 || o.Modified < 0 {
		t.Fatalf("survey tables: %+v", s.Tables)
	}

	// Statistics, and what only one of the two servers has.
	ok(run(tunnel.MaintMyAnalyze, orders, map[string]string{"local": "on"}, nil), "analyze")
	if maria {
		ok(run(tunnel.MaintMyAnalyze, orders, map[string]string{"persistent": "on"}, nil), "analyze persistent")
		refused(run(tunnel.MaintMyHistogram, orders, map[string]string{"columns": "status"}, nil), "histogram", "PERSISTENT FOR ALL")
	} else {
		ok(run(tunnel.MaintMyHistogram, orders, map[string]string{"columns": "status", "buckets": "8"}, nil), "histogram")
		var n int
		_ = root.QueryRow("SELECT COUNT(*) FROM information_schema.COLUMN_STATISTICS WHERE SCHEMA_NAME = ? AND COLUMN_NAME = 'status'", name).Scan(&n)
		if n != 1 {
			t.Fatal("the histogram was not built")
		}
		refused(run(tunnel.MaintMyAnalyze, orders, map[string]string{"persistent": "on"}, nil), "analyze persistent", "MariaDB")
		// A histogram on a column that is not there is a row in the
		// answer, not an error: it must still fail the run.
		refused(run(tunnel.MaintMyHistogram, orders, map[string]string{"columns": "nope"}, nil), "histogram", "nope")
	}

	// OPTIMIZE online gives the space back; a FULLTEXT table is refused
	// before anything runs, since OPTIMIZE would copy it with writes held.
	h := run(tunnel.MaintMyOptimize, orders, nil, nil)
	ok(h, "optimize")
	if h.result.Maint.BytesBefore <= 0 || h.result.Maint.BytesAfter <= 0 || h.result.Maint.BytesAfter >= h.result.Maint.BytesBefore {
		t.Fatalf("optimize measured %d → %d", h.result.Maint.BytesBefore, h.result.Maint.BytesAfter)
	}
	refused(run(tunnel.MaintMyOptimize, tunnel.MaintTarget{Schema: name, Table: "docs"}, nil, nil), "optimize fulltext", "FULLTEXT")
	ok(run(tunnel.MaintMyRebuildOffline, tunnel.MaintTarget{Schema: name, Table: "docs"}, nil, nil), "rebuild docs")
	ok(run(tunnel.MaintMyCheck, orders, map[string]string{"mode": "quick"}, nil), "check")

	// A cancelled rebuild is stopped by KILL QUERY, and nothing is left
	// running.
	h = run(tunnel.MaintMyRebuildOffline, orders, nil, func(h *backupHarness) {
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			var n int
			if root.QueryRow("SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE INFO LIKE 'ALTER TABLE `argus_t_maint`%'").Scan(&n) == nil && n > 0 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		_ = tunnel.WriteFrame(h.stream, tunnel.FrameBackupRequest, tunnel.EncodeBackupMessage(tunnel.BackupRequest{Op: "cancel"}))
	})
	if !h.result.Maint.Cancelled {
		t.Fatalf("cancel: %+v %+v", h.result, h.result.Maint)
	}
	var running int
	_ = root.QueryRow("SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE INFO LIKE 'ALTER TABLE `argus_t_maint`%'").Scan(&running)
	if running != 0 {
		t.Fatal("the ALTER TABLE is still running after the cancel")
	}

	// A run held up by another session's lock gives up after its limit
	// instead of queueing every query behind it.
	hold, err := root.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hold.Exec("SELECT id FROM " + q + ".orders LIMIT 1 FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	g := grant(tunnel.BackupJobMaint)
	g.Backup.Maint = &tunnel.GrantMaint{RunID: maintTestRun, Kind: tunnel.MaintMyRebuildOffline, Target: orders, LockTimeoutMS: 1000}
	h = runJob(t, svc, pub, key, g, nil)
	_ = hold.Rollback()
	if h.result.OK || !strings.Contains(h.result.Error, "lock limit") {
		t.Fatalf("a rebuild behind a lock: %+v", h.result)
	}

	// Another database's table, and a table that has gone, are refused.
	refused(run(tunnel.MaintMyAnalyze, tunnel.MaintTarget{Schema: "mysql", Table: "user"}, nil, nil), "other database", "this grant is for")
	refused(run(tunnel.MaintMyAnalyze, tunnel.MaintTarget{Schema: name, Table: "gone"}, nil, nil), "missing", "not a table")
}

func TestMyMaintAnswer(t *testing.T) {
	if err := myMaintAnswer(true, "OK", nil); err != nil {
		t.Fatal(err)
	}
	// CHECK TABLE says damage with its status, sometimes with no error row.
	if err := myMaintAnswer(true, "Corrupt", nil); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Fatalf("a corrupt table: %v", err)
	}
	if err := myMaintAnswer(false, "OK", []string{"Table 'x' doesn't exist"}); err == nil {
		t.Fatal("an error row passed")
	}
	h := myMaintHead{version: "8.0.36", histograms: true}
	g := tunnel.GrantMaint{Kind: tunnel.MaintMyOptimize, Target: tunnel.MaintTarget{Schema: "shop", Table: "t"}}
	if why := myMaintRefusal(g, "shop", h, myMaintTarget{engine: "MyISAM"}); !strings.Contains(why, "not InnoDB") {
		t.Fatalf("OPTIMIZE on MyISAM: %q", why)
	}
	if why := myMaintRefusal(g, "shop", myMaintHead{readOnly: true}, myMaintTarget{engine: "InnoDB"}); !strings.Contains(why, "read_only") {
		t.Fatalf("on a replica: %q", why)
	}
	if why := myMaintRefusal(g, "shop", h, myMaintTarget{engine: "InnoDB", bytes: 50 << 30, free: 40 << 30, disk: 100 << 30}); !strings.Contains(why, "needs") {
		t.Fatalf("a rebuild bigger than the free space: %q", why)
	}
}
