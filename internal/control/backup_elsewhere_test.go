package control

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/gsoultan/argus/internal/storage"
	"github.com/gsoultan/argus/internal/tunnel"
)

// hostAgent plays the agents of several servers: a dump uploads body; a
// restore takes what is streamed to it and says where it ran.
type hostAgent struct {
	t    *testing.T
	pub  ed25519.PublicKey
	body []byte
	old  bool // an agent from before backups could be read from their server
	mu   sync.Mutex
	kept map[string][]byte // what each server's disk holds, by backup
	sent []byte
	runs []hostRun
}

type hostRun struct {
	host, job, source, name string
	noPrivileges            bool
	got                     []byte
}

func (f *hostAgent) open(_ context.Context, host string, hd tunnel.Header) (tunnel.Stream, tunnel.Answer, error) {
	g, err := (&tunnel.GrantVerifier{Host: host}).Verify(f.pub, hd.Grant)
	if err != nil || g.Backup == nil {
		f.t.Errorf("a grant the agent on %s would refuse: %v", host, err)
		return nil, tunnel.Answer{}, errors.New("refused")
	}
	if err := g.Backup.Validate(); err != nil {
		f.t.Errorf("a job the agent would refuse: %v", err)
		return nil, tunnel.Answer{}, err
	}
	if f.old && g.Backup.Job == tunnel.BackupJobRead {
		return nil, tunnel.Answer{}, errors.New(`the agent refused the job: unknown backup job "read"`)
	}
	ctrl, ag := net.Pipe()
	go func() {
		defer ag.Close()
		run := hostRun{host: host, job: g.Backup.Job, name: g.Backup.Name}
		res := tunnel.BackupResult{OK: true}
		switch g.Backup.Job {
		case tunnel.BackupJobDump:
			// Encrypted to the key the grant carries, as an agent does, so
			// a restore's data key opens it.
			pub, err := tunnel.DecodeBackupPublicKey(g.Backup.PublicKey)
			if err != nil {
				f.t.Errorf("the dump grant's key: %v", err)
				return
			}
			var enc bytes.Buffer
			dw, hdr, err := tunnel.NewDumpWriter(&enc, pub, tunnel.DumpHeader{BackupID: g.Backup.BackupID, DBName: g.Backup.Name})
			if err != nil {
				f.t.Error(err)
				return
			}
			_, _ = dw.Write(f.body)
			_ = dw.Close()
			sum := sha256.Sum256(enc.Bytes())
			res = tunnel.BackupResult{OK: true, Bytes: int64(enc.Len()), SHA256: hex.EncodeToString(sum[:]),
				WrappedKey: hdr.WrappedKey + "." + hdr.Ephemeral, KeyID: hdr.KeyID, Verified: true,
				Kind: tunnel.BackupKindFull, Format: tunnel.BackupFormatLogical}
			if g.Backup.Destination != tunnel.BackupDestControl {
				res.LocalPath = "/var/lib/argus/backups/x.argusdump"
				f.keep(host, g.Backup.BackupID, enc.Bytes())
			}
			if g.Backup.Destination != tunnel.BackupDestServer {
				f.mu.Lock()
				f.sent = append([]byte(nil), enc.Bytes()...)
				f.mu.Unlock()
				for p := enc.Bytes(); len(p) > 0; {
					n := min(len(p), tunnel.BackupDataChunk)
					if err := tunnel.WriteFrame(ag, tunnel.FrameBackupData, p[:n]); err != nil {
						return
					}
					p = p[n:]
				}
				_ = tunnel.WriteFrame(ag, tunnel.FrameBackupEnd, nil)
			}
		case tunnel.BackupJobRead:
			f.mu.Lock()
			p, ok := f.kept[host+"/"+g.Backup.BackupID]
			f.mu.Unlock()
			if !ok {
				res = tunnel.BackupResult{Error: "the backup's file is not on this server"}
				break
			}
			for len(p) > 0 {
				n := min(len(p), 10)
				if err := tunnel.WriteFrame(ag, tunnel.FrameBackupData, p[:n]); err != nil {
					return
				}
				p = p[n:]
			}
			_ = tunnel.WriteFrame(ag, tunnel.FrameBackupEnd, nil)
		case tunnel.BackupJobRestore:
			run.source, run.noPrivileges = g.Backup.Restore.Source, g.Backup.Restore.NoPrivileges
			run.name = g.Backup.Restore.NewName
			if run.source == "stream" {
				fr := tunnel.NewFrameReader(ag)
				for {
					typ, p, err := fr.Next()
					if err != nil || typ == tunnel.FrameBackupEnd {
						break
					}
					run.got = append(run.got, p...)
				}
			}
		}
		f.mu.Lock()
		f.runs = append(f.runs, run)
		f.mu.Unlock()
		_ = tunnel.WriteFrame(ag, tunnel.FrameBackupResult, tunnel.EncodeBackupMessage(res))
		_, _ = io.Copy(io.Discard, ag)
	}()
	return ctrl, tunnel.Answer{OK: true}, nil
}

