package control

/*
Backups sent straight from the database's server to a bucket: the real agent
service on one end of a stream, this control plane on the other, and a real
S3-compatible server (ARGUS_TEST_S3, see backup_targets_test.go) between.
Only pg_dump is played.
*/

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/md5" //nolint:gosec // what S3 checks a part by
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gsoultan/argus/internal/agent"
	"github.com/gsoultan/argus/internal/tunnel"
)

// shippingAgent is the agent's own backup service, with pg_dump played by
// body. up counts the archive's bytes that came up the tunnel.
type shippingAgent struct {
	pub ed25519.PublicKey
	run agent.TunnelService
	up  atomic.Int64
	// down counts the archive's bytes sent down it.
	down atomic.Int64
	// seen, when set, sees each frame either end sends, and can change it or
	// cut the connection by returning false.
	seen func(up bool, frame []byte) ([]byte, bool)
	dir  string
	// dumping, when set, is called in the middle of a dump.
	dumping func() error
	// last is the newest stream's end here.
	last atomic.Pointer[net.Conn]
	// jobs are the ones the agent is still at.
	jobs sync.WaitGroup
}

func newShippingAgent(t *testing.T, pub ed25519.PublicKey, host string, body []byte) *shippingAgent {
	dir := t.TempDir()
	f := &shippingAgent{pub: pub, dir: dir}
	f.run = agent.Backup(agent.BackupConfig{
		Verifier: &tunnel.GrantVerifier{Host: host}, Dir: dir,
		Tool: func(_ context.Context, req agent.PGBackupRequest, stdin io.Reader, stdout, _ io.Writer) error {
			switch req.Op {
			case "dump":
				if f.dumping != nil {
					if err := f.dumping(); err != nil {
						return err
					}
				}
				_, err := stdout.Write(body)
				return err
			case "toc":
				_, _ = io.Copy(io.Discard, stdin)
				_, err := io.WriteString(stdout, "; Archive created at now\n")
				return err
			}
			return nil
		}})
	return f
}

// countUp counts the 'd' frames' bytes one end writes.
type countUp struct {
	net.Conn
	mu sync.Mutex
	n  *atomic.Int64
	// see is shippingAgent.seen for this end.
	see func(frame []byte) ([]byte, bool)
}

