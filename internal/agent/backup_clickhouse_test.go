//go:build !windows

package agent

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gsoultan/caduceus/clickhouse"

	"github.com/gsoultan/argus/internal/tunnel"
)

// ClickHouse backups against a real server: ARGUS_TEST_CLICKHOUSE_PORT as for
// the clickhouse service's tests, and ARGUS_TEST_CLICKHOUSE_BACKUP_DIR, a
// folder the server's backups.allowed_path lists and that is the same path
// on this machine (a bind mount when ClickHouse runs in a container).
func TestClickHouseBackupAndRestore(t *testing.T) {
	port := chTest(t)
	bdir := os.Getenv("ARGUS_TEST_CLICKHOUSE_BACKUP_DIR")
	if bdir == "" {
		t.Skip("ARGUS_TEST_CLICKHOUSE_BACKUP_DIR is not set")
	}
	root := chRoot(t, port)
	const name, copyName = "argus_t_bak", "argus_t_bak copy"
	chDB(t, root, name)
	t.Cleanup(func() { _, _ = root.Exec(context.Background(), "DROP DATABASE IF EXISTS `"+copyName+"`") })
	chExec(t, root, "DROP DATABASE IF EXISTS `"+copyName+"`",
		"CREATE VIEW "+name+".named AS SELECT id, name FROM "+name+".items WHERE note IS NOT NULL")
	rows := func(db string) string {
		var s string
		if err := root.QueryRow(context.Background(), "SELECT arrayStringConcat(groupArray(concat(toString(id), ':', name, ':', ifNull(note, '-'))), ',') FROM (SELECT * FROM "+
			tunnel.ClickHouseIdent(db)+".items ORDER BY id)").Scan(&s); err != nil {
			t.Fatalf("%s: %v", db, err)
		}
		return s
	}

	conf := filepath.Join(t.TempDir(), "clickhouse.conf")
	if err := os.WriteFile(conf, []byte("user = default\npassword =\nbackup_dir = "+bdir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	none := filepath.Join(t.TempDir(), "none.conf")
	key, _ := tunnel.GrantKeyFromSecret(testSecret)
	pub := key.Public().(ed25519.PublicKey)
	svc := Backup(BackupConfig{Verifier: &tunnel.GrantVerifier{Host: "db-01"}, Dir: t.TempDir(), ClickHouseAdminFile: none})
	priv, _ := tunnel.DeriveBackupKey(testSecret, "default")
	grant := func(job, file string) tunnel.Grant {
		g := backupGrant(job, "127.0.0.1", port, name)
		g.Backup.Engine, g.Backup.AdminUser, g.Backup.ConfigPath = tunnel.EngineClickHouse, "", file
		return g
	}

	h := runJob(t, svc, pub, key, grant(tunnel.BackupJobCatalog, conf), nil)
	if !h.answer.OK || !h.result.OK || h.result.Catalog == nil || !strings.Contains(h.result.Catalog.DumpVersion, "BACKUP DATABASE") {
		t.Fatalf("catalog: %s %+v", h.answer.Error, h.result)
	}

	// Without the admin file the backup goes to the server's own backups
	// folder, which is inside the container here: the agent says so.
	dump := func(file string) tunnel.Grant {
		g := grant(tunnel.BackupJobDump, file)
		g.Backup.Destination = tunnel.BackupDestBoth
		g.Backup.PublicKey = tunnel.EncodeBackupPublicKey(priv.PublicKey())
		return g
	}
	if h = runJob(t, svc, pub, key, dump(""), nil); h.result.OK || !strings.Contains(h.result.Error, "not a folder the agent can read") {
		if _, err := os.Stat("/var/lib/clickhouse/backups"); err != nil {
			t.Fatalf("a backup the agent cannot read: %+v", h.result)
		}
	}

	g := dump(conf)
	h = runJob(t, svc, pub, key, g, nil)
	if !h.answer.OK || !h.result.OK {
		t.Fatalf("dump: %s; %s: %s", h.answer.Error, h.result.Stage, h.result.Error)
	}
	if !h.result.Verified || h.result.Compression != tunnel.CompressionZstd || int64(h.data.Len()) != h.result.Bytes ||
		tunnel.SHA256Hex(h.data.Bytes()) != h.result.SHA256 {
		t.Fatalf("dump result: %+v (streamed %d)", h.result, h.data.Len())
	}
	if strings.Contains(h.data.String(), "items") {
		t.Fatal("the table name is visible in the encrypted file")
	}
	if left, _ := filepath.Glob(filepath.Join(bdir, "argus-*")); len(left) != 0 {
		t.Fatalf("the server's zip was left behind: %v", left)
	}
	file := h.data.Bytes()
	hdr, _, err := tunnel.ReadDumpHeader(bufio.NewReader(bytes.NewReader(file)))
	if err != nil || hdr.Format != chDumpFormat {
		t.Fatalf("header: %+v %v", hdr, err)
	}
	dk, err := tunnel.UnwrapBackupKey(priv, hdr)
	if err != nil {
		t.Fatal(err)
	}
	restore := func(r tunnel.GrantRestore, sha string) *backupHarness {
		rg := grant(tunnel.BackupJobRestore, conf)
		from := restoreGrant(g, file, dk, r)
		rg.Backup.DataKey, rg.Backup.SHA256, rg.Backup.Restore = from.Backup.DataKey, from.Backup.SHA256, from.Backup.Restore
		if sha != "" {
			rg.Backup.SHA256 = sha
		}
		return runJob(t, svc, pub, key, rg, nil)
	}

	// Into a new database, under a name that needs quoting, with its view.
	h = restore(tunnel.GrantRestore{Mode: tunnel.RestoreNew, NewName: copyName, Source: "local"}, "")
	if !h.answer.OK || !h.result.OK {
		t.Fatalf("restore new: %s; %s: %s", h.answer.Error, h.result.Stage, h.result.Error)
	}
	if got, want := rows(copyName), rows(name); got != want || !strings.Contains(got, "2:two:b") {
		t.Fatalf("restored rows %q, want %q", got, want)
	}
	var views uint64
	_ = root.QueryRow(context.Background(), "SELECT count() FROM system.tables WHERE database = {d:String} AND engine = 'View'",
		clickhouse.Named("d", copyName)).Scan(&views)
	if views != 1 {
		t.Fatalf("restored %d views", views)
	}
	if left, _ := filepath.Glob(filepath.Join(bdir, "argus-*")); len(left) != 0 {
		t.Fatalf("the restore's zip was left behind: %v", left)
	}
	// Not over a name that is there, nor from an archive with the wrong hash.
	if h = restore(tunnel.GrantRestore{Mode: tunnel.RestoreNew, NewName: copyName, Source: "local"}, ""); h.result.OK {
		t.Fatal("restored over an existing database")
	}
	if h = restore(tunnel.GrantRestore{Mode: tunnel.RestoreNew, NewName: "argus_t_bak_x", Source: "local"}, strings.Repeat("0", 64)); h.result.OK ||
		!strings.Contains(h.result.Error, "hash") {
		t.Fatalf("a wrong hash: %+v", h.result)
	}
	// A replace is refused before anything is touched.
	if h = restore(tunnel.GrantRestore{Mode: tunnel.RestoreReplace, ApprovalID: "req-1", RenameTo: name + tunnel.KeptMarker + "x", Source: "local"}, ""); h.answer.OK && h.result.OK {
		t.Fatal("a ClickHouse replace was accepted")
	}
	if rows(name) == "" {
		t.Fatal("the database was touched by a refused replace")
	}
}

// The database a backup holds is read from its metadata, with ClickHouse's
// file name escaping undone; a zip cut short is not called complete.
func TestClickHouseBackupZip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "b.zip")
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for _, n := range []string{"metadata/my%20db%2E1.sql", "metadata/my%20db%2E1/t.sql", "data/my%20db%2E1/t/all_1_1_0/data.bin", ".backup"} {
		w, _ := z.Create(n)
		_, _ = w.Write([]byte("x"))
	}
	_ = z.Close()
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if db, err := chBackupDB(path); err != nil || db != "my db.1" {
		t.Fatalf("database %q %v", db, err)
	}
	if _, err := chUnescapeFileName("bad%2"); err == nil {
		t.Fatal("a cut escape was read")
	}
	tail, _ := lastBytes(bytes.NewReader(buf.Bytes()), 22+65535)
	if !bytes.Contains(tail, chZipEnd) {
		t.Fatal("a whole zip does not look whole")
	}
	tail, _ = lastBytes(bytes.NewReader(buf.Bytes()[:buf.Len()-30]), 22+65535)
	if bytes.Contains(tail, chZipEnd) {
		t.Fatal("a zip cut short looks whole")
	}
	// A symlink planted where BACKUP writes is not read.
	link := filepath.Join(t.TempDir(), "argus-x.zip")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if f, err := openPlainFile(link); err == nil {
		_ = f.Close()
		t.Fatal("followed a symlink")
	}
	if f, err := openPlainFile(path); err != nil {
		t.Fatal(err)
	} else {
		_ = f.Close()
	}
	for _, d := range []string{"backups", "/var/lib/../etc", "/a/b'c", ""} {
		if validBackupDir(d) {
			t.Fatalf("%q taken as a backup folder", d)
		}
	}
	if !validBackupDir("/var/lib/clickhouse/backups") {
		t.Fatal("a plain folder refused")
	}
}
