package control

/*
Backups passed on to where they are kept as they come up the tunnel
(backup_stream.go), against a real share and bucket; see
backup_targets_test.go for the variables. None of them may touch the temp
folder.
*/

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/storage"
	"github.com/gsoultan/argus/internal/tunnel"
)

// noTemp makes anything that wants a temp file fail.
func noTemp(t *testing.T) {
	t.Helper()
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "gone"))
}

// shareLine is the network between the control plane and a share. After
// passing on cutAfter bytes it cuts the connection once; while down it takes
// none.
type shareLine struct {
	passed, cutAfter atomic.Int64
	cuts             atomic.Int64
	down             atomic.Bool
	// stayDown keeps it down after the cut.
	stayDown atomic.Bool
}

func (l *shareLine) through(t *testing.T, in *TargetInput) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	to := net.JoinHostPort(in.Endpoint, strconv.Itoa(in.Port))
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			r, err := net.Dial("tcp", to)
			if err != nil || l.down.Load() {
				_ = c.Close()
				if err == nil {
					_ = r.Close()
				}
				continue
			}
			wg.Go(func() { defer c.Close(); _, _ = io.Copy(c, r) })
			wg.Go(func() {
				defer r.Close()
				defer c.Close()
				buf := make([]byte, 64<<10)
				for {
					n, err := c.Read(buf)
					if at := l.cutAfter.Load(); at > 0 && l.passed.Add(int64(n)) >= at {
						l.cutAfter.Store(0)
						l.cuts.Add(1)
						l.down.Store(l.stayDown.Load())
						return
					}
					if _, werr := r.Write(buf[:n]); err != nil || werr != nil {
						return
					}
				}
			})
		}
	})
	t.Cleanup(func() { _ = ln.Close(); wg.Wait() })
	in.Endpoint, in.Port = "127.0.0.1", ln.Addr().(*net.TCPAddr).Port
}

func unfinishedOf(t *testing.T, a *API, id string) string {
	t.Helper()
	var u string
	if err := a.store.pool.QueryRow(t.Context(), `SELECT unfinished FROM database_backups WHERE id = $1::uuid`, id).Scan(&u); err != nil {
		t.Fatal(err)
	}
	return u
}

func notThere(t *testing.T, a *API, target string, keys ...string) {
	t.Helper()
	files, done, err := a.backupFilesFor(t.Context(), target)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	for _, k := range keys {
		rc, err := files.Get(t.Context(), k)
		if err == nil {
			_ = rc.Close()
		}
		if !storage.IsNotFound(err) {
			t.Fatalf("%s is still there: %v", k, err)
		}
	}
}

// A backup to a share is passed on as it arrives, through a connection that
// drops in the middle, and the control plane's disk is never used.
func TestBackupStreamsToAShare(t *testing.T) {
	in, ok := targetForm(t, "ARGUS_TEST_SMB", unique("stream"))
	if !ok {
		t.Skip("ARGUS_TEST_SMB is not set")
	}
	var line shareLine
	line.through(t, &in)
	body := make([]byte, 5<<20+321)
	_, _ = rand.Read(body)
	a, _, db, admin, tg, ag := directSetup(t, in, body)
	noTemp(t)
	for _, cut := range []int64{0, 2 << 20} {
		line.passed.Store(0)
		line.cutAfter.Store(cut)
		pattern := "{db}-{type}-{id}"
		b, err := a.RunBackupPlan(t.Context(), db, admin, "test", tunnel.BackupDestControl,
			BackupPlan{Target: tg.ID, NamePattern: &pattern})
		if err != nil || b.State != "done" || b.SentFrom != sentFromControl || !b.OnControl || b.Note != "" {
			t.Fatalf("cut after %d: backup: %+v %v", cut, b, err)
		}
		if (line.cuts.Load() > 0) != (cut > 0) || ag.up.Load() < int64(len(body)) {
			t.Fatalf("cut after %d: %d cuts, %d bytes up", cut, line.cuts.Load(), ag.up.Load())
		}
		if !strings.HasPrefix(b.FileName, "orders-full-") {
			t.Fatalf("named %q", b.FileName)
		}
		if got := readStreamDown(t, a, b); int64(len(got)) != b.Bytes || hexSHA256(got) != b.SHA256 {
			t.Fatalf("cut after %d: the share holds %d bytes that are not the file", cut, len(got))
		}
		if u := unfinishedOf(t, a, b.ID); u != "" {
			t.Fatalf("a kept backup still counts as unfinished: %s", u)
		}
		if err := a.deleteBackup(t.Context(), db, b, admin, "test"); err != nil {
			t.Fatal(err)
		}
	}
}

