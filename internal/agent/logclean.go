package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

/*
Cleaning log files, from the console.

The agent says what logs use its server's disk, and the console asks it to
free that space: by hand, after an admin saw the exact list, or by a rule
when a disk fills. Two halves, like package updates (packages.go):

  - The daemon decides. It scans every six hours while the console asks it
    to, and when the console asks for a cleanup it writes a plan and starts
    the helper. It reports both on the heartbeat.

  - The helper does the work: `argus-agent logs-scan` and
    `argus-agent logs-clean`, as root, in a transient systemd unit of their
    own (logclean_linux.go). Outside the agent's sandbox, which cannot write
    /var/log and should not; and outside its cgroup, so a cleanup goes on
    when the agent restarts. On Windows the agent already runs as SYSTEM
    with no sandbox, and the helper's work runs in the agent itself.

Argus's claim is that it can prove later who did what on a server, and
wiping logs is the first thing an intruder does to break that claim. So:

  - Login and audit records, the Windows Security log and Argus's own files
    are never touched. The list is compiled in here (protectedLog); the
    console can add to it, never take from it.
  - The console never names a path to delete that the scan did not report.
    The plan is the scan's own list, and the helper checks every file again
    just before it goes: still a regular file, not through a symlink, still
    under the root it was found in, not protected, the same size and age.
    One that changed is skipped and reported, so a stale list never deletes
    the wrong thing.
  - A log still being written is emptied in place, never deleted: a process
    holding a deleted file keeps its space and writes on where nobody sees.
    That goes for an application's own logs under a rule's Also clean too
    (customers.log, sys.log), which the helper empties only while the rule
    still names their path.
  - The journal holds sshd and sudo records too, so a vacuum always keeps at
    least a week of it.
  - The helper reports every file it removed or emptied, with its size and
    modified time; the console keeps that list with the run.

The scan reads names, sizes and dates. It never reads what is in a log.
*/

// LogFile is one file the scan found, as the plan names it back.
type LogFile struct {
	Path     string    `json:"path"`
	Bytes    int64     `json:"bytes"`
	Modified time.Time `json:"modified"`
}

// Log item kinds.
const (
	// LogJournal is the systemd journal; cleaning vacuums it.
	LogJournal = "journal"
	// LogRotated is logrotate's leftovers under /var/log; cleaning deletes
	// the old ones.
	LogRotated = "rotated"
	// LogActive is a log still being written; cleaning empties it.
	LogActive = "active"
	// LogContainer is a container's log; cleaning empties it.
	LogContainer = "container"
	// LogFiles is a set of files, deleted when old: a rule's extra path,
	// and the Windows folders.
	LogFiles = "files"
)

// LogItem is one thing that can be cleaned.
type LogItem struct {
	// Key names the item across scans: "journal", "rotated",
	// "active:<path>", "container:<id>", "path:<glob>", "iis", "winlogs",
	// "temp", "dumps".
	Key    string `json:"key"`
	Kind   string `json:"kind"`
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
	// Root is the folder or file the item is.
	Root  string `json:"root"`
	Mount string `json:"mount,omitempty"`
	Bytes int64  `json:"bytes"`
	Count int    `json:"count"`
	// Oldest and Newest are the files' modified times.
	Oldest *time.Time `json:"oldest,omitempty"`
	Newest *time.Time `json:"newest,omitempty"`
	// Files are the item's files, oldest first, for the kinds cleaned by
	// deleting files. More is how many were left off the list.
	Files []LogFile `json:"files,omitempty"`
	More  int       `json:"more,omitempty"`
	// MinAgeDays is the youngest a file may be to go, whatever a rule says:
	// Windows Temp keeps a week, as programs leave files there they still use.
	MinAgeDays int `json:"min_age_days,omitempty"`
}