// keep puts a file on host's disk; nil takes it away.
func (f *hostAgent) keep(host, id string, file []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.kept == nil {
		f.kept = map[string][]byte{}
	}
	if file == nil {
		delete(f.kept, host+"/"+id)
		return
	}
	f.kept[host+"/"+id] = bytes.Clone(file)
}

func (f *hostAgent) restores() []hostRun {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []hostRun
	for _, r := range f.runs {
		if r.job == tunnel.BackupJobRestore {
			out = append(out, r)
		}
	}
	return out
}

// tunnelUp marks a server's agent connected.
func tunnelUp(t *testing.T, s *Store, hostname string) {
	t.Helper()
	if _, err := s.pool.Exec(context.Background(), `UPDATE agent_credentials SET tunnel_seen_at = now() WHERE lower(hostname) = lower($1)`, hostname); err != nil {
		t.Fatal(err)
	}
}

func waitRestore(t *testing.T, s *Store, id string) DatabaseRestore {
	t.Helper()
	for range 200 {
		r, err := s.Restore(context.Background(), id)
		if err == nil && r.State != "running" && r.State != "pending" {
			return r
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("restore %s did not finish", id)
	return DatabaseRestore{}
}

// waitAuditOn is the newest audit event on target, once it is the action
// wanted. A restore's row says done before its audit event is written, so
// reading the chain as soon as waitRestore returned found "started" on a
// slow runner.
func waitAuditOn(t *testing.T, s *Store, target, action string) AuditEvent {
	t.Helper()
	e := lastAuditOn(t, s, target)
	for range 200 {
		if e.Action == action {
			break
		}
		time.Sleep(20 * time.Millisecond)
		e = lastAuditOn(t, s, target)
	}
	return e
}

// A backup restores into a new database on another
// server: the agent there gets the grant, the file is streamed to it even
// when its own server holds a copy (that disk is not this one), and the new
// database is added to Argus on the other server. It needs Owner on a
// database there. One kept only on its own server is read from the agent
// there, and is refused while that agent is away.
func TestRestoreOntoAnotherServer(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	dir, err := storage.NewDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a.SetStorage(nil)
	a.SetRecordingDir(dir)
	pub, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	agent := &hostAgent{t: t, pub: pub, body: []byte("the encrypted archive of ledger")}
	a.openAgent = agent.open

	srcAsset, _ := enrolledAsset(t, s, h)
	dstAsset, _ := enrolledAsset(t, s, h)
	src, err := s.CreateDatabase(ctx, Database{AssetID: srcAsset.ID, Engine: "postgres", Host: "/var/run/postgresql", Port: 5432, Name: "ledger"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := s.CreateDatabase(ctx, Database{AssetID: dstAsset.ID, Engine: "postgres", Host: "/var/run/postgresql", Port: 5433,
		Name: "app", AdminUser: "pgadmin"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	tunnelUp(t, s, srcAsset.Hostname)
	tunnelUp(t, s, dstAsset.Hostname)
	src, _ = s.Database(ctx, src.ID)

	both, err := a.RunBackupPlan(ctx, src, admin, "", tunnel.BackupDestBoth, BackupPlan{})
	if err != nil || both.State != "done" || !both.OnServer || !both.OnControl {
		t.Fatalf("backup: %v %+v", err, both)
	}
	onlyThere, err := a.RunBackupPlan(ctx, src, admin, "", tunnel.BackupDestServer, BackupPlan{})
	if err != nil || onlyThere.State != "done" {
		t.Fatalf("server backup: %v %+v", err, onlyThere)
	}

	ana, _ := newAccount(t, s, "operator")
	a.UserTokens["ana"] = ana
	assign := func(db Database) {
		if w := do(t, h, http.MethodPut, "/api/v1/databases/"+db.ID+"/assignments", "admin-token",
			fmt.Sprintf(`{"userEmail":%q,"level":"owner"}`, ana)); w.Code >= 300 {
			t.Fatalf("assign: %d %s", w.Code, w.Body)
		}
	}
	assign(src)
	base := "/api/v1/databases/" + src.ID
	restore := func(b DatabaseBackup, body string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodPost, base+"/backups/"+b.ID+"/restore", "ana", body)
	}
	onto := fmt.Sprintf(`{"mode":"new","newName":"ledger_copy","targetDatabaseId":%q}`, dst.ID)

	// Owner here is not Owner there.
	if w := restore(both, onto); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), dstAsset.Hostname) {
		t.Fatalf("without access there: %d %s", w.Code, w.Body)
	}
	w := do(t, h, http.MethodGet, base+"/restore-targets", "ana", "")
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), dst.ID) {
		t.Fatalf("targets without access: %d %s", w.Code, w.Body)
	}
	assign(dst)
	w = do(t, h, http.MethodGet, base+"/restore-targets", "ana", "")
	var targets []RestoreTarget
	_ = json.Unmarshal(w.Body.Bytes(), &targets)
	if w.Code != http.StatusOK || len(targets) != 1 || targets[0].DatabaseID != dst.ID || targets[0].Hostname != dstAsset.Hostname {
		t.Fatalf("targets: %d %s", w.Code, w.Body)
	}

	// Kept only on its own server, whose agent is away.
	if _, err := s.pool.Exec(ctx, `UPDATE agent_credentials SET tunnel_seen_at = NULL WHERE lower(hostname) = lower($1)`, srcAsset.Hostname); err != nil {
		t.Fatal(err)
	}
	if w := restore(onlyThere, onto); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "kept only on") {
		t.Fatalf("a server-only backup elsewhere: %d %s", w.Code, w.Body)
	}
	tunnelUp(t, s, srcAsset.Hostname)
	// Onto another server is a new database, never a replace.
	if w := restore(both, fmt.Sprintf(`{"mode":"replace","confirm":"ledger","reason":"long enough reason","targetDatabaseId":%q}`, dst.ID)); w.Code != http.StatusBadRequest {
		t.Fatalf("replace elsewhere: %d %s", w.Code, w.Body)
	}

	w = restore(both, onto)
	var row DatabaseRestore
	_ = json.Unmarshal(w.Body.Bytes(), &row)
	if w.Code != http.StatusAccepted {
		t.Fatalf("restore: %d %s", w.Code, w.Body)
	}
	done := waitRestore(t, s, row.ID)
	if done.State != "done" || done.TargetDatabaseID == nil || *done.TargetDatabaseID != dst.ID ||
		done.TargetHostname != dstAsset.Hostname || done.Hostname != srcAsset.Hostname || done.CreatedDatabaseID == nil {
		t.Fatalf("restore row: %+v", done)
	}
	runs := agent.restores()
	if len(runs) != 1 || runs[0].host != dst.agent() || runs[0].source != "stream" || !runs[0].noPrivileges || runs[0].name != "ledger_copy" ||
		!bytes.Equal(runs[0].got, agent.sent) {
		t.Fatalf("what the agents were asked: %+v", runs)
	}
	made, err := s.Database(ctx, *done.CreatedDatabaseID)
	if err != nil || made.AssetID != dstAsset.ID || made.Port != 5433 || made.AdminUser != "pgadmin" || made.Name != "ledger_copy" {
		t.Fatalf("the new database: %+v %v", made, err)
	}
	if e := waitAuditOn(t, s, dstAsset.Hostname, "db.restore_finished"); e.Action != "db.restore_finished" ||
		!strings.Contains(e.Detail, "into a new database ledger_copy on "+dstAsset.Hostname) {
		t.Fatalf("audit: %+v", e)
	}

	// Onto its own server, as before: the copy on the server is read there.
	w = restore(both, `{"mode":"new","newName":"ledger_here"}`)
	_ = json.Unmarshal(w.Body.Bytes(), &row)
	if w.Code != http.StatusAccepted || waitRestore(t, s, row.ID).State != "done" {
		t.Fatalf("restore here: %d %s", w.Code, w.Body)
	}
	if runs := agent.restores(); len(runs) != 2 || runs[1].host != src.agent() || runs[1].source != "local" || runs[1].noPrivileges {
		t.Fatalf("the restore at home: %+v", runs)
	}

	// Kept only on its own server: read from the agent there.
	w = restore(onlyThere, strings.Replace(onto, "ledger_copy", "ledger_direct", 1))
	_ = json.Unmarshal(w.Body.Bytes(), &row)
	if w.Code != http.StatusAccepted {
		t.Fatalf("restore from its server: %d %s", w.Code, w.Body)
	}
	if done := waitRestore(t, s, row.ID); done.State != "done" {
		t.Fatalf("restore from its server: %+v", done)
	}
	if runs := agent.restores(); len(runs) != 3 || runs[2].host != dst.agent() || runs[2].source != "stream" ||
		!bytes.Equal(runs[2].got, agent.kept[src.agent()+"/"+onlyThere.ID]) {
		t.Fatalf("the restore from its server: %+v", runs)
	}
}

