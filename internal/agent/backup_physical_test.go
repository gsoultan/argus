//go:build !windows

package agent

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Whole-server backups against a real Postgres 17 or later. pg_ctl will not
run as root, and the restore copy is made under the account's home, so
these run as the postgres account:

	sudo -u postgres env ARGUS_TEST_PG_SUPER_DSN='postgres://postgres@/shop?host=/tmp/pg17&port=55417' \
	    go test ./internal/agent/ -run Physical
*/

func physicalTest(t *testing.T) (dsn, host string, port int, dbname string) {
	t.Helper()
	dsn, host, port, dbname = backupTest(t)
	if os.Geteuid() == 0 {
		t.Skip("pg_ctl does not run as root; run these as the postgres account")
	}
	v, _ := strconv.Atoi(queryOne(t, dsn, "SELECT current_setting('server_version_num')"))
	if v/10000 < tunnel.PhysicalMinMajor {
		t.Skipf("Postgres %d cannot take incremental backups", v/10000)
	}
	return
}

type physicalRun struct {
	t        *testing.T
	svc      TunnelService
	pub      ed25519.PublicKey
	key      ed25519.PrivateKey
	host     string
	port     int
	db       string
	n        int
	files    map[string][]byte
	keys     map[string][]byte
	lastNote string
}

func (r *physicalRun) id() string {
	r.n++
	return fmt.Sprintf("0f0f0f0f-0f0f-4f0f-8f0f-%012d", time.Now().UnixNano()%1e9*1000+int64(r.n))
}

