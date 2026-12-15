package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidLogGlob(t *testing.T) {
	for _, g := range []string{"/srv/*/logs/*.log", "/opt/app/var/log/*", `D:\apps\shop\logs\*.log`,
		`C:\inetpub\custom-logs\*`} {
		if err := ValidLogGlob(g); err != nil {
			t.Errorf("%s: %v", g, err)
		}
	}
	for _, g := range []string{"", "/*", "/var/*", "/etc/logrotate.d/*", "/srv/app/data/*", "relative/log/*",
		"/srv/../etc/log", "/var/lib/mysql/binlog.*", "/home/me/logs/*", `C:\Windows\System32\LogFiles\*`,
		`C:\log`, "/srv/log\n/x", "/srv/log/[", `C:\ProgramData\Argus\logs\*`} {
		if err := ValidLogGlob(g); err == nil {
			t.Errorf("%q: accepted", g)
		}
	}
}

func TestIsRotated(t *testing.T) {
	for name, want := range map[string]bool{
		"syslog.1": true, "syslog.2.gz": true, "messages-20261101": true, "messages-20261101.gz": true,
		"kern.log.old": true, "x.log.xz": true, "syslog": false, "access.log": false, "dpkg.log": false,
		"app.2026.log": false,
	} {
		if isRotated(name) != want {
			t.Errorf("%s: rotated=%v", name, !want)
		}
	}
}

