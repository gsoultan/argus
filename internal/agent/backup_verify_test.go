//go:build !windows

package agent

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

func verifyGrant(from tunnel.Grant, file, dk []byte, source string) tunnel.Grant {
	g := backupGrant(tunnel.BackupJobVerify, from.Backup.Host, from.Backup.Port, from.Backup.Name)
	g.Backup.Engine = from.Backup.Engine
	g.Backup.AdminUser = from.Backup.AdminUser
	g.Backup.DataKey = base64.StdEncoding.EncodeToString(dk)
	g.Backup.SHA256 = tunnel.SHA256Hex(file)
	g.Backup.Verify = &tunnel.GrantVerify{Source: source}
	return g
}

// sendFile streams file to the agent the way the control plane sends a
// copy it fetched from a destination.
func sendFile(file []byte) func(h *backupHarness) {
	return func(h *backupHarness) {
		for i := 0; i < len(file); i += tunnel.BackupDataChunk {
			_ = tunnel.WriteFrame(h.stream, tunnel.FrameBackupData, file[i:min(i+tunnel.BackupDataChunk, len(file))])
		}
		_ = tunnel.WriteFrame(h.stream, tunnel.FrameBackupEnd, nil)
	}
}

// stepNamed is the report's step called name.
func stepNamed(steps []tunnel.TestStep, name string) (tunnel.TestStep, bool) {
	for _, s := range steps {
		if s.Name == name {
			return s, true
		}
	}
	return tunnel.TestStep{}, false
}

func TestVerifyReadsTheArchiveAndRefusesAChangedOne(t *testing.T) {
	dsn, host, port, dbname := backupTest(t)
	dir := t.TempDir()
	svc, pub, key := newBackupService(t, dsn, dir)
	mustExec(t, dsn, `CREATE TABLE IF NOT EXISTS backup_probe (id int PRIMARY KEY, note text)`)
	mustExec(t, dsn, `INSERT INTO backup_probe SELECT g, 'row' FROM generate_series(1, 25) g ON CONFLICT DO NOTHING`)
	g, file, dk := dumpFor(t, svc, pub, key, host, port, dbname)

	// This server's copy.
	h := runJob(t, svc, pub, key, verifyGrant(g, file, dk, "local"), nil)
	if !h.answer.OK || !h.result.OK {
		t.Fatalf("verify: %s %s", h.answer.Error, h.result.Error)
	}
	v := h.result.Verify
	if v == nil || v.Tool != "pg_restore --list" || v.Tables < 1 || len(v.Steps) != 2 {
		t.Fatalf("verify result: %+v", v)
	}
	if s, _ := stepNamed(v.Steps, "Readable"); !s.OK || !strings.Contains(s.Detail, "table") {
		t.Fatalf("Readable: %+v", s)
	}

	// A copy the control plane fetched from a destination.
	h = runJob(t, svc, pub, key, verifyGrant(g, file, dk, "stream"), sendFile(file))
	if !h.answer.OK || !h.result.OK {
		t.Fatalf("verify of a stream: %s %s", h.answer.Error, h.result.Error)
	}
	if s, _ := stepNamed(h.result.Verify.Steps, "Hash"); !strings.Contains(s.Detail, "the copy the control plane sent") {
		t.Fatalf("Hash: %+v", s)
	}

	// One bit changed in the copy on the destination: the hash says so, and
	// the archive is never opened.
	bad := append([]byte{}, file...)
	bad[len(bad)/2] ^= 1
	h = runJob(t, svc, pub, key, verifyGrant(g, file, dk, "stream"), sendFile(bad))
	if !h.answer.OK || h.result.OK || !strings.Contains(h.result.Error, "hash") {
		t.Fatalf("a changed stream verified: %+v", h.result)
	}
	if _, ok := stepNamed(h.result.Verify.Steps, "Readable"); ok {
		t.Fatal("a changed archive was read")
	}

	// And on this server's own disk.
	var local string
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, backupExt) {
			local = p
		}
		return nil
	})
	if local == "" {
		t.Fatal("the dump is not on the server")
	}
	if err := os.WriteFile(local, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	h = runJob(t, svc, pub, key, verifyGrant(g, file, dk, "local"), nil)
	if !h.answer.OK || h.result.OK || !strings.Contains(h.result.Error, "hash") {
		t.Fatalf("a changed local copy verified: %+v", h.result)
	}
}

