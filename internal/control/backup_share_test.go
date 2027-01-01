package control

/*
Backups a database's server writes to a share itself, and backups whose
agent's connection drops on the way: the agent's own service on one end, this
control plane on the other, and a real SMB server (ARGUS_TEST_SMB) between.
*/

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// uploadIn is the upload message in a frame, when it is one.
func uploadIn(p []byte) (m tunnel.BackupUpload, ok bool) {
	return m, len(p) > 5 && p[0] == tunnel.FrameBackupUpload && json.Unmarshal(p[5:], &m) == nil
}

func uploadFrame(m tunnel.BackupUpload) []byte {
	var b bytes.Buffer
	_ = tunnel.WriteFrame(&b, tunnel.FrameBackupUpload, tunnel.EncodeBackupMessage(m))
	return b.Bytes()
}

// dumpsOn is what is in the agent's folder that a backup wrote.
func dumpsOn(t *testing.T, f *shippingAgent) (out []string) {
	t.Helper()
	_ = filepath.WalkDir(f.dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.Contains(filepath.Base(p), ".argusdump") {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func quickResend(t *testing.T, patience time.Duration) {
	t.Helper()
	p, e := resendPatience, resendEvery
	resendPatience, resendEvery = patience, 50*time.Millisecond
	t.Cleanup(func() { resendPatience, resendEvery = p, e })
}

func TestBackupGoesStraightToTheShare(t *testing.T) {
	in, ok := targetForm(t, "ARGUS_TEST_SMB", unique("share"))
	if !ok {
		t.Skip("ARGUS_TEST_SMB is not set")
	}
	var line shareLine
	line.through(t, &in)
	on := true
	in.Direct = &on
	body := make([]byte, 5<<20+321)
	_, _ = rand.Read(body)
	a, h, db, admin, tg, ag := directSetup(t, in, body)
	db.TunnelConnected = true
	noTemp(t)
	if !tg.Direct {
		t.Fatalf("the destination: %+v", tg)
	}
	var signIns atomic.Int64
	ag.seen = func(_ bool, p []byte) ([]byte, bool) {
		if bytes.Contains(p, []byte(*in.Secret)) {
			t.Error("the password went over the tunnel")
		}
		if m, ok := uploadIn(p); ok && m.Op == tunnel.ShareSignIn && len(m.SessionKey) > 0 {
			signIns.Add(1)
		}
		return p, true
	}
	for _, cut := range []int64{0, 2 << 20} {
		signIns.Store(0)
		line.passed.Store(0)
		line.cutAfter.Store(cut)
		b, err := a.RunBackupPlan(t.Context(), db, admin, "test", tunnel.BackupDestControl, BackupPlan{Target: tg.ID})
		if err != nil || b.State != "done" || b.SentFrom != sentFromServer || !b.OnControl || b.Note != "" {
			t.Fatalf("cut after %d: backup: %+v %v", cut, b, err)
		}
		if ag.up.Load() != 0 || (signIns.Load() > 1) != (cut > 0) {
			t.Fatalf("cut after %d: %d bytes came up, %d sign-ins", cut, ag.up.Load(), signIns.Load())
		}
		if got := readStreamDown(t, a, b); hexSHA256(got) != b.SHA256 {
			t.Fatal("the copy on the share is not the file")
		}
		if u := unfinishedOf(t, a, b.ID); u != "" {
			t.Fatalf("unfinished: %s", u)
		}
		ag.jobs.Wait()
		if l := dumpsOn(t, ag); len(l) != 0 {
			t.Fatalf("left on the server: %v", l)
		}
		// And it is read back by the server itself.
		ag.down.Store(0)
		if v, err := a.RunBackupVerify(t.Context(), db, b, admin); err != nil || !v.Report.Steps[0].OK || ag.down.Load() != 0 {
			t.Fatalf("verify: %+v %v, %d bytes went down", v, err, ag.down.Load())
		}
		if err := a.deleteBackup(t.Context(), db, b, admin, "test"); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := a.store.pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_events WHERE action = 'db.backup_share_signin'`).Scan(&n); err != nil || n < 2 {
		t.Fatalf("%d sign-ins in the audit log: %v", n, err)
	}

	t.Setenv("TMPDIR", t.TempDir()) // checking a destination takes a small file
	// Saving the form without the switch leaves it as it is.
	in.Direct = nil
	w := do(t, h, http.MethodPut, "/api/v1/backup-targets/"+tg.ID, "admin-token", formJSON(in))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"direct":true`) {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
}

// A server with no way to the share, one whose agent is too old, and one
// whose copy is not there when the control plane looks: the backup goes
// through the control plane, and says why.
func TestBackupToAShareFallsBack(t *testing.T) {
	in, ok := targetForm(t, "ARGUS_TEST_SMB", unique("sharefall"))
	if !ok {
		t.Skip("ARGUS_TEST_SMB is not set")
	}
	on := true
	in.Direct = &on
	body := make([]byte, 1<<20)
	_, _ = rand.Read(body)
	a, _, db, admin, tg, ag := directSetup(t, in, body)
	noTemp(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	for name, c := range map[string]struct {
		change func(up bool, m *tunnel.BackupUpload)
		note   string
	}{
		"no way there": {func(up bool, m *tunnel.BackupUpload) {
			if m.Share != nil {
				m.Share.Port = closed
			}
		}, "cannot write to"},
		"old agent": {func(up bool, m *tunnel.BackupUpload) { m.Shares = false }, "too old to write to a share"},
		"another place": {func(up bool, m *tunnel.BackupUpload) {
			if m.Share != nil {
				m.Share.Path += ".elsewhere"
			}
		}, "does not have the file"},
		"a sign-in that is wrong": {func(up bool, m *tunnel.BackupUpload) {
			if up && len(m.Token) > 0 {
				m.Token = m.Token[:20]
			}
		}, "not a share's challenge"},
	} {
		running := ""
		ag.seen = func(up bool, p []byte) ([]byte, bool) {
			m, ok := uploadIn(p)
			if !ok {
				if up && p[0] == tunnel.FrameBackupResult {
					// The file went up before it, so the reason is there.
					_ = a.store.pool.QueryRow(context.Background(), `SELECT note FROM database_backups
						WHERE state = 'running' AND database_id = $1::uuid`, db.ID).Scan(&running)
				}
				return p, true
			}
			c.change(up, &m)
			return uploadFrame(m), true
		}
		start := time.Now()
		b, err := a.RunBackupPlan(t.Context(), db, admin, "test", tunnel.BackupDestControl, BackupPlan{Target: tg.ID})
		if err != nil || b.State != "done" || b.SentFrom != sentFromControl || !strings.Contains(b.Note, c.note) {
			t.Fatalf("%s: %+v %v", name, b, err)
		}
		if !strings.Contains(running, c.note) {
			t.Errorf("%s: while it ran the console was told %q", name, running)
		}
		if d := time.Since(start); d > 40*time.Second {
			t.Errorf("%s: took %s", name, d)
		}
		if strings.Contains(b.Note, *in.Secret) {
			t.Errorf("%s: the note holds the password", name)
		}
		if got := readStreamDown(t, a, b); hexSHA256(got) != b.SHA256 {
			t.Fatalf("%s: the copy on the share is not the file", name)
		}
		ag.jobs.Wait()
		_ = a.deleteBackup(t.Context(), db, b, admin, "test")
	}
}

// The agent's connection drops once the dump is written: in the middle of
// the copy, just after it was all there, and before the outcome was told.
// The dump is not taken again, and what was passed on is not sent again.
func TestBackupSurvivesADroppedAgent(t *testing.T) {
	quickResend(t, 20*time.Second)
	body := make([]byte, 6<<20+77)
	_, _ = rand.Read(body)
	on := true
	half := func(ag *shippingAgent) func(bool, []byte) bool {
		return func(up bool, p []byte) bool { return up && ag.up.Load() > 3<<20 }
	}
	for _, c := range []struct {
		name, env string
		direct    *bool
		cut       func(*shippingAgent) func(up bool, p []byte) bool
		from      string
	}{
		{"share, halfway", "ARGUS_TEST_SMB", nil, half, sentFromControl},
		{"share, at the outcome", "ARGUS_TEST_SMB", nil, func(*shippingAgent) func(bool, []byte) bool {
			return func(up bool, p []byte) bool { return up && p[0] == tunnel.FrameBackupResult }
		}, sentFromControl},
		{"own share, while it writes", "ARGUS_TEST_SMB", &on, func(*shippingAgent) func(bool, []byte) bool {
			return func(up bool, p []byte) bool { m, _ := uploadIn(p); return up && m.Op == tunnel.UploadDone }
		}, sentFromServer},
		{"own share, once it is there", "ARGUS_TEST_SMB", &on, func(*shippingAgent) func(bool, []byte) bool {
			return func(up bool, p []byte) bool { m, _ := uploadIn(p); return !up && m.Op == tunnel.UploadDone }
		}, sentFromServer},
		{"bucket, before the last part", "ARGUS_TEST_S3", nil, func(*shippingAgent) func(bool, []byte) bool {
			return func(up bool, p []byte) bool { m, _ := uploadIn(p); return up && m.Op == tunnel.UploadDone }
		}, sentFromServer},
		{"bucket, at the outcome", "ARGUS_TEST_S3", nil, func(*shippingAgent) func(bool, []byte) bool {
			return func(up bool, p []byte) bool { return up && p[0] == tunnel.FrameBackupResult }
		}, sentFromServer},
	} {
		t.Run(c.name, func(t *testing.T) {
			in, ok := targetForm(t, c.env, unique("drop"))
			if !ok {
				t.Skip(c.env + " is not set")
			}
			defer http.DefaultClient.CloseIdleConnections()
			in.Direct = c.direct
			a, _, db, admin, tg, ag := directSetup(t, in, body)
			noTemp(t)
			var once sync.Once
			var cuts atomic.Int64
			cut := c.cut(ag)
			ag.seen = func(up bool, p []byte) ([]byte, bool) {
				keep := true
				if cut(up, p) {
					once.Do(func() { cuts.Add(1); keep = false })
				}
				return p, keep
			}
			b, err := a.RunBackupPlan(t.Context(), db, admin, "test", tunnel.BackupDestControl, BackupPlan{Target: tg.ID})
			if err != nil || b.State != "done" || b.SentFrom != c.from || cuts.Load() != 1 {
				t.Fatalf("backup: %+v %v, %d cuts", b, err, cuts.Load())
			}
			if n := ag.up.Load(); n > int64(len(body))+1<<20 {
				t.Fatalf("%d bytes came up for a file of %d", n, b.Bytes)
			}
			if got := readStreamDown(t, a, b); hexSHA256(got) != b.SHA256 {
				t.Fatal("the copy is not the file")
			}
			ag.jobs.Wait()
			if l := dumpsOn(t, ag); len(l) != 0 {
				t.Fatalf("left on the server: %v", l)
			}
			if u := unfinishedOf(t, a, b.ID); u != "" {
				t.Fatalf("unfinished: %s", u)
			}
			_ = a.deleteBackup(t.Context(), db, b, admin, "test")
		})
	}
}

// The connection drops while the dump runs, and the agent is back before the
// dump is done, whatever becomes of it: it is not started again.
func TestDumpGoesOnWithoutTheTunnel(t *testing.T) {
	quickResend(t, time.Second)
	in, ok := targetForm(t, "ARGUS_TEST_SMB", unique("dump"))
	if !ok {
		t.Skip("ARGUS_TEST_SMB is not set")
	}
	a, _, db, admin, tg, ag := directSetup(t, in, []byte("a dump"))
	for _, c := range []struct {
		dest, target string
		fail         error
	}{{tunnel.BackupDestServer, "", nil}, {tunnel.BackupDestBoth, tg.ID, nil}, {tunnel.BackupDestControl, tg.ID, nil},
		{tunnel.BackupDestServer, "", errors.New("disk on fire")}} {
		var dumps atomic.Int64
		ag.dumping = func() error {
			dumps.Add(1)
			ag.cut()
			time.Sleep(1500 * time.Millisecond) // longer than an agent is waited for
			return c.fail
		}
		b, err := a.RunBackupPlan(t.Context(), db, admin, "test", c.dest, BackupPlan{Target: c.target})
		if dumps.Load() != 1 {
			t.Fatalf("%s: dumped %d times", c.dest, dumps.Load())
		}
		if c.fail != nil {
			if err == nil || b.State != "failed" || !strings.Contains(b.Error, "disk on fire") {
				t.Fatalf("a dump that failed: %+v %v", b, err)
			}
			break
		}
		if err != nil || b.State != "done" || b.OnServer != (c.dest != tunnel.BackupDestControl) {
			t.Fatalf("%s: %+v %v", c.dest, b, err)
		}
		ag.jobs.Wait()
		if l := dumpsOn(t, ag); (len(l) == 1) != b.OnServer {
			t.Fatalf("%s: on the server: %v", c.dest, l)
		}
		if err := a.deleteBackup(t.Context(), db, b, admin, "test"); err != nil {
			t.Fatal(err)
		}
	}
	ag.jobs.Wait()
	if l := dumpsOn(t, ag); len(l) != 0 {
		t.Fatalf("left on the server: %v", l)
	}
}

// An agent that does not come back: the backup fails and says so, and
// nothing unfinished stays on the share.
func TestBackupWhoseAgentStaysAway(t *testing.T) {
	quickResend(t, 300*time.Millisecond)
	in, ok := targetForm(t, "ARGUS_TEST_SMB", unique("away"))
	if !ok {
		t.Skip("ARGUS_TEST_SMB is not set")
	}
	body := make([]byte, 2<<20)
	_, _ = rand.Read(body)
	a, _, db, admin, tg, ag := directSetup(t, in, body)
	ag.seen = func(up bool, p []byte) ([]byte, bool) { return p, ag.up.Load() < 1<<20 }
	b, err := a.RunBackupPlan(t.Context(), db, admin, "test", tunnel.BackupDestControl, BackupPlan{Target: tg.ID})
	if err == nil || b.State != "failed" || !strings.Contains(b.Error, "not back within") {
		t.Fatalf("backup: %+v %v", b, err)
	}
	if u := unfinishedOf(t, a, b.ID); u != "" {
		t.Fatalf("unfinished: %s", u)
	}
	ag.jobs.Wait()
}
