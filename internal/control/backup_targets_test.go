package control

/*
Backup destinations against a real SMB share and S3 bucket.

	ARGUS_TEST_DATABASE_URL=postgres://... \
	ARGUS_TEST_SMB=smb://user:password@host:port/share/folder \
	ARGUS_TEST_S3=http://key:secret@host:port/bucket \
	go test -race -run BackupTarget ./internal/control/

Each destination is skipped when its variable is unset.
*/

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// dumpAgent plays the agent for dump and prune jobs: a dump streams body up
// and reports its hash, as the real agent does for a copy off the server.
type dumpAgent struct {
	t    *testing.T
	pub  ed25519.PublicKey
	body []byte
	// lie reports another file's hash.
	lie  bool
	mu   sync.Mutex
	jobs []string
}

func (f *dumpAgent) open(_ context.Context, host string, hd tunnel.Header) (tunnel.Stream, tunnel.Answer, error) {
	g, err := (&tunnel.GrantVerifier{Host: host}).Verify(f.pub, hd.Grant)
	if err != nil || g.Backup == nil {
		f.t.Errorf("a grant the agent would refuse: %v", err)
		return nil, tunnel.Answer{}, err
	}
	if err := g.Backup.Validate(); err != nil {
		f.t.Errorf("a job the agent would refuse: %v", err)
		return nil, tunnel.Answer{}, err
	}
	f.mu.Lock()
	f.jobs = append(f.jobs, g.Backup.Job+":"+g.Backup.Destination)
	f.mu.Unlock()
	ctrl, ag := net.Pipe()
	go func() {
		defer ag.Close()
		res := tunnel.BackupResult{OK: true}
		if g.Backup.Job == tunnel.BackupJobDump {
			for p := f.body; len(p) > 0; {
				n := min(len(p), tunnel.BackupDataChunk)
				if err := tunnel.WriteFrame(ag, tunnel.FrameBackupData, p[:n]); err != nil {
					return
				}
				p = p[n:]
			}
			_ = tunnel.WriteFrame(ag, tunnel.FrameBackupEnd, nil)
			sum := sha256.Sum256(f.body)
			if f.lie {
				sum[0] ^= 1
			}
			res = tunnel.BackupResult{OK: true, Bytes: int64(len(f.body)), SHA256: hex.EncodeToString(sum[:]),
				WrappedKey: "wrapped", KeyID: "k1", Verified: true, Kind: tunnel.BackupKindFull, Format: tunnel.BackupFormatLogical}
		}
		_ = tunnel.WriteFrame(ag, tunnel.FrameBackupResult, tunnel.EncodeBackupMessage(res))
		_, _ = io.Copy(io.Discard, ag)
	}()
	return ctrl, tunnel.Answer{OK: true}, nil
}