// OpenDeleted is a file someone deleted that a process still holds open,
// so its space is not free yet.
type OpenDeleted struct {
	PID     int    `json:"pid"`
	FD      int    `json:"fd"`
	Process string `json:"process"`
	// Unit is the systemd service the process belongs to, when it does.
	Unit  string `json:"unit,omitempty"`
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// ProtectedLog is a group of logs never cleaned, shown so the operator
// knows their size.
type ProtectedLog struct {
	Title  string `json:"title"`
	Detail string `json:"detail"`
	Bytes  int64  `json:"bytes"`
}

// EventLog is a Windows event log.
type EventLog struct {
	Name     string `json:"name"`
	Bytes    int64  `json:"bytes"`
	MaxBytes int64  `json:"max_bytes"`
	// Retain is whether Windows keeps a full log instead of overwriting
	// its oldest events.
	Retain    bool  `json:"retain,omitempty"`
	Protected bool  `json:"protected,omitempty"`
	Records   int64 `json:"records,omitempty"`
}

// LogReport is what the scan found.
type LogReport struct {
	ScannedAt time.Time `json:"scanned_at"`
	// OS is linux or windows.
	OS        string `json:"os"`
	Supported bool   `json:"supported"`
	Reason    string `json:"reason,omitempty"`
	// Error is why the last scan failed; the rest is what the scan before
	// it found.
	Error     string         `json:"error,omitempty"`
	Disks     []Disk         `json:"disks"`
	Items     []LogItem      `json:"items"`
	Open      []OpenDeleted  `json:"open"`
	Protected []ProtectedLog `json:"protected"`
	EventLogs []EventLog     `json:"event_logs,omitempty"`
	// ActiveOver is the size above which a log still being written is
	// reported.
	ActiveOver       int64 `json:"active_over"`
	UTCOffsetMinutes int   `json:"utc_offset_minutes"`
}

// Bounds on a report, which rides a heartbeat.
const (
	maxLogFilesPerItem = 1000
	maxLogFilesTotal   = 4000
	maxLogItems        = 60
	maxOpenDeleted     = 50
	// minOpenDeleted and minContainerLog leave out what is not worth a line.
	minOpenDeleted  = 10 << 20
	minContainerLog = 10 << 20
	// defaultActiveOver is when a log still being written is worth a line.
	defaultActiveOver = 1 << 30
	// minJournalDays is the least of the journal a vacuum keeps: it holds
	// sshd and sudo records too.
	minJournalDays = 7
	minJournalSize = 256 << 20
	// maxKeepTail bounds what an emptied log keeps, held in memory while
	// the file is emptied.
	maxKeepTail = 256 << 20
	// maxManifest bounds what a run reports it removed.
	maxManifest = 5000
)

// LogOrders is what the control plane says about logs on a heartbeat
// reply. Absent from a control plane older than log cleanup: the agent then
// does not scan.
type LogOrders struct {
	// Scan is whether to scan every six hours.
	Scan bool `json:"scan"`
	// ScanID asks for a scan now; the agent reports it back once done.
	ScanID string `json:"scan_id,omitempty"`
	// Paths are extra places to look, as globs: an application's logs
	// outside /var/log.
	Paths []string `json:"paths,omitempty"`
	// Protect are extra globs never cleaned, on top of the built-in list.
	Protect []string `json:"protect,omitempty"`
	// ActiveOverMB is the size above which a log being written is
	// reported; 0 is a gigabyte.
	ActiveOverMB int `json:"active_over_mb,omitempty"`
	// Run is a cleanup the console asked for and the agent has not
	// finished.
	Run *LogCleanRequest `json:"run,omitempty"`
}

// Log cleaning actions.
const (
	// LogActDelete deletes the files named, those still as scanned.
	LogActDelete = "delete"
	// LogActTruncate empties a log still being written, keeping its end.
	LogActTruncate = "truncate"
	// LogActJournal vacuums the journal.
	LogActJournal = "journal"
	// LogActOpenTruncate empties a deleted file a process still holds.
	LogActOpenTruncate = "open_truncate"
	// LogActRestart restarts a service holding deleted files.
	LogActRestart = "restart_unit"
	// LogActEventLogMax raises a Windows event log's maximum size.
	LogActEventLogMax = "eventlog_max"
)

// LogAction is one step of a cleanup.
type LogAction struct {
	Kind string `json:"kind"`
	// Item is the scan's item key the action is for.
	Item string `json:"item"`
	// Files are what to delete, as the scan reported them.
	Files []LogFile `json:"files,omitempty"`
	// KeepDays is the youngest a deleted file may be, and what of the
	// journal to keep.
	KeepDays int `json:"keep_days,omitempty"`
	// Path and Bytes are the file to empty and its size at the scan.
	Path  string `json:"path,omitempty"`
	Bytes int64  `json:"bytes,omitempty"`
	// KeepBytes is how much of an emptied log's end to keep.
	KeepBytes int64 `json:"keep_bytes,omitempty"`
	// MaxBytes is the journal's size to vacuum to, or an event log's new
	// maximum.
	MaxBytes int64  `json:"max_bytes,omitempty"`
	PID      int    `json:"pid,omitempty"`
	FD       int    `json:"fd,omitempty"`
	Unit     string `json:"unit,omitempty"`
	// Log is a Windows event log's name.
	Log string `json:"log,omitempty"`
}

// LogCleanRequest is a cleanup the console asked for.
type LogCleanRequest struct {
	ID      string      `json:"id"`
	Actions []LogAction `json:"actions"`
	// Paths and Protect are the rule's extra globs, so the helper knows
	// where a file of a path item may be, and what else not to touch.
	Paths   []string `json:"paths,omitempty"`
	Protect []string `json:"protect,omitempty"`
}

// LogRemoved is one line of what a cleanup did.
type LogRemoved struct {
	Path     string    `json:"path"`
	Action   string    `json:"action"` // deleted, truncated, vacuumed, emptied, restarted, resized
	Bytes    int64     `json:"bytes"`
	After    int64     `json:"after,omitempty"`
	Modified time.Time `json:"modified,omitempty"`
}

// LogSkipped is a file the cleanup left alone, and why.
type LogSkipped struct {
	Path string `json:"path"`
	Why  string `json:"why"`
}

// LogRunStatus is what the agent says about a cleanup, on every heartbeat
// until the console has it.
type LogRunStatus struct {
	ID      string `json:"id"`
	State   string `json:"state"`
	Step    string `json:"step,omitempty"`
	Message string `json:"message,omitempty"`
	// Freed is what the cleanup gave back, by the files' sizes.
	Freed      int64        `json:"freed"`
	Removed    []LogRemoved `json:"removed,omitempty"`
	More       int          `json:"more,omitempty"`
	Skipped    []LogSkipped `json:"skipped,omitempty"`
	Unit       string       `json:"unit,omitempty"`
	BootID     string       `json:"boot_id,omitempty"`
	StartedAt  time.Time    `json:"started_at"`
	FinishedAt time.Time    `json:"finished_at,omitempty"`
	At         time.Time    `json:"at"`
}

// Finished reports whether the cleanup has reached an end.
func (s LogRunStatus) Finished() bool {
	switch s.State {
	case RunDone, RunFailed, RunInterrupted:
		return true
	}
	return false
}

// LogScanRequest is what the scan is handed.
type LogScanRequest struct {
	StateDir   string   `json:"state_dir"`
	Paths      []string `json:"paths,omitempty"`
	Protect    []string `json:"protect,omitempty"`
	ActiveOver int64    `json:"active_over,omitempty"`
}

// LogPlan is what the cleaning helper is handed.
type LogPlan struct {
	LogCleanRequest
	StateDir string `json:"state_dir"`
	// RuntimeDir is where the helper says how it goes when StateDir cannot
	// be written: the agent's runtime folder, in memory (logRunSpare).
	RuntimeDir string `json:"runtime_dir,omitempty"`
	Unit       string `json:"unit"`
}

const (
	logsDir        = "logs"
	logsReportFile = "logs.json"
	logsRunFile    = "logs-run.json"
	// logScanEvery is how often the agent scans.
	logScanEvery    = 6 * time.Hour
	logScanRetry    = 30 * time.Minute
	logScanTimeout  = 10 * time.Minute
	logCleanTimeout = time.Hour
	// logRunDeadline is the longest the daemon follows a cleanup: the
	// helper's own hour, and time for it to say how it ended. A cleanup
	// still unfinished then is settled as interrupted, so it cannot hold
	// back scans and later cleanups for ever.
	logRunDeadline = logCleanTimeout + 10*time.Minute
)

// logPlatform is the part of log cleanup that depends on the host.
type logPlatform interface {
	// supported says why logs cannot be cleaned from the console here, or
	// "" when they can.
	supported() string
	// scan runs the scan and returns its report.
	scan(ctx context.Context, req LogScanRequest) (LogReport, error)
	// launch starts the helper for a cleanup and returns without waiting.
	launch(ctx context.Context, planPath, unit string) error
	// active reports whether the helper is still running.
	active(unit string) bool
	bootID() string
}

// Logs is the daemon's half of log cleanup.
type Logs struct {
	StateDir string
	Log      *slog.Logger
	// Changed is called when there is something new to report.
	Changed func()
	// RunEnded is called once a cleanup finishes, so what it changed (free
	// space, above all) is read again elsewhere too.
	RunEnded func()

	// RuntimeDir is the agent's runtime folder (/run/argus), in memory. A
	// cleanup's plan and status go there when StateDir cannot be written:
	// a full disk is when a cleanup is needed most. "" is none.
	RuntimeDir string

	platform logPlatform
	now      func() time.Time

	mu         sync.Mutex
	enabled    bool
	orders     LogOrders
	report     *LogReport
	sent       time.Time
	scanning   bool
	lastTry    time.Time
	scanID     string
	scanDone   string
	answered   string
	run        LogRunStatus
	loaded     bool
	lastChange time.Time
	refused    string
}

// NewLogs builds the daemon's half for this host. executable is the agent
// binary the helper runs from.
func NewLogs(stateDir, executable string, log *slog.Logger) *Logs {
	if log == nil {
		log = slog.Default()
	}
	return &Logs{StateDir: stateDir, Log: log, RuntimeDir: runtimeDir(),
		platform: hostLogPlatform(executable, stateDir), now: time.Now}
}

// runtimeDir is the agent's runtime folder: systemd's RUNTIME_DIRECTORY
// (RuntimeDirectory=argus in the unit), or /run/argus. "" off Linux.
func runtimeDir() string {
	if runtime.GOOS != "linux" {
		return ""
	}
	if d, _, _ := strings.Cut(os.Getenv("RUNTIME_DIRECTORY"), ":"); d != "" {
		return d
	}
	return "/run/argus"
}

// OrdersRefused says why the agent did not act on the control plane's last
// reply, "" when it did. It rides the logs part of the heartbeat, so the
// console can say why a scan or a cleanup it asked for has not started.
func (l *Logs) OrdersRefused(why string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refused = why
}

// LogBeat is what rides the heartbeat.
type LogBeat struct {
	Supported bool          `json:"supported"`
	Reason    string        `json:"reason,omitempty"`
	Report    *LogReport    `json:"report,omitempty"`
	ScanID    string        `json:"scan_id,omitempty"`
	Scanning  bool          `json:"scanning,omitempty"`
	Run       *LogRunStatus `json:"run,omitempty"`
	// OrdersRefused is why the agent's last heartbeat reply was not acted
	// on: nothing the console asked for starts until it is.
	OrdersRefused string `json:"orders_refused,omitempty"`
}

// Beat is what to put on the next heartbeat.
func (l *Logs) Beat() LogBeat {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadLocked()
	b := LogBeat{Scanning: l.scanning, ScanID: l.scanDone, OrdersRefused: l.refused}
	if reason := l.platform.supported(); reason != "" {
		b.Reason = reason
	} else {
		b.Supported = true
	}
	if l.report != nil && l.report.ScannedAt.After(l.sent) {
		r := *l.report
		b.Report = &r
	}
	if l.run.ID != "" {
		r := l.run
		b.Run = &r
	}
	return b
}

// Delivered says a heartbeat carrying b reached the control plane.
func (l *Logs) Delivered(b LogBeat) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if b.Report != nil && b.Report.ScannedAt.After(l.sent) {
		l.sent = b.Report.ScannedAt
	}
	if b.ScanID != "" && b.ScanID == l.scanDone {
		l.scanDone = ""
	}
}