// A backup kept only on its own server could not be downloaded at all. The
// agent there sends it, whole and unchanged; a file that is gone, an agent
// too old to send it or one that is away says so, and a file that is not
// the one the backup wrote never ends as a finished download.
func TestDownloadFromItsServer(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	pub, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	agent := &hostAgent{t: t, pub: pub, body: bytes.Repeat([]byte("the archive of ledger "), 50)}
	a.openAgent = agent.open
	asset, _ := enrolledAsset(t, s, h)
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: "postgres", Host: "/var/run/postgresql", Port: 5432, Name: "ledger"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	tunnelUp(t, s, asset.Hostname)
	db, _ = s.Database(ctx, db.ID)
	b, err := a.RunBackupPlan(ctx, db, admin, "", tunnel.BackupDestServer, BackupPlan{})
	if err != nil || b.State != "done" || b.OnControl {
		t.Fatalf("backup: %v %+v", err, b)
	}
	file := agent.kept[db.agent()+"/"+b.ID]
	url := "/api/v1/databases/" + db.ID + "/backups/" + b.ID + "/download"
	get := func(q string) *httptest.ResponseRecorder { return do(t, h, http.MethodGet, url+q, "admin-token", "") }

	if w := get("?check=1"); w.Code != http.StatusOK {
		t.Fatalf("check: %d %s", w.Code, w.Body)
	}
	if w := get(""); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), file) ||
		w.Header().Get("Content-Length") != fmt.Sprint(len(file)) {
		t.Fatalf("encrypted: %d, %d bytes of %d", w.Code, w.Body.Len(), len(file))
	}
	if w := get("?plain=1"); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), agent.body) {
		t.Fatalf("plain: %d %s", w.Code, w.Body)
	}
	if e := lastAuditOn(t, s, asset.Hostname); e.Action != "db.backup_downloaded" || !strings.Contains(e.Detail, "decrypted") {
		t.Fatalf("audit: %+v", e)
	}

	// Another file in its place: sent, but cut off rather than completed.
	bad := bytes.Clone(file)
	bad[len(bad)-1] ^= 1
	agent.keep(db.agent(), b.ID, bad)
	for _, q := range []string{"", "?plain=1"} {
		func() {
			defer func() {
				if v := recover(); v != http.ErrAbortHandler {
					t.Errorf("an altered file (%q) ended as %v, not cut off", q, v)
				}
			}()
			get(q)
		}()
	}

	refused := func(what, want string) {
		t.Helper()
		for _, q := range []string{"?check=1", "", "?plain=1"} {
			if w := get(q); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), want) {
				t.Errorf("%s (%q): %d %s", what, q, w.Code, w.Body)
			}
		}
	}
	agent.keep(db.agent(), b.ID, nil)
	refused("the file is gone", "not on this server")
	agent.old = true
	refused("an old agent", "update the agent")

	// Owner is not enough, as for any download.
	ana, _ := newAccount(t, s, "operator")
	a.UserTokens["ana"] = ana
	if w := do(t, h, http.MethodPut, "/api/v1/databases/"+db.ID+"/assignments", "admin-token",
		fmt.Sprintf(`{"userEmail":%q,"level":"owner"}`, ana)); w.Code >= 300 {
		t.Fatalf("assign: %d %s", w.Code, w.Body)
	}
	if w := do(t, h, http.MethodGet, url+"?check=1", "ana", ""); w.Code != http.StatusForbidden {
		t.Fatalf("an owner's download: %d %s", w.Code, w.Body)
	}
}