// dump takes a backup of kind on base and returns its id and what it wrote.
func (r *physicalRun) dump(kind, base string) (string, tunnel.BackupResult) {
	r.t.Helper()
	priv, _ := tunnel.DeriveBackupKey(testSecret, "default")
	g := backupGrant(tunnel.BackupJobDump, r.host, r.port, r.db)
	g.Backup.BackupID = r.id()
	g.Backup.Destination = tunnel.BackupDestBoth
	g.Backup.PublicKey = tunnel.EncodeBackupPublicKey(priv.PublicKey())
	g.Backup.Kind, g.Backup.Format, g.Backup.BaseID, g.Backup.Summaries = kind, tunnel.BackupFormatPhysical, base, true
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

func (r *physicalRun) parts(ids ...string) []tunnel.GrantPart {
	var out []tunnel.GrantPart
	for _, id := range ids {
		out = append(out, tunnel.GrantPart{BackupID: id, DataKey: base64.StdEncoding.EncodeToString(r.keys[id]),
			SHA256: tunnel.SHA256Hex(r.files[id]), Source: "local"})
	}
	return out
}

func TestPhysicalChainBacksUpAndRestoresEachMoment(t *testing.T) {
	dsn, host, port, dbname := physicalTest(t)
	dir := t.TempDir()
	svc, pub, key := newBackupService(t, dsn, dir)
	r := &physicalRun{t: t, svc: svc, pub: pub, key: key, host: host, port: port, db: dbname,
		files: map[string][]byte{}, keys: map[string][]byte{}}
	mustExec(t, dsn, `DROP TABLE IF EXISTS physical_probe`)
	mustExec(t, dsn, `CREATE TABLE physical_probe (id int PRIMARY KEY, at text)`)
	mustExec(t, dsn, `INSERT INTO physical_probe VALUES (1, 'full')`)

	full, res := r.dump(tunnel.BackupKindFull, "")
	if res.Kind != tunnel.BackupKindFull || res.Format != tunnel.BackupFormatPhysical || res.Compression != tunnel.CompressionZstd {
		t.Fatalf("full: %+v", res)
	}
	if _, err := os.Stat(strings.TrimSuffix(res.LocalPath, backupExt) + ".manifest"); err != nil {
		t.Fatalf("the full's manifest was not kept: %v", err)
	}
	mustExec(t, dsn, `INSERT INTO physical_probe VALUES (2, 'incremental')`)
	incr, res := r.dump(tunnel.BackupKindIncremental, full)
	if res.Kind != tunnel.BackupKindIncremental || res.Note != "" {
		t.Fatalf("incremental: kind %q note %q", res.Kind, res.Note)
	}
	if fi, _ := os.Stat(res.LocalPath); fi == nil || fi.Size() >= int64(len(r.files[full])) {
		t.Fatalf("the incremental is not smaller than the full")
	}
	mustExec(t, dsn, `INSERT INTO physical_probe VALUES (3, 'differential')`)
	diff, res := r.dump(tunnel.BackupKindDifferential, full)
	if res.Kind != tunnel.BackupKindDifferential {
		t.Fatalf("differential: %+v", res)
	}

	// Its base gone, an incremental becomes a full and says why.
	_, res = r.dump(tunnel.BackupKindIncremental, "0f0f0f0f-0f0f-4f0f-8f0f-999999999999")
	if res.Kind != tunnel.BackupKindFull || !strings.Contains(res.Note, "no longer on this server") {
		t.Fatalf("an incremental without its base: kind %q note %q", res.Kind, res.Note)
	}

	// Each moment restores as it was.
	for _, c := range []struct {
		name  string
		chain []string
		want  string
	}{
		{"full", []string{full}, "1"},
		{"incremental", []string{full, incr}, "1,2"},
		{"differential", []string{full, diff}, "1,2,3"},
	} {
		newName := fmt.Sprintf("%s_phys_%s_%d", dbname, c.name, time.Now().Unix()%100000)
		t.Cleanup(func() { mustExec(t, withDB(dsn, "postgres"), "DROP DATABASE IF EXISTS "+newName) })
		g := backupGrant(tunnel.BackupJobRestore, host, port, dbname)
		g.Backup.BackupID = c.chain[len(c.chain)-1]
		g.Backup.Parts = r.parts(c.chain...)
		g.Backup.Restore = &tunnel.GrantRestore{Mode: tunnel.RestoreNew, NewName: newName, Source: "local"}
		h := runJob(t, svc, pub, key, g, nil)
		if !h.answer.OK || !h.result.OK {
			t.Fatalf("restore %s: %s %s at %s", c.name, h.answer.Error, h.result.Error, h.result.Stage)
		}
		got := queryOne(t, withDB(dsn, newName), `SELECT string_agg(id::text, ',' ORDER BY id) FROM physical_probe`)
		if got != c.want {
			t.Fatalf("restored %s has rows %q, want %q", c.name, got, c.want)
		}
	}
	home, _ := os.UserHomeDir()
	if left, _ := os.ReadDir(home + "/argus-restore"); len(left) != 0 {
		t.Fatalf("a restore copy was left behind: %v", left)
	}

	// A test restore of the chain, with the incremental streamed down.
	g := backupGrant(tunnel.BackupJobTest, host, port, dbname)
	g.Backup.BackupID = incr
	g.Backup.Parts = r.parts(full, incr)
	g.Backup.Parts[1].Source = "stream"
	scratch := fmt.Sprintf("argus_test_%08x", time.Now().Unix()%0xffffffff)
	g.Backup.Test = &tunnel.GrantTest{Scratch: scratch, Source: "local"}
	_ = os.Remove(r.localPath(incr, dir))
	file := r.files[incr]
	h := runJob(t, svc, pub, key, g, func(h *backupHarness) {
		for i := 0; i < len(file); i += tunnel.BackupDataChunk {
			_ = tunnel.WriteFrame(h.stream, tunnel.FrameBackupData, file[i:min(i+tunnel.BackupDataChunk, len(file))])
		}
		_ = tunnel.WriteFrame(h.stream, tunnel.FrameBackupEnd, nil)
	})
	if !h.answer.OK || !h.result.OK || h.result.Test == nil {
		t.Fatalf("test restore: %s %s at %s %+v", h.answer.Error, h.result.Error, h.result.Stage, h.result.Test)
	}
	found := false
	for _, tb := range h.result.Test.Expected {
		found = found || tb == "public.physical_probe"
	}
	if !found || !h.result.Test.Dropped {
		t.Fatalf("test restore: expected %v, dropped %v", h.result.Test.Expected, h.result.Test.Dropped)
	}
}

func (r *physicalRun) localPath(id, dir string) string {
	return dir + "/db-x/" + id + backupExt
}

func TestPhysicalVerifyChecksEveryFileAgainstItsManifest(t *testing.T) {
	dsn, host, port, dbname := physicalTest(t)
	svc, pub, key := newBackupService(t, dsn, t.TempDir())
	r := &physicalRun{t: t, svc: svc, pub: pub, key: key, host: host, port: port, db: dbname,
		files: map[string][]byte{}, keys: map[string][]byte{}}
	full, _ := r.dump(tunnel.BackupKindFull, "")
	g := backupGrant(tunnel.BackupJobVerify, host, port, dbname)
	g.Backup.BackupID = full
	g.Backup.DataKey = base64.StdEncoding.EncodeToString(r.keys[full])
	g.Backup.SHA256 = tunnel.SHA256Hex(r.files[full])
	g.Backup.Verify = &tunnel.GrantVerify{Source: "local"}
	h := runJob(t, svc, pub, key, g, nil)
	if !h.answer.OK || !h.result.OK {
		t.Fatalf("verify: %s %s", h.answer.Error, h.result.Error)
	}
	v := h.result.Verify
	if v.Tool != "backup_manifest" {
		t.Fatalf("read with %q", v.Tool)
	}
	if s, _ := stepNamed(v.Steps, "Readable"); !s.OK || !strings.Contains(s.Detail, "match the size and checksum in its backup_manifest") {
		t.Fatalf("Readable: %+v", s)
	}
}