// Handle acts on what the control plane said on a heartbeat reply. o is nil
// from a control plane older than log cleanup.
func (l *Logs) Handle(ctx context.Context, o *LogOrders) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadLocked()
	if o == nil {
		l.enabled = false
		return
	}
	l.enabled = o.Scan
	l.orders = LogOrders{Paths: o.Paths, Protect: o.Protect, ActiveOverMB: o.ActiveOverMB}
	if o.ScanID != "" && o.ScanID != l.scanID && o.ScanID != l.scanDone && o.ScanID != l.answered {
		l.scanID = o.ScanID
	}
	if o.Run != nil {
		l.startLocked(ctx, *o.Run)
	}
}

var reLogUnit = regexp.MustCompile(`^[A-Za-z0-9@._:\\-]{1,200}\.service$`)

// startLocked starts a cleanup the console asked for, once.
func (l *Logs) startLocked(ctx context.Context, req LogCleanRequest) {
	if req.ID == l.run.ID {
		return
	}
	if !reRunID.MatchString(req.ID) {
		l.Log.Error("logs: refusing a cleanup with a malformed id")
		return
	}
	if l.run.ID != "" && !l.run.Finished() {
		l.Log.Warn("logs: a cleanup was asked for while another is going; it waits",
			"going", l.run.ID, "asked", req.ID)
		return
	}
	now := l.now().UTC()
	st := LogRunStatus{ID: req.ID, StartedAt: now, At: now}
	fail := func(msg string) {
		st.State, st.Message, st.FinishedAt = RunFailed, msg, now
		l.setRunLocked(st)
	}
	if reason := l.platform.supported(); reason != "" {
		fail(reason)
		return
	}
	if err := validLogRequest(req); err != nil {
		fail(err.Error())
		return
	}
	short := strings.ReplaceAll(req.ID, "-", "")
	if len(short) > 12 {
		short = short[:12]
	}
	unit := "argus-logclean-" + short
	// The plan goes to the runtime folder when the disk is full: the
	// cleanup is what frees it.
	planPath, err := writeSpare(l.StateDir, l.RuntimeDir, "plan-"+req.ID+".json",
		mustJSON(LogPlan{LogCleanRequest: req, StateDir: l.StateDir, RuntimeDir: l.RuntimeDir, Unit: unit}))
	if err != nil {
		fail("cannot prepare the cleanup: " + err.Error())
		return
	}
	st.State, st.Step, st.Message, st.Unit, st.BootID = RunStarting, "starting", "starting", unit, l.platform.bootID()
	l.setRunLocked(st)
	if err := l.platform.launch(ctx, planPath, unit); err != nil {
		st.Unit = ""
		fail("cannot start the cleanup: " + err.Error())
		return
	}
	l.Log.Info("logs: cleanup started", "id", req.ID, "actions", len(req.Actions), "unit", unit)
}