// An agent that does not say what it will send, to each kind of place.
func TestAnOlderAgentsBackupStreamsToo(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	pub, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	body := make([]byte, 3<<20+17)
	_, _ = rand.Read(body)
	old := &dumpAgent{t: t, pub: pub, body: body}
	a.openAgent = old.open
	dir, err := storage.NewDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a.recordings = dir
	asset, _ := enrolledAsset(t, s, h)
	db, err := s.CreateDatabase(t.Context(), Database{AssetID: asset.ID, Engine: "postgres", Host: "/var/run/postgresql",
		Port: 5432, Name: "orders"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	targets := map[string]string{"the control plane's disk": ""}
	for _, env := range []string{"ARGUS_TEST_SMB", "ARGUS_TEST_S3"} {
		if in, ok := targetForm(t, env, unique("old")); ok {
			targets[env] = addTarget(t, h, in).ID
		}
	}
	noTemp(t)
	for where, target := range targets {
		b, err := a.RunBackupPlan(t.Context(), db, admin, "test", tunnel.BackupDestControl, BackupPlan{Target: target})
		if err != nil || b.State != "done" || !b.OnControl || b.SentFrom != sentFromControl {
			t.Fatalf("%s: %+v %v", where, b, err)
		}
		if got := readStreamDown(t, a, b); !bytes.Equal(got, body) {
			t.Fatalf("%s: read back %d bytes of %d, or others", where, len(got), len(body))
		}
		_ = a.deleteBackup(t.Context(), db, b, admin, "test")

		// What arrives is not what the agent says it wrote: nothing takes
		// the backup's name.
		old.lie = true
		b, err = a.RunBackupPlan(t.Context(), db, admin, "test", tunnel.BackupDestControl, BackupPlan{Target: target})
		old.lie = false
		if err == nil || b.State != "failed" || !strings.Contains(b.Error, "does not hash") || unfinishedOf(t, a, b.ID) != "" {
			t.Fatalf("%s: a file that is not the one written: %+v %v", where, b, err)
		}
		k := "backups/" + db.ID + "/" + b.ID + ".argusdump"
		notThere(t, a, target, k, k+".partial")
	}
}

// A share that goes away and stays away fails a scheduled backup, which is
// tried again in a few minutes rather than tomorrow; what was written is
// removed once the share is back.
func TestAScheduledBackupIsTriedAgain(t *testing.T) {
	in, ok := targetForm(t, "ARGUS_TEST_SMB", unique("retry"))
	if !ok {
		t.Skip("ARGUS_TEST_SMB is not set")
	}
	var line shareLine
	line.through(t, &in)
	body := make([]byte, 4<<20)
	_, _ = rand.Read(body)
	a, _, db, admin, tg, ag := directSetup(t, in, body)
	s, ctx := a.store, t.Context()
	was := streamPatience
	streamPatience = 2 * time.Second
	defer func() { streamPatience = was }()
	noTemp(t)

	sched, err := s.SetBackupSchedule(ctx, BackupSchedule{DatabaseID: db.ID, Enabled: true, Every: "weekly",
		Destination: tunnel.BackupDestControl, TargetID: tg.ID, KeepLast: 7}, admin)
	if err != nil {
		t.Fatal(err)
	}
	online(t, a, db)
	// run has the sweep start what is due at the time at, and waits for the
	// backup it starts to end.
	run := func(at time.Time) DatabaseBackup {
		t.Helper()
		before, _ := s.Backups(ctx, db.ID, 50)
		sc, err := s.BackupSchedule(ctx, db.ID)
		if err != nil {
			t.Fatal(err)
		}
		ag.jobs.Wait() // it takes one job for a database at a time
		a.runDueBackup(ctx, at, sc)
		for range 600 {
			if got, _ := s.Backups(ctx, db.ID, 50); len(got) > len(before) && got[0].State != "running" {
				return got[0]
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("no backup ended")
		return DatabaseBackup{}
	}
	settled := func(ok func(BackupSchedule) bool) BackupSchedule {
		t.Helper()
		for range 100 {
			if sc, _ := s.BackupSchedule(ctx, db.ID); ok(sc) {
				return sc
			}
			time.Sleep(20 * time.Millisecond)
		}
		sc, _ := s.BackupSchedule(ctx, db.ID)
		t.Fatalf("the schedule: %+v", sc)
		return sc
	}

	line.stayDown.Store(true)
	line.cutAfter.Store(2 << 20)
	lost := run(sched.NextRunAt.Add(time.Second))
	if lost.State != "failed" || lost.Stage != "uploading" || !strings.Contains(lost.Error, "tried again for") {
		t.Fatalf("with the share gone: %+v", lost)
	}
	if u := unfinishedOf(t, a, lost.ID); !strings.Contains(u, lost.ID) {
		t.Fatalf("what it left is not recorded: %q", u)
	}
	sc := settled(func(b BackupSchedule) bool { return b.RetryAt != nil })
	if wait := time.Until(*sc.RetryAt); sc.Misses != 0 || sc.Retries != 1 || wait < 4*time.Minute || wait > 6*time.Minute {
		t.Fatalf("after one failure: %+v", sc)
	}

	line.down.Store(false)
	line.stayDown.Store(false)
	if b := run(sc.RetryAt.Add(time.Second)); b.State != "done" || b.StartedBy != "schedule:"+db.ID {
		t.Fatalf("the second try: %+v", b)
	}
	settled(func(b BackupSchedule) bool { return b.RetryAt == nil && b.Misses == 0 })

	// What a program that ended in the middle left is left alone while it
	// may still be at it, then removed.
	k := "backups/" + db.ID + "/" + lost.ID + ".argusdump"
	for range 400 { // the first try's own removal is over
		if unfinishedOf(t, a, lost.ID) == "" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	files, done, err := a.backupFilesFor(ctx, tg.ID)
	if err != nil {
		t.Fatal(err)
	}
	other, err := files.StartUpload(ctx, k, storage.UploadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = other.Write(body)
	if err := other.Commit(); err != nil {
		t.Fatal(err)
	}
	done()
	if err := s.SetBackupUnfinished(ctx, lost.ID, unfinished{Key: k, Whole: true}.String()); err != nil {
		t.Fatal(err)
	}
	a.sweepLeftovers(ctx)
	if unfinishedOf(t, a, lost.ID) == "" {
		t.Fatal("removed too soon")
	}
	if _, err := s.pool.Exec(ctx, `UPDATE database_backups SET finished_at = now() - interval '1 hour' WHERE id = $1::uuid`, lost.ID); err != nil {
		t.Fatal(err)
	}
	a.sweepLeftovers(ctx)
	if u := unfinishedOf(t, a, lost.ID); u != "" {
		t.Fatalf("still unfinished: %s", u)
	}
	notThere(t, a, tg.ID, k, k+".partial")

	// Tries run out, and then it counts.
	if _, err := s.pool.Exec(ctx, `UPDATE database_backup_schedules SET retries = $2 WHERE database_id = $1::uuid`, db.ID, len(backupRetries)); err != nil {
		t.Fatal(err)
	}
	a.afterFailedBackup(ctx, db, lost, tunnel.BackupResult{Stage: "uploading", Error: "gone"})
	settled(func(b BackupSchedule) bool { return b.RetryAt == nil && b.Misses == 1 })
	// A dump the database refused is not run again.
	if worthRetrying(tunnel.BackupResult{Stage: "dumping", Error: "permission denied"}) ||
		worthRetrying(tunnel.BackupResult{Stage: "uploading", Error: "cancelled"}) {
		t.Fatal("a failure another try cannot mend is tried again")
	}
}

// A differential's failure never takes the place of a full that waits for
// its next try, and a full covers both.
func TestWhatARetryStandsInFor(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Minute)
	b := BackupSchedule{RetryAt: &past, retryKind: tunnel.BackupKindFull}
	if !b.dueRetry(now, tunnel.BackupKindIncremental, &past) || !b.dueRetry(now, "", nil) {
		t.Fatal("a full waiting to be tried again gives way to an incremental")
	}
	if b.dueRetry(now, tunnel.BackupKindFull, &past) {
		t.Fatal("a full due at its own time is its retry too")
	}
	b.retryKind = tunnel.BackupKindIncremental
	if b.dueRetry(now, tunnel.BackupKindFull, &past) {
		t.Fatal("an incremental is tried again though a full is due")
	}
	if b.dueRetry(past.Add(-time.Minute), "", nil) {
		t.Fatal("before its time")
	}
}

// The control plane restarted in the middle: the backup nobody runs any
// more is failed by the sweep, and tried again.
func TestABackupLostToARestartIsTriedAgain(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := t.Context()
	asset, _ := enrolledAsset(t, s, h)
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: "postgres", Host: "h", Port: 5432, Name: "orders"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetBackupSchedule(ctx, BackupSchedule{DatabaseID: db.ID, Enabled: true, Every: "weekly",
		Destination: tunnel.BackupDestServer, KeepLast: 7}, admin); err != nil {
		t.Fatal(err)
	}
	row, err := s.StartBackupPlan(ctx, db.ID, "schedule:"+db.ID, "", tunnel.BackupDestServer, BackupPlan{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE database_backups SET reported_at = now() - interval '1 hour' WHERE id = $1::uuid`, row.ID); err != nil {
		t.Fatal(err)
	}
	a.failLostBackups(ctx)
	if b, _ := s.Backup(ctx, row.ID); b.State != "failed" {
		t.Fatalf("the backup: %+v", b)
	}
	if sc, _ := s.BackupSchedule(ctx, db.ID); sc.RetryAt == nil || sc.Misses != 0 {
		t.Fatalf("the schedule: %+v", sc)
	}
}

// online has the sweep find db's agent connected.
func online(t *testing.T, a *API, db Database) {
	t.Helper()
	if _, err := a.store.pool.Exec(t.Context(), `UPDATE agent_credentials SET tunnel_seen_at = now() WHERE lower(hostname) = lower($1)`,
		db.Hostname); err != nil {
		t.Fatal(err)
	}
	if got, err := a.store.Database(t.Context(), db.ID); err != nil || !got.TunnelConnected {
		t.Fatalf("the agent is not connected: %+v %v", got, err)
	}
}
