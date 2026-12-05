//go:build !windows

package agent

import (
	"bufio"
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// MySQL backups against a real server: ARGUS_TEST_MYSQL_SOCKET as for the
// mysql service's tests, with mysqldump and mysql on PATH.
func TestMySQLBackupAndRestore(t *testing.T) {
	sock, port := myTest(t)
	root := myRoot(t, sock)
	const name, copyName = "argus_t_bak", "argus_t_bak_copy"
	drop := func() {
		for _, n := range []string{name, copyName, "argus_t_bak_x"} {
			_, _ = root.Exec("DROP DATABASE IF EXISTS `" + n + "`")
		}
	}
	drop()
	t.Cleanup(drop)
	myExec(t, root, "CREATE DATABASE `"+name+"`",
		"CREATE TABLE `"+name+"`.probe (id int PRIMARY KEY, note varchar(50), blob_col varbinary(8))",
		"INSERT INTO `"+name+"`.probe VALUES (1, 'kept ✓', 0x00ff10), (2, 'two', NULL)",
		"CREATE VIEW `"+name+"`.probe_view AS SELECT id FROM `"+name+"`.probe",
		"CREATE TRIGGER `"+name+"`.probe_upper BEFORE INSERT ON `"+name+"`.probe FOR EACH ROW SET NEW.note = UPPER(NEW.note)")
	rows := func(db string) string {
		var s sql.NullString
		if err := root.QueryRow("SELECT GROUP_CONCAT(CONCAT(id, ':', note, ':', IFNULL(HEX(blob_col), '-')) ORDER BY id) FROM `" + db + "`.probe").Scan(&s); err != nil {
			t.Fatalf("%s: %v", db, err)
		}
		return s.String
	}

	dir := t.TempDir()
	svc, pub, key := newBackupService(t, "postgres://x@/x", dir)
	priv, _ := tunnel.DeriveBackupKey(testSecret, "default")
	grant := func(job string) tunnel.Grant {
		g := backupGrant(job, sock, port, name)
		g.Backup.Engine, g.Backup.AdminUser = tunnel.EngineMySQL, ""
		return g
	}

	h := runJob(t, svc, pub, key, grant(tunnel.BackupJobCatalog), nil)
	if !h.answer.OK || !h.result.OK || h.result.Catalog == nil || !strings.Contains(h.result.Catalog.DumpVersion, "mysqldump") {
		t.Fatalf("catalog: %s %+v", h.answer.Error, h.result)
	}

	g := grant(tunnel.BackupJobDump)
	g.Backup.Destination = tunnel.BackupDestBoth
	g.Backup.PublicKey = tunnel.EncodeBackupPublicKey(priv.PublicKey())
	h = runJob(t, svc, pub, key, g, nil)
	if !h.answer.OK || !h.result.OK {
		t.Fatalf("dump: %s; %s: %s", h.answer.Error, h.result.Stage, h.result.Error)
	}
	if !h.result.Verified || h.result.Compression != tunnel.CompressionZstd || int64(h.data.Len()) != h.result.Bytes ||
		tunnel.SHA256Hex(h.data.Bytes()) != h.result.SHA256 {
		t.Fatalf("dump result: %+v (streamed %d)", h.result, h.data.Len())
	}
	if strings.Contains(h.data.String(), "probe") {
		t.Fatal("the table name is visible in the encrypted file")
	}
	if left, _ := filepath.Glob(filepath.Join(os.TempDir(), "argus-mysql-*")); len(left) != 0 {
		t.Fatalf("an option file was left behind: %v", left)
	}
	file := h.data.Bytes()
	hdr, _, err := tunnel.ReadDumpHeader(bufio.NewReader(bytes.NewReader(file)))
	if err != nil || hdr.Format != myDumpFormat {
		t.Fatalf("header: %+v %v", hdr, err)
	}
	dk, err := tunnel.UnwrapBackupKey(priv, hdr)
	if err != nil {
		t.Fatal(err)
	}
	restore := func(r tunnel.GrantRestore, sha string) *backupHarness {
		rg := grant(tunnel.BackupJobRestore)
		from := restoreGrant(g, file, dk, r)
		rg.Backup.DataKey, rg.Backup.SHA256, rg.Backup.Restore = from.Backup.DataKey, from.Backup.SHA256, from.Backup.Restore
		if sha != "" {
			rg.Backup.SHA256 = sha
		}
		return runJob(t, svc, pub, key, rg, nil)
	}

	// Into a new database, with its view and trigger, the bytes as they were.
	h = restore(tunnel.GrantRestore{Mode: tunnel.RestoreNew, NewName: copyName, Source: "local"}, "")
	if !h.answer.OK || !h.result.OK {
		t.Fatalf("restore new: %s; %s: %s", h.answer.Error, h.result.Stage, h.result.Error)
	}
	if got, want := rows(copyName), rows(name); got != want || !strings.Contains(got, "1:kept ✓:00FF10") {
		t.Fatalf("restored rows %q, want %q", got, want)
	}
	var views, triggers int
	_ = root.QueryRow("SELECT COUNT(*) FROM information_schema.VIEWS WHERE TABLE_SCHEMA = ?", copyName).Scan(&views)
	_ = root.QueryRow("SELECT COUNT(*) FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA = ?", copyName).Scan(&triggers)
	if views != 1 || triggers != 1 {
		t.Fatalf("restored %d views and %d triggers", views, triggers)
	}
	// Not over a name that is there, nor from an archive with the wrong hash.
	if h = restore(tunnel.GrantRestore{Mode: tunnel.RestoreNew, NewName: copyName, Source: "local"}, ""); h.result.OK {
		t.Fatal("restored over an existing database")
	}
	if h = restore(tunnel.GrantRestore{Mode: tunnel.RestoreNew, NewName: "argus_t_bak_x", Source: "local"}, strings.Repeat("0", 64)); h.result.OK ||
		!strings.Contains(h.result.Error, "hash") {
		t.Fatalf("a wrong hash: %+v", h.result)
	}
	var n int
	_ = root.QueryRow("SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = 'argus_t_bak_x'").Scan(&n)
	if n != 0 {
		t.Fatal("a refused restore left a database behind")
	}
	// Over the live database, keeping what was there. MySQL cannot rename a
	// database, so a replace used to be refused; it copies it now.
	kept := name + tunnel.KeptMarker + "x"
	t.Cleanup(func() { _, _ = root.Exec("DROP DATABASE IF EXISTS `" + kept + "`") })
	before := rows(name)
	myExec(t, root, "INSERT INTO `"+name+"`.probe VALUES (3, 'after the backup', NULL)",
		"CREATE TABLE `"+name+"`.later (id int)")
	h = restore(tunnel.GrantRestore{Mode: tunnel.RestoreReplace, ApprovalID: "req-1", RenameTo: kept, Source: "local"}, "")
	if !h.answer.OK || !h.result.OK || h.result.RenamedTo != kept {
		t.Fatalf("replace: %s; %s: %s", h.answer.Error, h.result.Stage, h.result.Error)
	}
	if got := rows(name); got != before {
		t.Fatalf("replaced rows %q, want the backup's %q", got, before)
	}
	if got := rows(kept); !strings.Contains(got, "3:AFTER THE BACKUP") {
		t.Fatalf("the kept copy has %q", got)
	}
	shape := func(db string) myShape {
		s, err := myShapeOf(t.Context(), &mysqlAdmin{db: root}, db)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := shape(name); s != (myShape{Tables: 1, Views: 1, Triggers: 1}) {
		t.Fatalf("the replaced database holds %s", s)
	}
	if s := shape(kept); s != (myShape{Tables: 2, Views: 1, Triggers: 1}) {
		t.Fatalf("the kept copy holds %s", s)
	}
	// Not over a kept name that is there.
	if h = restore(tunnel.GrantRestore{Mode: tunnel.RestoreReplace, ApprovalID: "req-1", RenameTo: kept, Source: "local"}, ""); h.result.OK {
		t.Fatal("replaced over a kept copy")
	}

	// Undo puts the kept copy back and lets it go.
	ug := grant(tunnel.BackupJobUndo)
	ug.Backup.Kept = kept
	if h = runJob(t, svc, pub, key, ug, nil); !h.answer.OK || !h.result.OK {
		t.Fatalf("undo: %s; %s: %s", h.answer.Error, h.result.Stage, h.result.Error)
	}
	if got := rows(name); !strings.Contains(got, "3:AFTER THE BACKUP") || shape(name).Tables != 2 {
		t.Fatalf("undo left %q", got)
	}
	if ok, _ := myDBThere(root, kept); ok {
		t.Fatal("undo left the kept copy behind")
	}

	// Drop lets a kept copy go once its day is up.
	h = restore(tunnel.GrantRestore{Mode: tunnel.RestoreReplace, ApprovalID: "req-1", RenameTo: kept, Source: "local"}, "")
	if !h.result.OK {
		t.Fatalf("replace again: %s", h.result.Error)
	}
	dg := grant(tunnel.BackupJobDrop)
	dg.Backup.Kept = kept
	if h = runJob(t, svc, pub, key, dg, nil); !h.result.OK {
		t.Fatalf("drop: %s", h.result.Error)
	}
	if ok, _ := myDBThere(root, kept); ok {
		t.Fatal("the kept copy was not dropped")
	}
	if got := rows(name); got != before {
		t.Fatalf("drop touched %s: %q", name, got)
	}
}

func myDBThere(root *sql.DB, name string) (bool, error) {
	var n int
	err := root.QueryRow("SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = ?", name).Scan(&n)
	return n > 0, err
}