// targetForm is the console's form for the destination an env variable
// names, with the secret typed in.
func targetForm(t *testing.T, env, name string) (TargetInput, bool) {
	t.Helper()
	raw := os.Getenv(env)
	if raw == "" {
		return TargetInput{}, false
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := u.User.Password()
	in := TargetInput{Name: name, AccessKey: u.User.Username(), Secret: &pw}
	if u.Scheme == "smb" {
		port, _ := strconv.Atoi(u.Port())
		share, folder, _ := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
		in.Kind, in.Endpoint, in.Port, in.Bucket, in.Folder = TargetSMB, u.Hostname(), port, share, folder
		return in, true
	}
	in.Kind, in.Provider, in.Endpoint, in.Bucket, in.UseSSL = TargetS3, "minio", u.Host, strings.Trim(u.Path, "/"), u.Scheme == "https"
	in.Folder = "argus-test/" + unique("f")
	return in, true
}

func formJSON(in TargetInput) string {
	b, _ := json.Marshal(in)
	return string(b)
}

func TestBackupTargetsKeepBackupsAndTheirSecrets(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	pub, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	body := make([]byte, 3*tunnel.BackupDataChunk+4321)
	_, _ = rand.Read(body)
	agent := &dumpAgent{t: t, pub: pub, body: body}
	a.openAgent = agent.open

	asset, _ := enrolledAsset(t, s, h)
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: "postgres", Host: "/var/run/postgresql",
		Port: 5432, Name: "orders"}, admin)
	if err != nil {
		t.Fatal(err)
	}

	ran := 0
	for _, env := range []string{"ARGUS_TEST_SMB", "ARGUS_TEST_S3"} {
		in, ok := targetForm(t, env, unique("nas"))
		if !ok {
			continue
		}
		ran++
		t.Run(in.Kind, func(t *testing.T) {
			secret := *in.Secret

			// A wrong secret is refused before anything is saved: a
			// destination that cannot be written to would fail every
			// backup sent there.
			wrong := in
			bad := secret + "-wrong"
			wrong.Secret = &bad
			if w := do(t, h, http.MethodPost, "/api/v1/backup-targets", "admin-token", formJSON(wrong)); w.Code != http.StatusBadRequest ||
				!strings.Contains(w.Body.String(), "not saved") {
				t.Fatalf("a wrong secret: %d %s", w.Code, w.Body)
			}

			w := do(t, h, http.MethodPost, "/api/v1/backup-targets", "admin-token", formJSON(in))
			if w.Code != http.StatusOK {
				t.Fatalf("add: %d %s", w.Code, w.Body)
			}
			var tg BackupTarget
			_ = json.Unmarshal(w.Body.Bytes(), &tg)
			if !tg.SecretSet || tg.CheckedAt == nil || strings.Contains(w.Body.String(), secret) {
				t.Fatalf("the answer: %s", w.Body)
			}
			// The secret is sealed in the database and never in a list.
			var sealed []byte
			if err := s.pool.QueryRow(ctx, `SELECT secret_sealed FROM backup_targets WHERE id = $1::uuid`, tg.ID).Scan(&sealed); err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(sealed, []byte(secret)) {
				t.Fatal("the secret is stored as typed")
			}
			if w := do(t, h, http.MethodGet, "/api/v1/backup-targets", "admin-token", ""); w.Code != http.StatusOK ||
				strings.Contains(w.Body.String(), secret) || !strings.Contains(w.Body.String(), tg.ID) {
				t.Fatalf("list: %d %s", w.Code, w.Body)
			}
			// Another name for the same place keeps the saved secret.
			rename := in
			rename.Name, rename.Secret = tg.Name+" renamed", nil
			if w := do(t, h, http.MethodPut, "/api/v1/backup-targets/"+tg.ID, "admin-token", formJSON(rename)); w.Code != http.StatusOK {
				t.Fatalf("rename keeping the secret: %d %s", w.Code, w.Body)
			}

			// A backup goes to the destination, and is read back from it.
			b, err := a.RunBackupPlan(ctx, db, admin, "test", tunnel.BackupDestControl, BackupPlan{Target: tg.ID})
			if err != nil || b.State != "done" || b.TargetID != tg.ID || !b.OnControl {
				t.Fatalf("backup: %+v %v", b, err)
			}
			dl := do(t, h, http.MethodGet, "/api/v1/databases/"+db.ID+"/backups/"+b.ID+"/download", "admin-token", "")
			if dl.Code != http.StatusOK || !bytes.Equal(dl.Body.Bytes(), body) {
				t.Fatalf("download: %d, %d bytes of %d", dl.Code, dl.Body.Len(), len(body))
			}
			// What a restore sends down is the same file.
			got := readStreamDown(t, a, b)
			if !bytes.Equal(got, body) {
				t.Fatalf("streamed down %d bytes of %d, or other bytes", len(got), len(body))
			}

			// A verify with the agent away hashes the copy there.
			off := db
			off.TunnelConnected = false
			stored, _ := s.Backup(ctx, b.ID)
			v, err := a.RunBackupVerify(ctx, off, stored, admin)
			if err != nil || v.State != "warned" || len(v.Report.Steps) != 2 || !v.Report.Steps[0].OK ||
				!strings.HasPrefix(v.Report.Steps[0].Name, "Copy in ") {
				t.Fatalf("verify of the copy there: %+v %v", v, err)
			}
			// The copy there replaced by other bytes: the verify fails and
			// says so, and admins hear of it.
			files, done, err := a.backupFilesFor(ctx, tg.ID)
			if err != nil {
				t.Fatal(err)
			}
			other := filepath.Join(t.TempDir(), "other")
			if err := os.WriteFile(other, append(bytes.Clone(body[:len(body)-1]), body[len(body)-1]^1), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := files.PutKey(ctx, other, stored.StorageKey()); err != nil {
				t.Fatal(err)
			}
			done()
			v, err = a.RunBackupVerify(ctx, off, stored, admin)
			if err == nil || v.State != "failed" || !strings.Contains(v.Error, "altered") {
				t.Fatalf("verify of a changed copy: %+v %v", v, err)
			}
			if !auditHas(t, s, "db.backup_verify_failed") || !auditHas(t, s, "db.backup_verify_partial") {
				t.Fatal("the verifies are not in the audit log")
			}

			// With a backup in it, it cannot move, and cannot go.
			moved := in
			moved.Folder += "-elsewhere"
			if w := do(t, h, http.MethodPut, "/api/v1/backup-targets/"+tg.ID, "admin-token", formJSON(moved)); w.Code != http.StatusBadRequest ||
				!strings.Contains(w.Body.String(), "cannot move") {
				t.Fatalf("moving a destination with backups in it: %d %s", w.Code, w.Body)
			}
			if w := do(t, h, http.MethodDelete, "/api/v1/backup-targets/"+tg.ID, "admin-token", ""); w.Code != http.StatusBadRequest {
				t.Fatalf("deleting a destination with backups in it: %d %s", w.Code, w.Body)
			}

			// Deleting the backup removes the file there.
			if err := a.deleteBackup(ctx, db, b, admin, "test"); err != nil {
				t.Fatalf("delete backup: %v", err)
			}
			files, done, err = a.backupFilesFor(ctx, tg.ID)
			if err != nil {
				t.Fatal(err)
			}
			if rc, err := files.Get(ctx, b.StorageKey()); err == nil {
				n, rerr := io.Copy(io.Discard, rc)
				_ = rc.Close()
				if rerr == nil {
					t.Fatalf("the deleted backup's file is still there: %d bytes", n)
				}
			}
			done()
			if w := do(t, h, http.MethodDelete, "/api/v1/backup-targets/"+tg.ID, "admin-token", ""); w.Code != http.StatusNoContent {
				t.Fatalf("delete an empty destination: %d %s", w.Code, w.Body)
			}
		})
	}
	if ran == 0 {
		t.Skip("neither ARGUS_TEST_SMB nor ARGUS_TEST_S3 is set")
	}
}