// uploadBody is a request carrying a file to the upload route.
func uploadReq(t *testing.T, h http.Handler, dbID, bearer, name string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/databases/"+dbID+"/backups/upload?name="+url.QueryEscape(name)+"&reason=moving+off+the+old+host",
		bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+bearer)
	r.Header.Set("Content-Type", "application/octet-stream")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// A pg_dump custom archive an admin uploads becomes a backup of the
// database, encrypted to the organization's key like an agent's, and comes
// back out byte for byte as a download for pg_restore. Plain SQL, tar
// archives and an operator's upload are refused; it is never test-restored
// and does not count as the database's last backup.
func TestUploadedPgDumpBecomesABackup(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	dir, err := storage.NewDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a.SetStorage(nil)
	a.SetRecordingDir(dir)
	_, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	asset, _ := enrolledAsset(t, s, h)
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: "postgres", Host: "/var/run/postgresql", Port: 5432, Name: "ledger"}, admin)
	if err != nil {
		t.Fatal(err)
	}

	head, _ := hex.DecodeString(pgDump16Head)
	body := make([]byte, 3<<20+17)
	_, _ = rand.Read(body)
	copy(body, head)

	// An operator, even a DBA of the database, may not: a restore runs the
	// file as the server's admin account.
	op, _ := newAccount(t, s, "operator")
	a.UserTokens["op"] = op
	if w := do(t, h, http.MethodPut, "/api/v1/databases/"+db.ID+"/assignments", "admin-token",
		fmt.Sprintf(`{"userEmail":%q,"level":"dba"}`, op)); w.Code >= 300 {
		t.Fatalf("assign: %d %s", w.Code, w.Body)
	}
	if w := uploadReq(t, h, db.ID, "op", "ledger.dump", body); w.Code != http.StatusForbidden {
		t.Fatalf("an operator's upload: %d %s", w.Code, w.Body)
	}
	for name, file := range map[string][]byte{
		"plain SQL": []byte("--\n-- PostgreSQL database dump\n--\nSET statement_timeout = 0;\n"),
		"tar":       append(make([]byte, 257), []byte("ustar\x0000")...),
	} {
		if w := uploadReq(t, h, db.ID, "admin-token", "x", file); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "pg_dump -Fc") {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
	}

	// An upload that breaks off is not kept, in the list or on disk.
	broken := httptest.NewRequest(http.MethodPost, "/api/v1/databases/"+db.ID+"/backups/upload?name=x.dump",
		io.MultiReader(bytes.NewReader(body[:2<<20]), iotest.ErrReader(io.ErrUnexpectedEOF)))
	broken.Header.Set("Authorization", "Bearer admin-token")
	bw := httptest.NewRecorder()
	h.ServeHTTP(bw, broken)
	if list, _ := s.Backups(ctx, db.ID, 10); bw.Code != http.StatusUnprocessableEntity || len(list) != 0 {
		t.Fatalf("a broken upload: %d %s, %d kept", bw.Code, bw.Body, len(list))
	}
	// A backup running does not stop an upload, nor the reverse.
	if _, err := s.StartBackup(ctx, db.ID, admin, "", tunnel.BackupDestServer); err != nil {
		t.Fatal(err)
	}

	w := uploadReq(t, h, db.ID, "admin-token", `C:\dumps\ledger 2026.dump`, body)
	var b DatabaseBackup
	_ = json.Unmarshal(w.Body.Bytes(), &b)
	if w.Code != http.StatusCreated || b.State != "done" || !b.OnControl || b.OnServer ||
		b.UploadedName != "ledger 2026.dump" || b.Format != tunnel.BackupFormatLogical || b.Kind != tunnel.BackupKindFull ||
		!strings.Contains(b.Note, "pg_dump 16.16 of agenttest on Postgres 16.16") || b.Reason != "moving off the old host" {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}
	if e := lastAuditOn(t, s, asset.Hostname); e.Action != "db.backup_uploaded" || !strings.Contains(e.Detail, "ledger 2026.dump") {
		t.Fatalf("audit: %+v", e)
	}

	// The file kept is ciphertext; the download for pg_restore is the
	// archive that was uploaded.
	enc := do(t, h, http.MethodGet, "/api/v1/databases/"+db.ID+"/backups/"+b.ID+"/download", "admin-token", "")
	if enc.Code != http.StatusOK || !bytes.HasPrefix(enc.Body.Bytes(), []byte("ARGUSDUMP1")) || bytes.Contains(enc.Body.Bytes(), body[1000:1100]) {
		t.Fatalf("encrypted download: %d %d bytes", enc.Code, enc.Body.Len())
	}
	plain := do(t, h, http.MethodGet, "/api/v1/databases/"+db.ID+"/backups/"+b.ID+"/download?plain=1", "admin-token", "")
	if plain.Code != http.StatusOK || !bytes.Equal(plain.Body.Bytes(), body) ||
		!strings.Contains(plain.Header().Get("Content-Disposition"), `filename="ledger 2026.dump"`) {
		t.Fatalf("plain download: %d %d bytes, %s", plain.Code, plain.Body.Len(), plain.Header().Get("Content-Disposition"))
	}
	if e := lastAuditOn(t, s, asset.Hostname); e.Action != "db.backup_downloaded" || !strings.Contains(e.Detail, "decrypted") {
		t.Fatalf("download audit: %+v", e)
	}

	// Not tested against the database's history, not its last backup.
	tunnelUp(t, s, asset.Hostname)
	if w := do(t, h, http.MethodPost, "/api/v1/databases/"+db.ID+"/backups/"+b.ID+"/test", "admin-token", ""); w.Code != http.StatusConflict {
		t.Fatalf("test restore of an upload: %d %s", w.Code, w.Body)
	}
	if _, err := s.UntestedBackup(ctx, db.ID); !errors.Is(err, ErrBackupNotFound) {
		t.Fatalf("the schedule would test the upload: %v", err)
	}
	if due, err := s.RetentionCandidates(ctx, db.ID, 0, 0); err != nil || len(due) != 0 {
		t.Fatalf("retention would delete the upload: %v %v", due, err)
	}
	if last, _ := s.LastBackups(ctx); last[db.ID].ID == b.ID {
		t.Fatal("the upload counts as the database's last backup")
	}
}