// validLogRequest checks the shape of a request before anything starts.
// Where a file may be is checked again by the helper, file by file.
func validLogRequest(req LogCleanRequest) error {
	if len(req.Actions) == 0 {
		return fmt.Errorf("nothing to clean was named")
	}
	if len(req.Actions) > 200 {
		return fmt.Errorf("too many things to clean at once")
	}
	for _, g := range append(append([]string{}, req.Paths...), req.Protect...) {
		if err := ValidLogGlob(g); err != nil {
			return err
		}
	}
	files := 0
	for _, a := range req.Actions {
		switch a.Kind {
		case LogActDelete:
			files += len(a.Files)
			if a.KeepDays < 0 {
				return fmt.Errorf("keep days cannot be negative")
			}
		case LogActTruncate:
			if a.Path == "" || a.KeepBytes < 0 {
				return fmt.Errorf("a log to empty needs its path")
			}
		case LogActJournal:
		case LogActOpenTruncate:
			if a.PID <= 1 || a.FD < 0 {
				return fmt.Errorf("an open file to empty needs its process")
			}
		case LogActRestart:
			if !reLogUnit.MatchString(a.Unit) {
				return fmt.Errorf("%q is not a service", a.Unit)
			}
		case LogActEventLogMax:
			if !eventLogNames[a.Log] || a.MaxBytes <= 0 {
				return fmt.Errorf("%q is not an event log Argus resizes", a.Log)
			}
		default:
			return fmt.Errorf("%q is not a way to clean", a.Kind)
		}
	}
	if files > maxLogFilesTotal*2 {
		return fmt.Errorf("too many files at once")
	}
	return nil
}