// readStreamDown is what the agent reads for a restore of b.
func readStreamDown(t *testing.T, a *API, b DatabaseBackup) []byte {
	t.Helper()
	ctrl, ag := net.Pipe()
	errc := make(chan error, 1)
	go func() {
		var mu sync.Mutex
		errc <- a.streamDown(t.Context(), ctrl, &mu, b, func(int64) {})
		_ = ctrl.Close()
	}()
	var out []byte
	fr := tunnel.NewFrameReader(ag)
	for {
		typ, p, err := fr.Next()
		if err != nil || typ == tunnel.FrameBackupEnd {
			break
		}
		out = append(out, p...)
	}
	_ = ag.Close()
	if err := <-errc; err != nil {
		t.Fatalf("stream down: %v", err)
	}
	return out
}

// A destination whose secret can no longer be opened fails the backup at
// the start, with a row that says why, rather than after the dump: the
// agent is never asked to dump.
func TestBackupToAnUnreadableTargetFailsAtTheStart(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	pub, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	agent := &dumpAgent{t: t, pub: pub, body: []byte("x")}
	a.openAgent = agent.open
	asset, _ := enrolledAsset(t, s, h)
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: "postgres", Host: "/var/run/postgresql",
		Port: 5432, Name: "orders"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	tg, err := s.SaveBackupTarget(ctx, BackupTarget{Name: unique("gone"), Kind: TargetSMB, Provider: "smb",
		Endpoint: "nas.invalid", Port: 445, Bucket: "backups", AccessKey: "u", sealed: []byte("not sealed by this key")}, admin)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := a.RunBackupPlan(ctx, db, admin, "", tunnel.BackupDestBoth, BackupPlan{Target: tg.ID})
	if b.State != "failed" || b.Stage != "start" || !strings.Contains(b.Error, tg.Name) {
		t.Fatalf("backup: %+v", b)
	}
	if len(agent.jobs) != 0 {
		t.Fatalf("the agent was asked to dump: %v", agent.jobs)
	}

	// A schedule that sends there keeps it from being deleted.
	sched := DefaultBackupSchedule(db.ID)
	sched.Destination, sched.TargetID = tunnel.BackupDestControl, tg.ID
	if _, err := s.SetBackupSchedule(ctx, sched, admin); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteBackupTarget(ctx, tg.ID); err == nil || !strings.Contains(err.Error(), "schedule") {
		t.Fatalf("deleting a destination a schedule uses: %v", err)
	}
	sched.TargetID = ""
	if _, err := s.SetBackupSchedule(ctx, sched, admin); err != nil {
		t.Fatal(err)
	}
	// The failed backup's row does not hold it: it has no file there.
	if _, err := s.DeleteBackupTarget(ctx, tg.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
}

// Only an admin or owner manages destinations; anyone signed in may list
// them, because anyone who can back up a database picks one.
func TestBackupTargetsAreForAdmins(t *testing.T) {
	a, s, h, _ := enrollAPI(t)
	op, _ := newAccount(t, s, "operator")
	a.UserTokens["op-token"] = op
	pw := "x"
	form := formJSON(TargetInput{Name: "nas", Kind: TargetSMB, Endpoint: "nas.local", Bucket: "b", AccessKey: "u", Secret: &pw})
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/backup-targets", form},
		{http.MethodPost, "/api/v1/backup-targets/test", form},
		{http.MethodPut, "/api/v1/backup-targets/00000000-0000-0000-0000-000000000000", form},
		{http.MethodDelete, "/api/v1/backup-targets/00000000-0000-0000-0000-000000000000", ""},
	} {
		if w := do(t, h, c.method, c.path, "op-token", c.body); w.Code != http.StatusForbidden {
			t.Errorf("%s %s as an operator: %d %s", c.method, c.path, w.Code, w.Body)
		}
	}
	if w := do(t, h, http.MethodGet, "/api/v1/backup-targets", "op-token", ""); w.Code != http.StatusOK {
		t.Errorf("list as an operator: %d %s", w.Code, w.Body)
	}
	if w := do(t, h, http.MethodGet, "/api/v1/backup-targets", "", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("list signed out: %d", w.Code)
	}
}

