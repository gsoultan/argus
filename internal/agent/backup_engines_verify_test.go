//go:build !windows

package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Verify, test restores and corruption checks of MySQL or MariaDB, SQL Server
and ClickHouse, against real servers, with the same settings as each
engine's backup tests. They were Postgres only: a backup of any other engine
was never proven to restore, and nothing read it back after the day it was
taken.
*/

type engineRun struct {
	t        *testing.T
	svc      TunnelService
	pub      ed25519.PublicKey
	key      ed25519.PrivateKey
	grant    func(job string) tunnel.Grant
	file, dk []byte
	// there says whether a database of that name is on the server.
	there func(name string) bool
}

// dump backs the database up and keeps the file and its key.
func (r *engineRun) dump() {
	r.t.Helper()
	priv, _ := tunnel.DeriveBackupKey(testSecret, "default")
	g := r.grant(tunnel.BackupJobDump)
	g.Backup.Destination = tunnel.BackupDestBoth
	g.Backup.PublicKey = tunnel.EncodeBackupPublicKey(priv.PublicKey())
	h := runJob(r.t, r.svc, r.pub, r.key, g, nil)
	if !h.answer.OK || !h.result.OK {
		r.t.Fatalf("dump: %s; %s: %s", h.answer.Error, h.result.Stage, h.result.Error)
	}
	hdr, _, err := tunnel.ReadDumpHeader(bufio.NewReader(bytes.NewReader(h.data.Bytes())))
	if err != nil {
		r.t.Fatal(err)
	}
	if r.dk, err = tunnel.UnwrapBackupKey(priv, hdr); err != nil {
		r.t.Fatal(err)
	}
	r.file = h.data.Bytes()
}

func (r *engineRun) keyed(job string) tunnel.Grant {
	g := r.grant(job)
	g.Backup.DataKey = base64.StdEncoding.EncodeToString(r.dk)
	g.Backup.SHA256 = tunnel.SHA256Hex(r.file)
	return g
}

// verify checks the backup is read to the end by the engine's own reader,
// from this server's copy and from a stream, and that a changed copy is
// refused before it is opened.
func (r *engineRun) verify(tool string, tables int) {
	r.t.Helper()
	g := r.keyed(tunnel.BackupJobVerify)
	g.Backup.Verify = &tunnel.GrantVerify{Source: "local"}
	h := runJob(r.t, r.svc, r.pub, r.key, g, nil)
	if !h.answer.OK || !h.result.OK {
		r.t.Fatalf("verify: %s; %s: %s %+v", h.answer.Error, h.result.Stage, h.result.Error, h.result.Verify)
	}
	if v := h.result.Verify; v.Tool != tool || v.Tables != tables {
		r.t.Fatalf("verify read with %q, %d tables: %+v", v.Tool, v.Tables, v.Steps)
	}
	g = r.keyed(tunnel.BackupJobVerify)
	g.Backup.Verify = &tunnel.GrantVerify{Source: "stream"}
	if h = runJob(r.t, r.svc, r.pub, r.key, g, sendFile(r.file)); !h.result.OK {
		r.t.Fatalf("verify of a stream: %s", h.result.Error)
	}
	bad := append([]byte{}, r.file...)
	bad[len(bad)-10] ^= 1
	g = r.keyed(tunnel.BackupJobVerify)
	g.Backup.Verify = &tunnel.GrantVerify{Source: "stream"}
	if h = runJob(r.t, r.svc, r.pub, r.key, g, sendFile(bad)); h.result.OK || !strings.Contains(h.result.Error, "hash") {
		r.t.Fatalf("a changed copy verified: %+v", h.result)
	}
}