func TestValidLogRequest(t *testing.T) {
	ok := LogCleanRequest{ID: "run-1", Actions: []LogAction{{Kind: LogActJournal, KeepDays: 28}}}
	if err := validLogRequest(ok); err != nil {
		t.Fatal(err)
	}
	for name, req := range map[string]LogCleanRequest{
		"nothing":        {ID: "x"},
		"unknown kind":   {Actions: []LogAction{{Kind: "shred"}}},
		"bad unit":       {Actions: []LogAction{{Kind: LogActRestart, Unit: "sshd; reboot"}}},
		"init":           {Actions: []LogAction{{Kind: LogActOpenTruncate, PID: 1}}},
		"bad event log":  {Actions: []LogAction{{Kind: LogActEventLogMax, Log: "Microsoft-Windows-Foo", MaxBytes: 1}}},
		"bad path":       {Paths: []string{"/etc/*"}, Actions: []LogAction{{Kind: LogActJournal}}},
		"empty truncate": {Actions: []LogAction{{Kind: LogActTruncate}}},
	} {
		if err := validLogRequest(req); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestStillAsScanned(t *testing.T) {
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	f := LogFile{Bytes: 1000, Modified: at}
	if why := stillAsScanned(f, 1000, at); why != "" {
		t.Error(why)
	}
	if stillAsScanned(f, 1000, at.Add(time.Second)) == "" {
		t.Error("a newer file is not the one scanned")
	}
	if stillAsScanned(f, 1200, at) == "" {
		t.Error("a file 20% bigger is not the one scanned")
	}
}

func TestBoundReport(t *testing.T) {
	r := LogReport{}
	for i := 0; i < 5; i++ {
		it := LogItem{Key: "k"}
		for j := 0; j < maxLogFilesPerItem; j++ {
			it.Files = append(it.Files, LogFile{})
		}
		r.Items = append(r.Items, it)
	}
	boundReport(&r)
	n := 0
	for _, it := range r.Items {
		n += len(it.Files)
	}
	if n != maxLogFilesTotal || r.Items[4].More != maxLogFilesPerItem {
		t.Errorf("listed %d, last item more=%d", n, r.Items[4].More)
	}
}

// fakeLogPlatform stands in for the host in the daemon's tests.
type fakeLogPlatform struct {
	unsupported string
	scans       int
	launched    []string
	running     bool
}

func (f *fakeLogPlatform) supported() string { return f.unsupported }
func (f *fakeLogPlatform) scan(context.Context, LogScanRequest) (LogReport, error) {
	f.scans++
	return LogReport{ScannedAt: time.Now().UTC(), Supported: true}, nil
}
func (f *fakeLogPlatform) launch(_ context.Context, plan, unit string) error {
	f.launched = append(f.launched, plan)
	f.running = true
	return nil
}
func (f *fakeLogPlatform) active(string) bool { return f.running }
func (f *fakeLogPlatform) bootID() string     { return "boot-1" }

func TestLogsDaemonStartsACleanupOnceAndSettlesALostOne(t *testing.T) {
	dir := t.TempDir()
	fp := &fakeLogPlatform{}
	now := time.Now()
	l := &Logs{StateDir: dir, Log: slog.Default(), platform: fp, now: func() time.Time { return now }}
	req := &LogCleanRequest{ID: "run-00000009", Actions: []LogAction{{Kind: LogActJournal, KeepDays: 28}}}
	l.Handle(context.Background(), &LogOrders{Scan: true, Run: req})
	l.Handle(context.Background(), &LogOrders{Scan: true, Run: req})
	if len(fp.launched) != 1 {
		t.Fatalf("launched %d times", len(fp.launched))
	}
	if b := l.Beat(); b.Run == nil || b.Run.State != RunStarting || !b.Supported {
		t.Fatalf("beat = %+v", b)
	}
	if _, err := os.Stat(fp.launched[0]); err != nil {
		t.Errorf("no plan written: %v", err)
	}
	// The helper went away without saying how it ended.
	fp.running = false
	now = now.Add(time.Minute)
	if !l.followRun() {
		t.Fatal("nothing changed")
	}
	b := l.Beat()
	if b.Run.State != RunInterrupted || !strings.Contains(b.Run.Message, "ended before it started cleaning") {
		t.Errorf("run = %+v", b.Run)
	}
	// And a scan is asked for, to show what is still there.
	if l.scanID == "" {
		t.Error("no scan after an interrupted cleanup")
	}
	// A restart reads the same state back.
	l2 := &Logs{StateDir: dir, Log: slog.Default(), platform: fp, now: time.Now}
	if b := l2.Beat(); b.Run == nil || b.Run.ID != req.ID || b.Run.State != RunInterrupted {
		t.Errorf("after restart = %+v", b.Run)
	}
}

func TestLogsDaemonScansWhenAskedAndAnswersOnce(t *testing.T) {
	dir := t.TempDir()
	fp := &fakeLogPlatform{}
	l := &Logs{StateDir: dir, Log: slog.Default(), platform: fp, now: time.Now}
	l.Handle(context.Background(), &LogOrders{Scan: true, ScanID: "scan-1"})
	l.maybeScan(context.Background())
	if fp.scans != 1 {
		t.Fatalf("scans = %d", fp.scans)
	}
	b := l.Beat()
	if b.ScanID != "scan-1" || b.Report == nil {
		t.Fatalf("beat = %+v", b)
	}
	l.Delivered(b)
	l.Handle(context.Background(), &LogOrders{Scan: true, ScanID: "scan-1"})
	l.maybeScan(context.Background())
	if fp.scans != 1 {
		t.Error("an answered scan ran again")
	}
	if b := l.Beat(); b.Report != nil || b.ScanID != "" {
		t.Errorf("a delivered report was sent again: %+v", b)
	}
	// An older control plane: stop scanning.
	l.Handle(context.Background(), nil)
	if l.enabled {
		t.Error("still scanning for a control plane that does not ask")
	}
}

// A removal, an update or a grow changes free space: Logs looks again at
// once rather than at its next six-hourly scan, and only when scans are on.
func TestLogsScanSoonScansOnceOutOfTurn(t *testing.T) {
	fp := &fakeLogPlatform{}
	l := &Logs{StateDir: t.TempDir(), Log: slog.Default(), platform: fp, now: time.Now}
	l.ScanSoon("packages")
	l.maybeScan(context.Background())
	if fp.scans != 0 {
		t.Fatal("scanned for a control plane that does not ask for scans")
	}
	l.Handle(context.Background(), &LogOrders{Scan: true})
	l.maybeScan(context.Background()) // the first, due scan
	first := fp.scans
	l.maybeScan(context.Background())
	if fp.scans != first {
		t.Fatal("scanned again with nothing asked")
	}
	l.ScanSoon("packages")
	l.maybeScan(context.Background())
	if fp.scans != first+1 {
		t.Fatalf("scans = %d, want %d", fp.scans, first+1)
	}
	l.maybeScan(context.Background())
	if fp.scans != first+1 {
		t.Error("an out-of-turn scan ran twice")
	}
}

// fullStateDir makes dir unwritable as a stand-in for a full disk: a file
// where the logs folder should be, and the run file a folder.
func fullStateDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, logsDir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, logsRunFile), 0o700); err != nil {
		t.Fatal(err)
	}
}