// eventLogNames are the Windows event logs Argus reads and may resize.
var eventLogNames = map[string]bool{"Application": true, "System": true, "Security": true, "Setup": true}

func (l *Logs) setRunLocked(st LogRunStatus) {
	l.run = st
	if err := saveLogRun(l.StateDir, l.RuntimeDir, st); err != nil {
		l.Log.Error("logs: cannot keep the cleanup's state", "error", err)
	}
	l.lastChange = l.now()
}

// writeSpare writes a helper's file under stateDir, or under spare when
// stateDir cannot take it (a full disk), and returns where it went.
func writeSpare(stateDir, spare, name string, b []byte) (string, error) {
	p := filepath.Join(stateDir, logsDir, name)
	err := writeFileAtomic(p, b, 0o600)
	if err == nil || spare == "" {
		return p, err
	}
	q := filepath.Join(spare, logsDir, name)
	if err2 := writeFileAtomic(q, b, 0o600); err2 != nil {
		return p, err
	}
	return q, nil
}

// saveLogRun keeps a cleanup's status in the state folder, or in the
// runtime folder when the state folder cannot be written. The daemon reads
// whichever is newer (readLogRun), so a cleanup on a full disk is followed
// from its first step, not lost until it has freed some room.
func saveLogRun(stateDir, spare string, st LogRunStatus) error {
	b := mustJSON(st)
	err := writeFileAtomic(filepath.Join(stateDir, logsRunFile), b, 0o600)
	if spare == "" {
		return err
	}
	q := filepath.Join(spare, logsDir, logsRunFile)
	if err == nil {
		_ = os.Remove(q)
		return nil
	}
	if err2 := writeFileAtomic(q, b, 0o600); err2 != nil {
		return err
	}
	return nil
}