// testRestore restores into a throwaway copy, counts it, checks it for
// corruption, and drops it.
func (r *engineRun) testRestore(table string, rows int64, checks []tunnel.TestCheck) *tunnel.BackupTestResult {
	r.t.Helper()
	scratch := fmt.Sprintf("argus_test_%08x", time.Now().UnixNano()&0xffffffff)
	r.t.Cleanup(func() {
		d := r.grant(tunnel.BackupJobDropTest)
		d.Backup.Kept = scratch
		runJob(r.t, r.svc, r.pub, r.key, d, nil)
	})
	g := r.keyed(tunnel.BackupJobTest)
	g.Backup.Test = &tunnel.GrantTest{Scratch: scratch, Source: "local"}
	g.Backup.Checks = checks
	h := runJob(r.t, r.svc, r.pub, r.key, g, nil)
	if !h.answer.OK || !h.result.OK || h.result.Test == nil || h.result.Test.Data == nil {
		r.t.Fatalf("test restore: %s; %s: %s %+v", h.answer.Error, h.result.Stage, h.result.Error, h.result.Test)
	}
	tr := h.result.Test
	if !tr.Dropped || r.there(scratch) {
		r.t.Fatal("the test copy was not dropped")
	}
	got := int64(-2)
	for _, x := range tr.Data.Tables {
		if x.Name == table {
			got = x.Rows
		}
	}
	if got != rows {
		r.t.Fatalf("%s has %d rows in the copy, want %d: %+v", table, got, rows, tr.Data.Tables)
	}
	live := false
	for _, x := range tr.Live {
		live = live || x.Name == table
	}
	if !live {
		r.t.Fatalf("no live estimate for %s: %+v", table, tr.Live)
	}
	if s, ok := stepNamed(tr.Steps, "Corruption check"); !ok || !s.OK || tr.Data.Checker == nil || len(tr.Data.Checker.Problems) != 0 {
		r.t.Fatalf("corruption check of the copy: %+v %+v", tr.Steps, tr.Data.Checker)
	}
	return tr
}

// integrity checks the live database.
func (r *engineRun) integrity(tool string) {
	r.t.Helper()
	h := runJob(r.t, r.svc, r.pub, r.key, r.grant(tunnel.BackupJobIntegrity), nil)
	if !h.answer.OK || !h.result.OK {
		r.t.Fatalf("integrity: %s; %s: %s", h.answer.Error, h.result.Stage, h.result.Error)
	}
	if c := h.result.Integrity; c == nil || c.Tool != tool || c.Checked < 1 || len(c.Problems) != 0 {
		r.t.Fatalf("integrity: %+v", c)
	}
}

func TestMySQLVerifyTestRestoreAndCorruptionCheck(t *testing.T) {
	sock, port := myTest(t)
	root := myRoot(t, sock)
	const name = "argus_t_verify"
	myDB(t, root, name)
	myExec(t, root, "CREATE TABLE `"+name+"`.logs (id int PRIMARY KEY) ENGINE=MyISAM", "INSERT INTO `"+name+"`.logs VALUES (1),(2)",
		"CREATE VIEW `"+name+"`.named AS SELECT name FROM `"+name+"`.items", "ANALYZE TABLE `"+name+"`.items")
	svc, pub, key := newBackupService(t, "postgres://x@/x", t.TempDir())
	r := &engineRun{t: t, svc: svc, pub: pub, key: key,
		grant: func(job string) tunnel.Grant {
			g := backupGrant(job, sock, port, name)
			g.Backup.Engine, g.Backup.AdminUser = tunnel.EngineMySQL, ""
			return g
		},
		there: func(n string) bool { ok, _ := myDBThere(root, n); return ok }}
	r.dump()
	r.verify("mysqldump", 2)
	tr := r.testRestore("items", 3, []tunnel.TestCheck{
		{Name: "Three items", SQL: "SELECT COUNT(*) = 3 FROM items"},
		// A read-only transaction stops a check that writes.
		{Name: "Sneaky", SQL: "SELECT COUNT(*) FROM items FOR UPDATE"},
	})
	if len(tr.Expected) != 2 {
		t.Fatalf("the dump lists %v", tr.Expected)
	}
	byName := map[string]tunnel.CheckResult{}
	for _, c := range tr.Data.Checks {
		byName[c.Name] = c
	}
	if !byName["Three items"].OK {
		t.Fatalf("checks: %+v", tr.Data.Checks)
	}
	r.integrity("CHECK TABLE")

	// The live database's discovery does not list a test copy.
	if ok, _ := myDBThere(root, name); !ok {
		t.Fatal("the live database is gone")
	}
}

