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

// msChainRun takes and restores SQL Server chain backups of one database.
type msChainRun struct {
	t     *testing.T
	m     msService
	svc   TunnelService
	pub   ed25519.PublicKey
	key   ed25519.PrivateKey
	name  string
	n     int
	files map[string][]byte
	keys  map[string][]byte
}

func (r *msChainRun) dump(kind, format, base string, summaries bool) (string, tunnel.BackupResult) {
	r.t.Helper()
	priv, _ := tunnel.DeriveBackupKey(testSecret, "default")
	g := msBackupGrant(tunnel.BackupJobDump, r.m, r.name)
	r.n++
	g.Backup.BackupID = fmt.Sprintf("0e0e0e0e-0e0e-4e0e-8e0e-%012d", time.Now().UnixNano()%1e9*1000+int64(r.n))
	g.Backup.Destination = tunnel.BackupDestBoth
	g.Backup.PublicKey = tunnel.EncodeBackupPublicKey(priv.PublicKey())
	g.Backup.Kind, g.Backup.Format, g.Backup.BaseID, g.Backup.Summaries = kind, format, base, summaries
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

func (r *msChainRun) restore(rs tunnel.GrantRestore, stream string, ids ...string) *backupHarness {
	r.t.Helper()
	g := msBackupGrant(tunnel.BackupJobRestore, r.m, r.name)
	g.Backup.BackupID = ids[len(ids)-1]
	g.Backup.Restore = &rs
	for _, id := range ids {
		p := tunnel.GrantPart{BackupID: id, DataKey: base64.StdEncoding.EncodeToString(r.keys[id]),
			SHA256: tunnel.SHA256Hex(r.files[id]), Source: "local"}
		if id == stream {
			p.Source = "stream"
		}
		g.Backup.Parts = append(g.Backup.Parts, p)
	}
	return runJob(r.t, r.svc, r.pub, r.key, g, func(h *backupHarness) {
		if stream == "" {
			return
		}
		file := r.files[stream]
		for i := 0; i < len(file); i += tunnel.BackupDataChunk {
			_ = tunnel.WriteFrame(h.stream, tunnel.FrameBackupData, file[i:min(i+tunnel.BackupDataChunk, len(file))])
		}
		_ = tunnel.WriteFrame(h.stream, tunnel.FrameBackupEnd, nil)
	})
}

func TestMSSQLChainBacksUpAndRestoresEachMoment(t *testing.T) {
	m, staging := msBackupTest(t)
	pw, port := msTest(t)
	root := msRoot(t, pw, port)
	const name = "argus_t_chain"
	var made []string
	drop := func(n string) {
		_, _ = root.Exec("IF DB_ID(N'" + n + "') IS NOT NULL BEGIN ALTER DATABASE [" + n + "] SET SINGLE_USER WITH ROLLBACK IMMEDIATE; DROP DATABASE [" + n + "] END")
	}
	drop(name)
	// msdb keeps a week of history by name: an earlier run's would read as
	// another tool's backups.
	msExec(t, root, "EXEC msdb.dbo.sp_delete_database_backuphistory @database_name = N'"+name+"'")
	t.Cleanup(func() {
		for _, n := range append(made, name) {
			drop(n)
		}
	})
	msExec(t, root, "CREATE DATABASE ["+name+"]", "ALTER DATABASE ["+name+"] SET RECOVERY SIMPLE",
		"CREATE TABLE ["+name+"].dbo.probe (id int PRIMARY KEY)", "INSERT INTO ["+name+"].dbo.probe VALUES (1)")
	insert := func(id int) { msExec(t, root, fmt.Sprintf("INSERT INTO [%s].dbo.probe VALUES (%d)", name, id)) }
	rowsOf := func(db string) string {
		var s sql.NullString
		if err := root.QueryRow("SELECT STRING_AGG(CAST(id AS varchar(10)), ',') WITHIN GROUP (ORDER BY id) FROM [" + db + "].dbo.probe").Scan(&s); err != nil {
			t.Fatalf("%s: %v", db, err)
		}
		return s.String
	}

	svc, pub, key := newBackupService(t, "postgres://x@/x", t.TempDir())
	r := &msChainRun{t: t, m: m, svc: svc, pub: pub, key: key, name: name, files: map[string][]byte{}, keys: map[string][]byte{}}
	native := tunnel.BackupFormatNative

	// In SIMPLE, an incremental becomes a full that puts the database in FULL.
	full, res := r.dump(tunnel.BackupKindIncremental, native, "0e0e0e0e-0e0e-4e0e-8e0e-999999999999", true)
	if res.Kind != tunnel.BackupKindFull || !res.SummariesOn || !strings.Contains(res.Note, "FULL recovery model") {
		t.Fatalf("first run: kind %q summariesOn %v note %q", res.Kind, res.SummariesOn, res.Note)
	}
	var model string
	_ = root.QueryRow("SELECT recovery_model_desc FROM sys.databases WHERE name = @p1", name).Scan(&model)
	if model != "FULL" {
		t.Fatalf("recovery model %s, want FULL", model)
	}
	insert(2)
	i1, res := r.dump(tunnel.BackupKindIncremental, native, full, true)
	if res.Kind != tunnel.BackupKindIncremental || res.Note != "" {
		t.Fatalf("incremental: kind %q note %q", res.Kind, res.Note)
	}
	insert(3)
	// A moment inside the next log backup: 33 is there then, and gone by
	// the time the backup is taken.
	insert(33)
	var now time.Time
	if err := root.QueryRow("SELECT SYSDATETIMEOFFSET()").Scan(&now); err != nil {
		t.Fatal(err)
	}
	moment := now.Truncate(time.Second).Add(time.Second)
	time.Sleep(time.Until(moment) + 300*time.Millisecond)
	msExec(t, root, "DELETE FROM ["+name+"].dbo.probe WHERE id = 33")
	i2, _ := r.dump(tunnel.BackupKindIncremental, native, i1, true)
	insert(4)
	diff, res := r.dump(tunnel.BackupKindDifferential, native, full, true)
	if res.Kind != tunnel.BackupKindDifferential || res.Note != "" {
		t.Fatalf("differential: kind %q note %q", res.Kind, res.Note)
	}
	insert(5)
	i3, res := r.dump(tunnel.BackupKindIncremental, native, diff, true)
	if res.Kind != tunnel.BackupKindIncremental {
		t.Fatalf("incremental on a differential: kind %q note %q", res.Kind, res.Note)
	}

	// A log backup verifies on its own, and the chain test-restores into a
	// throwaway copy that is counted and dropped.
	vg := msBackupGrant(tunnel.BackupJobVerify, r.m, name)
	vg.Backup.BackupID, vg.Backup.Verify = i3, &tunnel.GrantVerify{Source: "local"}
	vg.Backup.DataKey, vg.Backup.SHA256 = base64.StdEncoding.EncodeToString(r.keys[i3]), tunnel.SHA256Hex(r.files[i3])
	if h := runJob(t, r.svc, r.pub, r.key, vg, nil); !h.result.OK || !strings.Contains(h.result.Verify.Steps[1].Detail, "log backup") {
		t.Fatalf("verify of a log backup: %s %+v", h.result.Error, h.result.Verify)
	}
	tg := msBackupGrant(tunnel.BackupJobTest, r.m, name)
	tg.Backup.BackupID = i3
	scratch := fmt.Sprintf("argus_test_%08x", time.Now().UnixNano()&0xffffffff)
	made = append(made, scratch)
	tg.Backup.Test = &tunnel.GrantTest{Scratch: scratch, Source: "local"}
	for _, id := range []string{full, diff, i3} {
		tg.Backup.Parts = append(tg.Backup.Parts, tunnel.GrantPart{BackupID: id, DataKey: base64.StdEncoding.EncodeToString(r.keys[id]),
			SHA256: tunnel.SHA256Hex(r.files[id]), Source: "local"})
	}
	if h := runJob(t, r.svc, r.pub, r.key, tg, nil); !h.result.OK || !h.result.Test.Dropped {
		t.Fatalf("test restore of the chain: %s at %s", h.result.Error, h.result.Stage)
	} else if got := h.result.Test.Data.Tables; len(got) != 1 || got[0].Rows != 5 {
		t.Fatalf("the chain's copy holds %+v", got)
	}

	// Each moment restores as it was; one with a part streamed down.
	for i, c := range []struct {
		chain  []string
		stream string
		want   string
	}{
		{[]string{full}, "", "1"},
		{[]string{full, i1}, i1, "1,2"},
		{[]string{full, i1, i2}, "", "1,2,3"},
		{[]string{full, diff}, "", "1,2,3,4"},
		{[]string{full, diff, i3}, diff, "1,2,3,4,5"},
	} {
		newName := fmt.Sprintf("%s_m%d", name, i)
		made = append(made, newName)
		h := r.restore(tunnel.GrantRestore{Mode: tunnel.RestoreNew, NewName: newName, Source: "local"}, c.stream, c.chain...)
		if !h.answer.OK || !h.result.OK {
			t.Fatalf("restore %d: %s %s at %s", i, h.answer.Error, h.result.Error, h.result.Stage)
		}
		if got := rowsOf(newName); got != c.want {
			t.Fatalf("restore %d has rows %q, want %q", i, got, c.want)
		}
	}

	// To a moment inside the last log backup (STOPAT), and not to one after
	// it ends: SQL Server would leave the database restoring, with only a
	// warning, so the agent checks it came online.
	made = append(made, name+"_at", name+"_late")
	h := r.restore(tunnel.GrantRestore{Mode: tunnel.RestoreNew, NewName: name + "_at", Source: "local",
		StopAt: moment.UTC().Format(time.RFC3339)}, "", full, i1, i2)
	if !h.result.OK || rowsOf(name+"_at") != "1,2,3,33" {
		t.Fatalf("restore to %s: %s at %s", moment, h.result.Error, h.result.Stage)
	}
	h = r.restore(tunnel.GrantRestore{Mode: tunnel.RestoreNew, NewName: name + "_late", Source: "local",
		StopAt: time.Now().UTC().Format(time.RFC3339)}, "", full, i1, i2)
	if h.result.OK || !strings.Contains(h.result.Error, "after the last log backup ends") {
		t.Fatalf("a moment after the log: %+v", h.result)
	}
	var late int
	_ = root.QueryRow("SELECT COUNT(*) FROM sys.databases WHERE name = @p1", name+"_late").Scan(&late)
	if late != 0 {
		t.Fatal("a restore past the log left its database")
	}
	// Not from a chain that ends in a full or a differential.
	if h = r.restore(tunnel.GrantRestore{Mode: tunnel.RestoreNew, NewName: name + "_late", Source: "local",
		StopAt: moment.UTC().Format(time.RFC3339)}, "", full, diff); h.result.OK {
		t.Fatal("a moment after a differential restored")
	}

	// A chain out of order is refused, and leaves nothing behind.
	made = append(made, name+"_bad")
	if h := r.restore(tunnel.GrantRestore{Mode: tunnel.RestoreNew, NewName: name + "_bad", Source: "local"}, "", i1, full); h.result.OK {
		t.Fatal("a chain that starts with an incremental restored")
	}
	var n int
	_ = root.QueryRow("SELECT COUNT(*) FROM sys.databases WHERE name = @p1", name+"_bad").Scan(&n)
	if n != 0 {
		t.Fatal("a failed chain restore left its database")
	}

	// Replace, from a chain: the current database is kept.
	insert(6)
	kept := name + tunnel.KeptMarker + "20261201t0300"
	made = append(made, kept)
	h = r.restore(tunnel.GrantRestore{Mode: tunnel.RestoreReplace, ApprovalID: "req-1", RenameTo: kept, Source: "local"}, "", full, diff)
	if !h.result.OK || h.result.RenamedTo != kept || rowsOf(name) != "1,2,3,4" || rowsOf(kept) != "1,2,3,4,5,6" {
		t.Fatalf("replace: %+v", h.result)
	}
	drop(name)
	msExec(t, root, "ALTER DATABASE ["+kept+"] MODIFY NAME = ["+name+"]")

	// Another tool's log backup splits the chain: the next run is a full.
	msExec(t, root, "BACKUP LOG ["+name+"] TO DISK = N'/var/opt/mssql/data/other_tool.trn' WITH INIT")
	_, res = r.dump(tunnel.BackupKindIncremental, native, i3, true)
	if res.Kind != tunnel.BackupKindFull || !strings.Contains(res.Note, "another tool") {
		t.Fatalf("after another tool's log backup: kind %q note %q", res.Kind, res.Note)
	}
	cat := runJob(t, svc, pub, key, msBackupGrant(tunnel.BackupJobCatalog, m, name), nil)
	if cat.result.Catalog == nil || cat.result.Catalog.LogWhy == "" || cat.result.Catalog.RecoveryModel != "FULL" {
		t.Fatalf("catalog: %+v", cat.result.Catalog)
	}

	// Another tool's full moves the differential base: a full again.
	full2, _ := r.dump(tunnel.BackupKindFull, native, "", false)
	msExec(t, root, "BACKUP DATABASE ["+name+"] TO DISK = N'/var/opt/mssql/data/other_tool.bak' WITH INIT")
	_, res = r.dump(tunnel.BackupKindDifferential, native, full2, false)
	if res.Kind != tunnel.BackupKindFull || !strings.Contains(res.Note, "Another full backup") {
		t.Fatalf("after another tool's full: kind %q note %q", res.Kind, res.Note)
	}
	_ = staging
}