func (c *countUp) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(p) > 5 && p[0] == tunnel.FrameBackupData {
		c.n.Add(int64(len(p)))
	}
	if c.see != nil {
		q, ok := c.see(p)
		if !ok {
			_ = c.Conn.Close()
			return 0, io.ErrClosedPipe
		}
		if _, err := c.Conn.Write(q); err != nil {
			return 0, err
		}
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (f *shippingAgent) open(ctx context.Context, _ string, hd tunnel.Header) (tunnel.Stream, tunnel.Answer, error) {
	ctrl, ag := net.Pipe()
	up, down := &countUp{Conn: ag, n: &f.up}, &countUp{Conn: ctrl, n: &f.down}
	f.last.Store(&ctrl)
	if f.seen != nil {
		up.see = func(p []byte) ([]byte, bool) { return f.seen(true, p) }
		down.see = func(p []byte) ([]byte, bool) { return f.seen(false, p) }
	}
	f.jobs.Go(func() {
		f.run(context.WithoutCancel(ctx), &agent.Call{Header: hd, Stream: up, GrantKey: f.pub})
	})
	var ans tunnel.Answer
	if err := tunnel.ReadJSON(ctrl, &ans); err != nil {
		return nil, ans, err
	}
	if ans.Error != "" {
		return nil, ans, tunnel.ErrRefused{Reason: ans.Error}
	}
	return down, ans, nil
}

// cut drops the newest stream.
func (f *shippingAgent) cut() { _ = (*f.last.Load()).Close() }

func hexSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func md5Of(s string) string {
	sum := md5.Sum([]byte(s)) //nolint:gosec // what S3 checks a part by
	return base64.StdEncoding.EncodeToString(sum[:])
}

func directSetup(t *testing.T, in TargetInput, body []byte) (*API, http.Handler, Database, string, BackupTarget, *shippingAgent) {
	t.Helper()
	a, s, h, admin := enrollAPI(t)
	pub, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	asset, _ := enrolledAsset(t, s, h)
	db, err := s.CreateDatabase(t.Context(), Database{AssetID: asset.ID, Engine: "postgres", Host: "/var/run/postgresql",
		Port: 5432, Name: "orders"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	ag := newShippingAgent(t, pub, db.agent(), body)
	a.openAgent = ag.open
	return a, h, db, admin, addTarget(t, h, in), ag
}

func addTarget(t *testing.T, h http.Handler, in TargetInput) BackupTarget {
	t.Helper()
	w := do(t, h, http.MethodPost, "/api/v1/backup-targets", "admin-token", formJSON(in))
	if w.Code != http.StatusOK {
		t.Fatalf("add the destination: %d %s", w.Code, w.Body)
	}
	var tg BackupTarget
	_ = json.Unmarshal(w.Body.Bytes(), &tg)
	return tg
}

// noSpool points the temp folder at an empty one, and says what was left or
// is in it.
func noSpool(t *testing.T) func() []string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	return func() []string {
		got, _ := filepath.Glob(filepath.Join(dir, "argus-backup-*"))
		return got
	}
}

func TestBackupGoesStraightToTheBucket(t *testing.T) {
	in, ok := targetForm(t, "ARGUS_TEST_S3", unique("direct"))
	if !ok {
		t.Skip("ARGUS_TEST_S3 is not set")
	}
	// Three parts, the last a short one.
	body := make([]byte, 2*tunnel.UploadPartMin+54321)
	_, _ = rand.Read(body)
	a, h, db, admin, tg, ag := directSetup(t, in, body)
	// A temp folder that cannot be written to: a direct backup must not
	// need the control plane's disk at all.
	gone := filepath.Join(t.TempDir(), "gone")
	t.Setenv("TMPDIR", gone)

	b, err := a.RunBackupPlan(t.Context(), db, admin, "test", tunnel.BackupDestControl, BackupPlan{Target: tg.ID})
	if err != nil || b.State != "done" || b.SentFrom != sentFromServer || !b.OnControl || b.OnServer || b.Note != "" {
		t.Fatalf("backup: %+v %v", b, err)
	}
	if n := ag.up.Load(); n != 0 {
		t.Fatalf("%d bytes of the archive came up the tunnel", n)
	}
	// What a restore sends down hashes to what the agent wrote, so it is
	// the encrypted archive, whole and in order.
	got := readStreamDown(t, a, b)
	if int64(len(got)) != b.Bytes || hexSHA256(got) != b.SHA256 || bytes.Contains(got, body[:64]) {
		t.Fatalf("the bucket holds %d bytes, hash %s; the row says %d, %s", len(got), hexSHA256(got), b.Bytes, b.SHA256)
	}
	// A verify reads the copy there.
	off := db
	off.TunnelConnected = false
	if v, err := a.RunBackupVerify(t.Context(), off, b, admin); err != nil || !v.Report.Steps[0].OK {
		t.Fatalf("verify: %+v %v", v, err)
	}
	if w := do(t, h, http.MethodGet, "/api/v1/databases/"+db.ID+"/backups", "admin-token", ""); !strings.Contains(w.Body.String(), `"sentFrom":"server"`) {
		t.Fatalf("the console is not told how it was sent: %s", w.Body)
	}
	if err := a.deleteBackup(t.Context(), db, b, admin, "test"); err != nil {
		t.Fatal(err)
	}
}

// A bucket that takes the control plane's uploads and refuses the server's
// (a policy by address, a server with no way there): the backup still
// lands, through the control plane, and says so.
func TestBackupFallsBackToTheControlPlane(t *testing.T) {
	in, ok := targetForm(t, "ARGUS_TEST_S3", unique("fallback"))
	if !ok {
		t.Skip("ARGUS_TEST_S3 is not set")
	}
	real, _ := url.Parse("http://" + in.Endpoint)
	var refused, aborted atomic.Int64
	proxy := &httputil.ReverseProxy{Director: func(r *http.Request) { r.URL.Scheme, r.URL.Host = real.Scheme, real.Host }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method == http.MethodPut && q.Has("X-Amz-Signature") { // the server's; the control plane signs in a header
			refused.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "<Error><Code>AccessDenied</Code><Resource>"+r.URL.String()+"</Resource></Error>")
			return
		}
		if r.Method == http.MethodDelete && q.Has("uploadId") {
			aborted.Add(1)
		}
		proxy.ServeHTTP(w, r)
	}))
	defer srv.Close()
	defer http.DefaultClient.CloseIdleConnections() // the proxy's transport
	in.Endpoint = strings.TrimPrefix(srv.URL, "http://")

	body := []byte("a small dump")
	a, _, db, admin, tg, ag := directSetup(t, in, body)
	left := noSpool(t)
	b, err := a.RunBackupPlan(t.Context(), db, admin, "test", tunnel.BackupDestBoth, BackupPlan{Target: tg.ID})
	if err != nil || b.State != "done" || b.SentFrom != sentFromControl || !b.OnControl || !b.OnServer {
		t.Fatalf("backup: %+v %v", b, err)
	}
	if !strings.Contains(b.Note, "through the control plane") || !strings.Contains(b.Note, "403 AccessDenied") {
		t.Fatalf("the note does not say why: %q", b.Note)
	}
	if strings.Contains(b.Note, "X-Amz") {
		t.Fatalf("the note repeats a signed link: %q", b.Note)
	}
	if refused.Load() != 1 || aborted.Load() != 1 || ag.up.Load() == 0 {
		t.Fatalf("refused %d (a refusal is not tried again), aborted %d, %d bytes up", refused.Load(), aborted.Load(), ag.up.Load())
	}
	if got := readStreamDown(t, a, b); hexSHA256(got) != b.SHA256 {
		t.Fatal("the copy in the bucket is not the file")
	}
	if l := left(); len(l) != 0 {
		t.Fatalf("left in the temp folder: %v", l)
	}
	_ = a.deleteBackup(t.Context(), db, b, admin, "test")
}