// On a full disk the daemon could not write the cleanup's plan, so the
// cleanup that would have freed the disk failed with "cannot prepare the
// cleanup". The plan and the status go to the runtime folder instead, and
// the cleanup starts.
func TestLogsCleanupStartsOnAFullDisk(t *testing.T) {
	dir, spare := t.TempDir(), t.TempDir()
	fullStateDir(t, dir)
	fp := &fakeLogPlatform{}
	now := time.Now()
	l := &Logs{StateDir: dir, RuntimeDir: spare, Log: slog.Default(), platform: fp, now: func() time.Time { return now }}
	req := &LogCleanRequest{ID: "run-0000000a", Actions: []LogAction{{Kind: LogActJournal, KeepDays: 28}}}
	l.Handle(context.Background(), &LogOrders{Scan: true, Run: req})
	if len(fp.launched) != 1 {
		t.Fatalf("not started on a full disk: %+v", l.Beat().Run)
	}
	if !strings.HasPrefix(fp.launched[0], spare) {
		t.Errorf("plan at %s, not in the runtime folder", fp.launched[0])
	}
	var plan LogPlan
	b, err := os.ReadFile(fp.launched[0])
	if err != nil || json.Unmarshal(b, &plan) != nil || plan.RuntimeDir != spare {
		t.Fatalf("plan = %+v, %v", plan, err)
	}
	if st, ok := readLogRun(dir, spare); !ok || st.ID != req.ID || st.State != RunStarting {
		t.Errorf("status not kept on a full disk: %+v", st)
	}
	// The helper writes how it goes the same way, and the daemon follows.
	c := &LogCleaner{Plan: plan, Now: func() time.Time { return now.Add(5 * time.Second) }}
	c.st = LogRunStatus{ID: req.ID, State: RunRunning, Step: "journal", Unit: plan.Unit, StartedAt: now}
	c.save()
	now = now.Add(10 * time.Second)
	if !l.followRun() {
		t.Fatal("the daemon did not see the helper's step")
	}
	if r := l.Beat().Run; r.State != RunRunning || r.Step != "journal" {
		t.Errorf("run = %+v", r)
	}
}

// A cleanup whose status never reached the disk (or whose helper died
// before writing one) stayed "starting" for ever: followRun gave up when
// the file did not hold the run, and every scan and later cleanup waited
// behind it. It is settled once its helper is gone.
func TestLogsSettlesACleanupThatNeverWroteItsStatus(t *testing.T) {
	dir := t.TempDir()
	fp := &fakeLogPlatform{}
	now := time.Now()
	l := &Logs{StateDir: dir, Log: slog.Default(), platform: fp, now: func() time.Time { return now }}
	l.Handle(context.Background(), &LogOrders{Scan: true,
		Run: &LogCleanRequest{ID: "run-0000000b", Actions: []LogAction{{Kind: LogActJournal, KeepDays: 28}}}})
	// An older run's file is what is on disk: this one's was never written.
	old := LogRunStatus{ID: "run-00000001", State: RunDone, At: now.Add(-time.Hour)}
	if err := os.WriteFile(filepath.Join(dir, logsRunFile), mustJSON(old), 0o600); err != nil {
		t.Fatal(err)
	}
	fp.running = false
	now = now.Add(time.Minute)
	if !l.followRun() {
		t.Fatal("a cleanup with no status and no helper was not settled")
	}
	r := l.Beat().Run
	if r.ID != "run-0000000b" || r.State != RunInterrupted || !strings.Contains(r.Message, "before it started cleaning") {
		t.Errorf("run = %+v", r)
	}
	l.maybeScan(context.Background())
	if fp.scans == 0 {
		t.Error("scans are still held back")
	}
}

// A helper that is still there but never finishes is not followed for
// ever either.
func TestLogsSettlesACleanupPastItsDeadline(t *testing.T) {
	dir := t.TempDir()
	fp := &fakeLogPlatform{}
	now := time.Now()
	l := &Logs{StateDir: dir, Log: slog.Default(), platform: fp, now: func() time.Time { return now }}
	l.Handle(context.Background(), &LogOrders{Scan: true,
		Run: &LogCleanRequest{ID: "run-0000000c", Actions: []LogAction{{Kind: LogActJournal, KeepDays: 28}}}})
	now = now.Add(time.Hour)
	l.followRun()
	if r := l.Beat().Run; r.Finished() {
		t.Fatalf("settled a cleanup still inside its hour: %+v", r)
	}
	now = now.Add(logRunDeadline)
	if !l.followRun() {
		t.Fatal("nothing changed past the deadline")
	}
	if r := l.Beat().Run; r.State != RunInterrupted || !strings.Contains(r.Message, "did not finish within") {
		t.Errorf("run = %+v", r)
	}
}

// Why the agent did not act on the last reply rides the logs beat, so the
// console can say why a scan or a cleanup has not started.
func TestLogsBeatSaysWhyOrdersWereRefused(t *testing.T) {
	l := &Logs{StateDir: t.TempDir(), Log: slog.Default(), platform: &fakeLogPlatform{}, now: time.Now}
	l.OrdersRefused("they were issued more than 5m0s ago; check this host's clock")
	if b := l.Beat(); !strings.Contains(b.OrdersRefused, "clock") {
		t.Errorf("beat = %+v", b)
	}
	l.OrdersRefused("")
	if b := l.Beat(); b.OrdersRefused != "" {
		t.Errorf("still refused: %+v", b)
	}
}