func TestTargetFromRefusesWhatCannotBeADestination(t *testing.T) {
	a := &API{}
	pw := "secret"
	for _, c := range []struct {
		in   TargetInput
		want string
	}{
		{TargetInput{Kind: TargetS3, Endpoint: "s3.amazonaws.com", Bucket: "b-1", AccessKey: "k", Secret: &pw}, "name"},
		{TargetInput{Name: "x", Kind: "ftp"}, "S3-compatible bucket"},
		{TargetInput{Name: "x", Kind: TargetS3, Endpoint: "https://s3.amazonaws.com", Bucket: "bkt", AccessKey: "k", Secret: &pw}, "no https://"},
		{TargetInput{Name: "x", Kind: TargetS3, Endpoint: "s3.amazonaws.com", Bucket: "Has_Caps", AccessKey: "k", Secret: &pw}, "not a bucket name"},
		{TargetInput{Name: "x", Kind: TargetS3, Endpoint: "s3.amazonaws.com", Bucket: "bkt", Secret: &pw}, "access key"},
		{TargetInput{Name: "x", Kind: TargetS3, Endpoint: "s3.amazonaws.com", Bucket: "bkt", AccessKey: "k"}, "secret access key"},
		{TargetInput{Name: "x", Kind: TargetS3, Provider: "dropbox", Endpoint: "s3.amazonaws.com", Bucket: "bkt", AccessKey: "k", Secret: &pw}, "unknown S3 provider"},
		{TargetInput{Name: "x", Kind: TargetS3, Endpoint: "s3.amazonaws.com", Bucket: "bkt", Folder: "../up", AccessKey: "k", Secret: &pw}, "cannot go up"},
		{TargetInput{Name: "x", Kind: TargetSMB, Endpoint: `\\nas`, Bucket: "b", AccessKey: "u", Secret: &pw}, `without \\`},
		{TargetInput{Name: "x", Kind: TargetSMB, Endpoint: "nas:445", Bucket: "b", AccessKey: "u", Secret: &pw}, "without"},
		{TargetInput{Name: "x", Kind: TargetSMB, Endpoint: "nas", Bucket: "b/c", AccessKey: "u", Secret: &pw}, "share's name alone"},
		{TargetInput{Name: "x", Kind: TargetSMB, Endpoint: "nas", Bucket: "b", Secret: &pw}, "account"},
		{TargetInput{Name: "x", Kind: TargetSMB, Endpoint: "nas", Bucket: "b", AccessKey: "u"}, "password"},
	} {
		_, _, err := a.targetFrom(context.Background(), c.in, nil)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.in, err, c.want)
		}
	}
	// A secret left blank is never carried to another place.
	cur := BackupTarget{Kind: TargetSMB, Endpoint: "nas", Port: 445, Bucket: "b", AccessKey: "u", sealed: []byte("x")}
	_, _, err := a.targetFrom(context.Background(), TargetInput{Name: "x", Kind: TargetSMB, Endpoint: "other-nas",
		Bucket: "b", AccessKey: "u"}, &cur)
	if err == nil || !strings.Contains(err.Error(), "password") {
		t.Fatalf("a blank password for another server: %v", err)
	}
	got, _, err := a.targetFrom(context.Background(), TargetInput{Name: " NAS ", Kind: TargetSMB, Endpoint: "nas.local",
		Bucket: "backups", Folder: `\argus\pg\`, AccessKey: "u", Secret: &pw}, nil)
	if err != nil || got.Folder != "argus/pg" || got.Port != 445 || got.Name != "NAS" || got.Where() != `\\nas.local\backups\argus\pg` {
		t.Fatalf("%+v %v", got, err)
	}
}