// A grant cannot turn a verify into a restore: no restore, no test, no
// parts, and only the two sources.
func TestVerifyGrantIsNarrow(t *testing.T) {
	dsn, host, port, dbname := backupTest(t)
	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	g, file, dk := dumpFor(t, svc, pub, key, host, port, dbname)
	for name, edit := range map[string]func(g *tunnel.Grant){
		"no source": func(g *tunnel.Grant) { g.Backup.Verify = nil },
		"a path":    func(g *tunnel.Grant) { g.Backup.Verify.Source = "/etc/passwd" },
		"no key":    func(g *tunnel.Grant) { g.Backup.DataKey = "" },
		"no hash":   func(g *tunnel.Grant) { g.Backup.SHA256 = "" },
		"a restore": func(g *tunnel.Grant) {
			g.Backup.Restore = &tunnel.GrantRestore{Mode: tunnel.RestoreNew, NewName: "x", Source: "local"}
		},
		"a bad backup": func(g *tunnel.Grant) { g.Backup.BackupID = "../../x" },
	} {
		vg := verifyGrant(g, file, dk, "local")
		edit(&vg)
		if h := runJob(t, svc, pub, key, vg, nil); h.answer.OK {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestIntegrityChecksTheLiveDatabaseAndTheTestCopy(t *testing.T) {
	dsn, host, port, dbname := backupTest(t)
	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	if _, err := pgTool("pg_amcheck"); err != nil {
		t.Skip("pg_amcheck is not installed")
	}
	mustExec(t, dsn, `CREATE TABLE IF NOT EXISTS backup_probe (id int PRIMARY KEY, note text)`)
	mustExec(t, dsn, `INSERT INTO backup_probe SELECT g, 'row' FROM generate_series(1, 25) g ON CONFLICT DO NOTHING`)
	mustExec(t, dsn, `ANALYZE backup_probe`)

	h := runJob(t, svc, pub, key, backupGrant(tunnel.BackupJobIntegrity, host, port, dbname), nil)
	if !h.answer.OK || !h.result.OK {
		t.Fatalf("integrity: %s %s", h.answer.Error, h.result.Error)
	}
	r := h.result.Integrity
	if r == nil || r.Tool != "pg_amcheck" || r.Checked < 2 || len(r.Problems) != 0 {
		t.Fatalf("integrity result: %+v", r)
	}

	// A test restore now runs it on the copy too, and reads the live
	// database's own estimate of its rows.
	g, file, dk := dumpFor(t, svc, pub, key, host, port, dbname)
	scratch := fmt.Sprintf("argus_test_%08x", time.Now().UnixNano()&0xffffffff)
	t.Cleanup(func() { mustExec(t, withDB(dsn, "postgres"), "DROP DATABASE IF EXISTS "+scratch) })
	h = runJob(t, svc, pub, key, testGrant(g, file, dk, scratch, "local", nil), nil)
	if !h.answer.OK || !h.result.OK {
		t.Fatalf("test restore: %s %s", h.answer.Error, h.result.Error)
	}
	tr := h.result.Test
	if s, ok := stepNamed(tr.Steps, "Corruption check"); !ok || !s.OK {
		t.Fatalf("no corruption check of the copy: %+v", tr.Steps)
	}
	if tr.Data.Checker == nil || tr.Data.Checker.Tool != "pg_amcheck" || len(tr.Data.Checker.Problems) != 0 {
		t.Fatalf("checker: %+v", tr.Data.Checker)
	}
	live := false
	for _, l := range tr.Live {
		live = live || (l.Name == "public.backup_probe" && l.Rows == 25)
	}
	if !live {
		t.Fatalf("the live estimate is missing: %+v", tr.Live)
	}
}