// readLogRun reads the newest status saveLogRun kept.
func readLogRun(stateDir, spare string) (LogRunStatus, bool) {
	var (
		best LogRunStatus
		ok   bool
	)
	paths := []string{filepath.Join(stateDir, logsRunFile)}
	if spare != "" {
		paths = append(paths, filepath.Join(spare, logsDir, logsRunFile))
	}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var st LogRunStatus
		if json.Unmarshal(b, &st) != nil || st.ID == "" {
			continue
		}
		if !ok || st.At.After(best.At) {
			best, ok = st, true
		}
	}
	return best, ok
}

// loadLocked reads what an earlier agent left.
func (l *Logs) loadLocked() {
	if l.loaded {
		return
	}
	l.loaded = true
	if st, ok := readLogRun(l.StateDir, l.RuntimeDir); ok {
		l.run = st
	}
	if b, err := os.ReadFile(filepath.Join(l.StateDir, logsReportFile)); err == nil {
		var r LogReport
		if json.Unmarshal(b, &r) == nil {
			l.report = &r
		}
	}
}

// Watch follows a cleanup and scans when it is time. It returns when ctx
// ends.
func (l *Logs) Watch(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		l.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (l *Logs) tick(ctx context.Context) {
	if l.followRun() {
		l.changed()
		l.mu.Lock()
		ended := l.run.Finished()
		l.mu.Unlock()
		if ended && l.RunEnded != nil {
			l.RunEnded()
		}
	}
	l.maybeScan(ctx)
}

// ScanSoon asks for a scan at the next look, out of turn: something else
// just changed the disks (a cleanup freed space, a removal or an update
// added or took files), and the six-hour scan would show the old figures
// until then. why names it in the scan's id. Nothing when scans are off or
// one is already asked for.
func (l *Logs) ScanSoon(why string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.enabled && l.scanID == "" {
		l.scanID = "after-" + why
	}
}

func (l *Logs) changed() {
	if l.Changed != nil {
		l.Changed()
	}
}

// followRun reads the cleanup's state from the helper's file, and settles
// one whose helper is gone, or that has gone on past logRunDeadline. It
// reports whether anything changed.
//
// Every way a cleanup can stop being heard from ends it here. One that
// stayed unfinished for ever held back every scan after it (maybeScan does
// not scan during a cleanup) and every later cleanup (startLocked waits for
// it), and the console showed both waiting with no end.
func (l *Logs) followRun() bool {
	l.mu.Lock()
	l.loadLocked()
	cur := l.run
	l.mu.Unlock()
	if cur.ID == "" || cur.Finished() {
		return false
	}
	disk, ok := readLogRun(l.StateDir, l.RuntimeDir)
	if !ok || disk.ID != cur.ID {
		// The helper has not written yet, or nothing could be written: go
		// by what the daemon knows.
		disk = cur
	}
	now := l.now().UTC()
	if why := l.settle(disk, now); why != "" {
		disk.State, disk.Step, disk.Message, disk.At, disk.FinishedAt = RunInterrupted, "", why, now, now
		if err := saveLogRun(l.StateDir, l.RuntimeDir, disk); err != nil {
			l.Log.Error("logs: cannot keep the cleanup's state", "error", err)
		}
		l.mu.Lock()
		if l.scanID == "" {
			l.scanID = "after-" + disk.ID
		}
		l.mu.Unlock()
		l.Log.Warn("logs: cleanup settled without its helper", "id", disk.ID, "why", why)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if disk.At.Equal(l.run.At) && disk.State == l.run.State {
		return false
	}
	if !disk.Finished() && l.now().Sub(l.lastChange) < 3*time.Second {
		l.run = disk
		return false
	}
	l.run = disk
	l.lastChange = l.now()
	if disk.Finished() {
		// The helper scanned again once it was done.
		if b, err := os.ReadFile(filepath.Join(l.StateDir, logsReportFile)); err == nil {
			var r LogReport
			if json.Unmarshal(b, &r) == nil && (l.report == nil || r.ScannedAt.After(l.report.ScannedAt)) {
				l.report = &r
			}
		}
	}
	return true
}

// settle says why an unfinished cleanup is over, or "" while it goes on.
func (l *Logs) settle(st LogRunStatus, now time.Time) string {
	if st.Finished() {
		return ""
	}
	if !st.StartedAt.IsZero() && now.Sub(st.StartedAt) > logRunDeadline {
		return fmt.Sprintf("the cleanup did not finish within %s, so Argus stopped waiting for it; "+
			"what it removed is listed, and a scan shows what is still there", logRunDeadline.Round(time.Minute))
	}
	if st.Unit == "" || l.platform.active(st.Unit) || now.Sub(st.StartedAt) <= 10*time.Second {
		return ""
	}
	if st.BootID != "" && st.BootID != l.platform.bootID() {
		return "the server restarted during the cleanup; what it removed is listed, the rest is still there"
	}
	if st.State == RunStarting {
		return "the cleanup's helper ended before it started cleaning; nothing was removed. " +
			"The agent's log (journalctl -u argus-agent) says why"
	}
	return "the cleanup stopped before it finished; what it removed is listed, the rest is still there"
}

// maybeScan scans when the console asked for it now, or when it is time.
func (l *Logs) maybeScan(ctx context.Context) {
	l.mu.Lock()
	running := l.run.ID != "" && !l.run.Finished()
	due := l.enabled && (l.report == nil || l.now().Sub(l.report.ScannedAt) >= logScanEvery)
	if l.report != nil && l.report.Error != "" && l.enabled {
		due = l.now().Sub(l.lastTry) >= logScanRetry
	} else if due && l.now().Sub(l.lastTry) < logScanRetry {
		due = false
	}
	asked := l.scanID
	unsupported := l.platform.supported() != ""
	if l.scanning || running || (!due && asked == "") || unsupported {
		if asked != "" && unsupported {
			l.scanDone, l.scanID, l.answered = asked, "", asked
		}
		l.mu.Unlock()
		return
	}
	l.scanning, l.lastTry = true, l.now()
	o := l.orders
	l.mu.Unlock()
	l.changed()

	req := LogScanRequest{StateDir: l.StateDir, Paths: o.Paths, Protect: o.Protect,
		ActiveOver: int64(o.ActiveOverMB) << 20}
	cctx, cancel := context.WithTimeout(ctx, logScanTimeout)
	r, err := l.platform.scan(cctx, req)
	cancel()

	l.mu.Lock()
	l.scanning = false
	if err != nil {
		prev := LogReport{Supported: true, Disks: []Disk{}, Items: []LogItem{}, Open: []OpenDeleted{},
			Protected: []ProtectedLog{}}
		if l.report != nil {
			prev = *l.report
		}
		prev.Error, prev.ScannedAt = err.Error(), l.now().UTC()
		r = prev
		l.Log.Warn("logs: scan failed", "error", err)
	}
	l.report = &r
	if err := writeFileAtomic(filepath.Join(l.StateDir, logsReportFile), mustJSON(r), 0o600); err != nil {
		l.Log.Error("logs: cannot keep the report", "error", err)
	}
	if asked != "" && l.scanID == asked {
		l.scanDone, l.scanID, l.answered = asked, "", asked
	}
	l.mu.Unlock()
	l.changed()
}