// A part's link takes that part's bytes and no others.
func TestDirectPartLinkTakesOnlyItsPart(t *testing.T) {
	in, ok := targetForm(t, "ARGUS_TEST_S3", unique("link"))
	if !ok {
		t.Skip("ARGUS_TEST_S3 is not set")
	}
	c, err := openTarget(BackupTarget{Kind: TargetS3, Endpoint: in.Endpoint, Bucket: in.Bucket, Folder: in.Folder,
		UseSSL: in.UseSSL, AccessKey: in.AccessKey}, *in.Secret)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseTarget(c)
	defer http.DefaultClient.CloseIdleConnections()
	up, ok := canSendDirect(c)
	if !ok {
		t.Fatal("a bucket takes no direct upload")
	}
	id, err := up.BeginUpload(t.Context(), "x")
	if err != nil {
		t.Fatal(err)
	}
	defer up.AbortUpload(context.Background(), "x", id)
	u, hd, err := up.PartLink(t.Context(), "x", id, 1, md5Of("the part"), directLinkTTL)
	if err != nil {
		t.Fatal(err)
	}
	put := func(body string, h http.Header) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPut, u.String(), strings.NewReader(body))
		req.Header = h
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if c := put("not that", hd.Clone()); c == http.StatusOK {
		t.Fatal("other bytes were taken under the part's MD5")
	}
	other := http.Header{"Content-Md5": {md5Of("not that")}}
	if c := put("not that", other); c == http.StatusOK {
		t.Fatal("the link took another part's MD5")
	}
	if c := put("the part", hd.Clone()); c != http.StatusOK {
		t.Fatalf("the part itself: %d", c)
	}
}

