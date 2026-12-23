//go:build !windows

package agent

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// myChainRun takes and restores MySQL chain backups of one database.
type myChainRun struct {
	t          *testing.T
	sock, name string
	port       int
	svc        TunnelService
	pub        ed25519.PublicKey
	key        ed25519.PrivateKey
	n          int
	files      map[string][]byte
	keys       map[string][]byte
}

func (r *myChainRun) grant(job string) tunnel.Grant {
	g := backupGrant(job, r.sock, r.port, r.name)
	g.Backup.Engine, g.Backup.AdminUser = tunnel.EngineMySQL, ""
	return g
}

func (r *myChainRun) dump(kind, base string) (string, tunnel.BackupResult) {
	r.t.Helper()
	priv, _ := tunnel.DeriveBackupKey(testSecret, "default")
	g := r.grant(tunnel.BackupJobDump)
	r.n++
	g.Backup.BackupID = fmt.Sprintf("0d0d0d0d-0d0d-4d0d-8d0d-%012d", time.Now().UnixNano()%1e9*1000+int64(r.n))
	g.Backup.Destination = tunnel.BackupDestBoth
	g.Backup.PublicKey = tunnel.EncodeBackupPublicKey(priv.PublicKey())
	g.Backup.Kind, g.Backup.Format, g.Backup.BaseID = kind, tunnel.BackupFormatNative, base
	h := runJob(r.t, r.svc, r.pub, r.key, g, nil)
	if !h.answer.OK || !h.result.OK {
		r.t.Fatalf("%s backup: %s %s at %s", kind, h.answer.Error, h.result.Error, h.result.Stage)
	}
	hdr, _, err := tunnel.ReadDumpHeader(bufio.NewReader(bytes.NewReader(h.data.Bytes())))
	if err != nil {
		r.t.Fatal(err)
	}
	dk, err := tunnel.UnwrapBackupKey(priv, hdr)
	if err != nil {
		r.t.Fatal(err)
	}
	r.files[g.Backup.BackupID], r.keys[g.Backup.BackupID] = h.data.Bytes(), dk
	return g.Backup.BackupID, h.result
}

func (r *myChainRun) restore(rs tunnel.GrantRestore, ids ...string) *backupHarness {
	r.t.Helper()
	g := r.grant(tunnel.BackupJobRestore)
	g.Backup.BackupID = ids[len(ids)-1]
	g.Backup.Restore = &rs
	for _, id := range ids {
		g.Backup.Parts = append(g.Backup.Parts, tunnel.GrantPart{BackupID: id, DataKey: base64.StdEncoding.EncodeToString(r.keys[id]),
			SHA256: tunnel.SHA256Hex(r.files[id]), Source: "local"})
	}
	return runJob(r.t, r.svc, r.pub, r.key, g, nil)
}