func TestMSSQLVerifyTestRestoreAndCorruptionCheck(t *testing.T) {
	m, _ := msBackupTest(t)
	pw, port := msTest(t)
	root := msRoot(t, pw, port)
	const name = "argus_t_verify"
	drop := func(n string) {
		_, _ = root.Exec("IF DB_ID(N'" + n + "') IS NOT NULL BEGIN ALTER DATABASE [" + n + "] SET SINGLE_USER WITH ROLLBACK IMMEDIATE; DROP DATABASE [" + n + "] END")
	}
	drop(name)
	t.Cleanup(func() { drop(name) })
	msExec(t, root, "CREATE DATABASE ["+name+"]",
		"CREATE TABLE ["+name+"].dbo.probe (id int PRIMARY KEY, note nvarchar(50))",
		"INSERT INTO ["+name+"].dbo.probe VALUES (1, N'one'), (2, N'two')")
	svc, pub, key := newBackupService(t, "postgres://x@/x", t.TempDir())
	r := &engineRun{t: t, svc: svc, pub: pub, key: key,
		grant: func(job string) tunnel.Grant { return msBackupGrant(job, m, name) },
		there: func(n string) bool {
			var id *int
			_ = root.QueryRow("SELECT DB_ID(@p1)", n).Scan(&id)
			return id != nil
		}}
	r.dump()
	r.verify("RESTORE VERIFYONLY", -1)
	r.testRestore("dbo.probe", 2, nil)
	// Custom checks are refused on SQL Server: there is no read-only
	// transaction to hold them to.
	g := r.keyed(tunnel.BackupJobTest)
	g.Backup.Test = &tunnel.GrantTest{Scratch: "argus_test_0000abcd", Source: "local"}
	g.Backup.Checks = []tunnel.TestCheck{{Name: "x", SQL: "SELECT 1"}}
	if h := runJob(t, svc, pub, key, g, nil); h.answer.OK {
		t.Fatal("a SQL Server test restore took custom checks")
	}
	r.integrity("DBCC CHECKDB")
}

func TestClickHouseVerifyTestRestoreAndCorruptionCheck(t *testing.T) {
	port := chTest(t)
	bdir := os.Getenv("ARGUS_TEST_CLICKHOUSE_BACKUP_DIR")
	if bdir == "" {
		t.Skip("ARGUS_TEST_CLICKHOUSE_BACKUP_DIR is not set")
	}
	root := chRoot(t, port)
	const name = "argus_t_verify"
	chDB(t, root, name)
	chExec(t, root, "CREATE TABLE "+name+".mem (id UInt8) ENGINE = Memory", "INSERT INTO "+name+".mem VALUES (1)",
		"CREATE VIEW "+name+".named AS SELECT id, name FROM "+name+".items")
	conf := filepath.Join(t.TempDir(), "clickhouse.conf")
	if err := os.WriteFile(conf, []byte("user = default\npassword =\nbackup_dir = "+bdir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	key, _ := tunnel.GrantKeyFromSecret(testSecret)
	pub := key.Public().(ed25519.PublicKey)
	svc := Backup(BackupConfig{Verifier: &tunnel.GrantVerifier{Host: "db-01"}, Dir: t.TempDir(),
		ClickHouseAdminFile: filepath.Join(t.TempDir(), "none.conf")})
	r := &engineRun{t: t, svc: svc, pub: pub, key: key,
		grant: func(job string) tunnel.Grant {
			g := backupGrant(job, "127.0.0.1", port, name)
			g.Backup.Engine, g.Backup.AdminUser, g.Backup.ConfigPath = tunnel.EngineClickHouse, "", conf
			return g
		},
		there: func(n string) bool {
			var c uint64
			_ = root.QueryRow(context.Background(), "SELECT count() FROM system.databases WHERE name = {n:String}",
				map[string]any{"n": n}).Scan(&c)
			return c > 0
		}}
	r.dump()
	r.verify("zip CRC-32", 3)
	tr := r.testRestore("items", 3, []tunnel.TestCheck{{Name: "Three", SQL: "SELECT count() = 3 FROM items"}})
	if len(tr.Data.Checks) != 1 || !tr.Data.Checks[0].OK {
		t.Fatalf("checks: %+v", tr.Data.Checks)
	}
	// The Memory table cannot be checked, and says so; the MergeTree one is.
	h := runJob(t, svc, pub, key, r.grant(tunnel.BackupJobIntegrity), nil)
	c := h.result.Integrity
	if !h.result.OK || c == nil || c.Checked != 1 || len(c.Skipped) != 1 || !strings.Contains(c.Skipped[0], "mem") {
		t.Fatalf("integrity: %s %+v", h.result.Error, c)
	}
}