// A share takes no direct upload unless an admin says so, and neither does the recordings store.
func TestOnlyBucketsTakeDirectUploads(t *testing.T) {
	c, err := openTarget(BackupTarget{Kind: TargetSMB, Endpoint: "nas", Bucket: "share", AccessKey: "u"}, "p")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := canSendDirect(c); ok {
		t.Fatal("a share was offered a direct upload")
	}
}

// A backup in a bucket is read by the server that needs it: a verify of a
// copy only there, and of one that is on the server too, bring nothing
// through the control plane. When the bucket refuses the server, they do,
// and still pass.
func TestBackupIsFetchedStraightFromTheBucket(t *testing.T) {
	in, ok := targetForm(t, "ARGUS_TEST_S3", unique("fetch"))
	if !ok {
		t.Skip("ARGUS_TEST_S3 is not set")
	}
	real, _ := url.Parse("http://" + in.Endpoint)
	var refuse atomic.Bool
	var signed, own atomic.Int64
	proxy := &httputil.ReverseProxy{Director: func(r *http.Request) { r.URL.Scheme, r.URL.Host = real.Scheme, real.Host }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, ".argusdump") {
			if !r.URL.Query().Has("X-Amz-Signature") {
				own.Add(1)
			} else if signed.Add(1); refuse.Load() {
				w.WriteHeader(http.StatusForbidden)
				return
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	defer srv.Close()
	defer http.DefaultClient.CloseIdleConnections() // the proxy's transport
	in.Endpoint = strings.TrimPrefix(srv.URL, "http://")
	body := make([]byte, 5*tunnel.BackupDataChunk+99)
	_, _ = rand.Read(body)
	a, _, db, admin, tg, ag := directSetup(t, in, body)
	db.TunnelConnected = true
	for _, dest := range []string{tunnel.BackupDestControl, tunnel.BackupDestBoth} {
		b, err := a.RunBackupPlan(t.Context(), db, admin, "test", dest, BackupPlan{Target: tg.ID})
		if err != nil || b.SentFrom != sentFromServer {
			t.Fatalf("%s: backup: %+v %v", dest, b, err)
		}
		for _, refused := range []bool{false, true} {
			refuse.Store(refused)
			signed.Store(0)
			own.Store(0)
			ag.down.Store(0)
			v, err := a.RunBackupVerify(t.Context(), db, b, admin)
			if err != nil || v.State != "passed" || !strings.HasPrefix(v.Report.Steps[0].Name, "Copy in ") {
				t.Fatalf("%s, refused %v: %+v %v", dest, refused, v, err)
			}
			if signed.Load() != 1 || (own.Load() > 0) != refused {
				t.Fatalf("%s, refused %v: %d fetches by the server, %d by the control plane", dest, refused, signed.Load(), own.Load())
			}
			if down := ag.down.Load() > 0; down != (refused && dest == tunnel.BackupDestControl) {
				t.Fatalf("%s, refused %v: %d bytes sent down", dest, refused, ag.down.Load())
			}
		}
		refuse.Store(false)
		// Altered in the bucket: the server's own hash of it says so.
		files, done, err := a.backupFilesFor(t.Context(), tg.ID)
		if err != nil {
			t.Fatal(err)
		}
		other := filepath.Join(t.TempDir(), "other")
		if err := os.WriteFile(other, make([]byte, b.Bytes), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := files.PutKey(t.Context(), other, b.StorageKey()); err != nil {
			t.Fatal(err)
		}
		done()
		if v, err := a.RunBackupVerify(t.Context(), db, b, admin); err == nil || v.State != "failed" {
			t.Fatalf("%s: an altered copy: %+v %v", dest, v, err)
		}
		_ = a.deleteBackup(t.Context(), db, b, admin, "test")
	}
}