// A chain is a mysqldump that records its binary log position, then the
// binary log: each moment restores as it was, into another name, and up
// to a moment inside the last part. A statement the replay could not move
// to the new name refuses the restore rather than reach the live database.
func TestMySQLChainBacksUpAndRestoresEachMoment(t *testing.T) {
	sock, port := myTest(t)
	root := myRoot(t, sock)
	var binlog int
	var format string
	if err := root.QueryRow("SELECT @@log_bin, @@binlog_format").Scan(&binlog, &format); err != nil || binlog != 1 || format != "ROW" {
		t.Skipf("the test server's binary log is not on and row-based (log_bin=%d, binlog_format=%s)", binlog, format)
	}
	const name = "argus_t_chain"
	var made []string
	drop := func(n string) { _, _ = root.Exec("DROP DATABASE IF EXISTS `" + n + "`") }
	drop(name)
	t.Cleanup(func() {
		for _, n := range append(made, name) {
			drop(n)
		}
	})
	myExec(t, root, "CREATE DATABASE `"+name+"`", "CREATE TABLE `"+name+"`.probe (id int PRIMARY KEY, note varchar(50))",
		"INSERT INTO `"+name+"`.probe VALUES (1, 'one')")
	insert := func(id int) { myExec(t, root, fmt.Sprintf("INSERT INTO `%s`.probe VALUES (%d, 'n%d')", name, id, id)) }
	rowsOf := func(db string) string {
		var s sql.NullString
		if err := root.QueryRow("SELECT GROUP_CONCAT(id ORDER BY id) FROM `" + db + "`.probe").Scan(&s); err != nil {
			t.Fatalf("%s: %v", db, err)
		}
		return s.String
	}
	tables := func(db string) int {
		var n int
		_ = root.QueryRow("SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ?", db).Scan(&n)
		return n
	}

	svc, pub, key := newBackupService(t, "postgres://x@/x", t.TempDir())
	r := &myChainRun{t: t, sock: sock, port: port, name: name, svc: svc, pub: pub, key: key, files: map[string][]byte{}, keys: map[string][]byte{}}

	full, res := r.dump(tunnel.BackupKindFull, "")
	if res.Kind != tunnel.BackupKindFull || res.Format != tunnel.BackupFormatNative || res.Note != "" {
		t.Fatalf("full: %+v", res)
	}
	insert(2)
	i1, res := r.dump(tunnel.BackupKindIncremental, full)
	if res.Kind != tunnel.BackupKindIncremental || res.Note != "" {
		t.Fatalf("incremental: kind %q note %q", res.Kind, res.Note)
	}
	// The binary log part verifies on its own, and the chain test-restores.
	vg := r.grant(tunnel.BackupJobVerify)
	vg.Backup.BackupID, vg.Backup.Verify = i1, &tunnel.GrantVerify{Source: "local"}
	vg.Backup.DataKey, vg.Backup.SHA256 = base64.StdEncoding.EncodeToString(r.keys[i1]), tunnel.SHA256Hex(r.files[i1])
	if h := runJob(t, svc, pub, key, vg, nil); !h.answer.OK || !h.result.OK || h.result.Verify.Tool != "tar" {
		t.Fatalf("verify of the incremental: %s %s %+v", h.answer.Error, h.result.Error, h.result.Verify)
	}
	tg := r.grant(tunnel.BackupJobTest)
	tg.Backup.BackupID = i1
	scratch := fmt.Sprintf("argus_test_%08x", time.Now().UnixNano()&0xffffffff)
	made = append(made, scratch)
	tg.Backup.Test = &tunnel.GrantTest{Scratch: scratch, Source: "local"}
	for _, id := range []string{full, i1} {
		tg.Backup.Parts = append(tg.Backup.Parts, tunnel.GrantPart{BackupID: id, DataKey: base64.StdEncoding.EncodeToString(r.keys[id]),
			SHA256: tunnel.SHA256Hex(r.files[id]), Source: "local"})
	}
	if h := runJob(t, svc, pub, key, tg, nil); !h.answer.OK || !h.result.OK || !h.result.Test.Dropped {
		t.Fatalf("test restore of the chain: %s %s at %s", h.answer.Error, h.result.Error, h.result.Stage)
	} else if got := h.result.Test.Data.Tables; len(got) != 1 || got[0].Rows != 2 {
		t.Fatalf("the chain's copy holds %+v", got)
	}
	// Another database's writes are in the log, and stay out of a restore.
	myExec(t, root, "CREATE DATABASE IF NOT EXISTS argus_t_other", "CREATE TABLE IF NOT EXISTS argus_t_other.o (id int)",
		"INSERT INTO argus_t_other.o VALUES (9)")
	made = append(made, "argus_t_other")
	insert(3)
	// DDL run in the database, as an application's migration runs.
	c, err := root.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(t.Context(), "USE `"+name+"`"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(t.Context(), "CREATE TABLE later (id int)"); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	// A moment inside the next part: 33 is there then, gone by the backup.
	insert(33)
	var now time.Time
	var nowS string
	if err := root.QueryRow("SELECT DATE_FORMAT(UTC_TIMESTAMP(), '%Y-%m-%dT%H:%i:%sZ')").Scan(&nowS); err != nil {
		t.Fatal(err)
	}
	now, _ = time.Parse(time.RFC3339, nowS)
	moment := now.Add(time.Second)
	time.Sleep(time.Until(moment) + 1200*time.Millisecond)
	myExec(t, root, "DELETE FROM `"+name+"`.probe WHERE id = 33")
	i2, _ := r.dump(tunnel.BackupKindIncremental, i1)
	insert(4)
	diff, res := r.dump(tunnel.BackupKindDifferential, full)
	if res.Kind != tunnel.BackupKindDifferential {
		t.Fatalf("differential: kind %q note %q", res.Kind, res.Note)
	}

	for i, c := range []struct {
		chain  []string
		stopAt string
		want   string
		tables int
	}{
		{[]string{full}, "", "1", 1},
		{[]string{full, i1}, "", "1,2", 1},
		{[]string{full, i1, i2}, "", "1,2,3", 2},
		{[]string{full, i1, i2}, moment.UTC().Format(time.RFC3339), "1,2,3,33", 2},
		{[]string{full, diff}, "", "1,2,3,4", 2},
	} {
		newName := fmt.Sprintf("%s_m%d", name, i)
		made = append(made, newName)
		h := r.restore(tunnel.GrantRestore{Mode: tunnel.RestoreNew, NewName: newName, Source: "local", StopAt: c.stopAt}, c.chain...)
		if !h.answer.OK || !h.result.OK {
			t.Fatalf("restore %d: %s %s at %s", i, h.answer.Error, h.result.Error, h.result.Stage)
		}
		if got := rowsOf(newName); got != c.want || tables(newName) != c.tables {
			t.Fatalf("restore %d has rows %q and %d tables, want %q and %d", i, got, tables(newName), c.want, c.tables)
		}
	}
	var others int
	_ = root.QueryRow("SELECT COUNT(*) FROM argus_t_other.o").Scan(&others)
	if others != 1 {
		t.Fatalf("a restore replayed another database's writes: %d rows", others)
	}

	// DDL that names the database from outside it: replayed into another
	// name it would run against the live database, so the restore stops.
	myExec(t, root, "CREATE TABLE `"+name+"`.outside (id int)")
	i3, _ := r.dump(tunnel.BackupKindIncremental, diff)
	made = append(made, name+"_bad")
	h := r.restore(tunnel.GrantRestore{Mode: tunnel.RestoreNew, NewName: name + "_bad", Source: "local"}, full, diff, i3)
	if h.result.OK || !strings.Contains(h.result.Error, "cannot replay") || !strings.Contains(h.result.Error, "outside") {
		t.Fatalf("a statement naming the database: %+v", h.result)
	}
	var n int
	_ = root.QueryRow("SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = ?", name+"_bad").Scan(&n)
	if n != 0 {
		t.Fatal("a refused restore left its database")
	}

	// A base this server has no record of: a full, saying why.
	_, res = r.dump(tunnel.BackupKindIncremental, "0d0d0d0d-0d0d-4d0d-8d0d-000000000000")
	if res.Kind != tunnel.BackupKindFull || !strings.Contains(res.Note, "no longer on this server") {
		t.Fatalf("no base: kind %q note %q", res.Kind, res.Note)
	}
}

// mysqldump says where it stands in the binary log, in MySQL's old words
// and new ones.
func TestMySQLDumpPosition(t *testing.T) {
	for _, line := range []string{
		"-- CHANGE MASTER TO MASTER_LOG_FILE='binlog.000003', MASTER_LOG_POS=1207;",
		"-- CHANGE REPLICATION SOURCE TO SOURCE_LOG_FILE='binlog.000003', SOURCE_LOG_POS=1207;",
	} {
		h := &myHead{}
		_, _ = h.Write([]byte("-- MySQL dump\n" + line + "\n"))
		if pos, ok := h.position(); !ok || pos.File != "binlog.000003" || pos.Pos != 1207 {
			t.Errorf("%s: %+v %v", line, pos, ok)
		}
	}
	for tool, want := range map[string]string{
		"mysqldump  Ver 10.19 Distrib 10.11.14-MariaDB, for debian-linux-gnu": "--master-data=2",
		"mysqldump  Ver 8.0.46-0ubuntu0.24.04.5 for Linux on x86_64":          "--source-data=2",
		"mysqldump  Ver 8.0.25 for Linux on x86_64":                           "--master-data=2",
		"mysqldump  Ver 8.4.3 for Linux on x86_64":                            "--source-data=2",
	} {
		if got := mySourceDataFlag(tool); got != want {
			t.Errorf("%s: %s, want %s", tool, got, want)
		}
	}
}

// The replay guard: statements that name the database are refused when
// they would be dropped (run from another database) or reach the live one
// (into another name); row changes and the rest pass.
func TestMySQLGuardScan(t *testing.T) {
	log := func(lines ...string) *strings.Reader { return strings.NewReader(strings.Join(lines, "\n") + "\n") }
	ok := log("# at 4", "BINLOG '", "abc shop.x", "'/*!*/;", "use `shop`/*!*/;", "SET TIMESTAMP=1/*!*/;", "CREATE TABLE later (id int)", "/*!*/;")
	if bad := myGuardScan(ok, "shop", "shop_copy"); bad != "" {
		t.Fatalf("refused %q", bad)
	}
	for _, c := range []struct{ target, line, use string }{
		{"shop_copy", "CREATE TABLE `shop`.outside (id int)", ""},
		{"shop_copy", "ALTER TABLE shop.t ADD c int", "shop"},
		{"shop", "DROP TABLE `shop`.`t`", "other"},
	} {
		lines := []string{"# at 4"}
		if c.use != "" {
			lines = append(lines, "use `"+c.use+"`/*!*/;")
		}
		if bad := myGuardScan(log(append(lines, c.line, "/*!*/;")...), "shop", c.target); bad == "" {
			t.Errorf("into %s from %q: %s passed", c.target, c.use, c.line)
		}
	}
	// Into its own name, from inside it, a qualified statement is fine.
	if bad := myGuardScan(log("use `shop`/*!*/;", "ALTER TABLE shop.t ADD c int", "/*!*/;"), "shop", "shop"); bad != "" {
		t.Fatalf("refused %q", bad)
	}
}
