package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gsoultan/caduceus"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Backups and restores of a database: the rows. The jobs that fill them are in
backup_jobs.go, the routes in backup_routes.go. Design and mockups:
plans/db-backup-restore in the project files.
*/

// BackupSchedule is when a database is backed up and what is kept.
type BackupSchedule struct {
	DatabaseID string `json:"databaseId"`
	Enabled    bool   `json:"enabled"`
	// Every is hourly, daily or weekly; AtHour and AtMinute the time of day
	// (control plane time), Weekday 0 = Sunday for weekly.
	Every       string `json:"every"`
	AtHour      int    `json:"atHour"`
	AtMinute    int    `json:"atMinute"`
	Weekday     int    `json:"weekday"`
	Destination string `json:"destination"`
	// TargetID is the backup destination for the copy that is not on the
	// server; empty is the control plane's storage.
	TargetID string `json:"targetId"`
	// Selection makes the scheduled fulls selective (Postgres logical
	// fulls only); nil backs up the whole database.
	Selection *tunnel.BackupSelection `json:"selection,omitempty"`
	// NamePattern is what the copy that leaves the server is called
	// (backup_name.go); "" is Argus's own naming.
	NamePattern string     `json:"namePattern"`
	KeepLast    int        `json:"keepLast"`
	KeepDays    int        `json:"keepDays"`
	NextRunAt   *time.Time `json:"nextRunAt,omitempty"`
	// Misses is scheduled runs in a row that produced no backup: missed,
	// or started and failed.
	Misses    int       `json:"misses"`
	UpdatedBy string    `json:"updatedBy"`
	UpdatedAt time.Time `json:"updatedAt"`
	// TestEvery is when the newest backup is test-restored: off, after
	// (every scheduled backup), daily or weekly, at TestHour:TestMinute on
	// TestWeekday. TestChecks are the admin's own checks.
	TestEvery     string             `json:"testEvery"`
	TestHour      int                `json:"testHour"`
	TestMinute    int                `json:"testMinute"`
	TestWeekday   int                `json:"testWeekday"`
	TestNextAt    *time.Time         `json:"testNextAt,omitempty"`
	TestChecks    []tunnel.TestCheck `json:"testChecks"`
	TestOverdueAt *time.Time         `json:"-"`
	// VerifyAll verifies, with each scheduled test, every kept backup not
	// verified within the test interval; Integrity checks the live
	// database for corruption then too (backup_verify.go).
	VerifyAll bool `json:"verifyAll"`
	Integrity bool `json:"integrity"`
	// DiffEvery and IncrEvery are the differential and incremental
	// rhythms (off, hourly, daily, weekly), each at its own time. Either
	// on makes the scheduled fulls whole-server (physical) backups, the
	// only kind they can build on. When two fall due together the full
	// wins, then the differential.
	DiffEvery   string     `json:"diffEvery"`
	DiffHour    int        `json:"diffHour"`
	DiffMinute  int        `json:"diffMinute"`
	DiffWeekday int        `json:"diffWeekday"`
	DiffNextAt  *time.Time `json:"diffNextAt,omitempty"`
	IncrEvery   string     `json:"incrEvery"`
	IncrHour    int        `json:"incrHour"`
	IncrMinute  int        `json:"incrMinute"`
	IncrWeekday int        `json:"incrWeekday"`
	IncrNextAt  *time.Time `json:"incrNextAt,omitempty"`
	// RetryAt is when the last scheduled backup, which failed on the way,
	// is tried again, and Retries how often it has been (backup_stream.go).
	RetryAt   *time.Time `json:"retryAt,omitempty"`
	Retries   int        `json:"retries"`
	retryKind string
	// Exists says a row was saved; the zero schedule is what the console
	// shows before one is.
	Exists bool `json:"exists"`
}

// DefaultBackupSchedule is what a database has before anyone sets one:
// nothing scheduled, nightly at two when they do.
func DefaultBackupSchedule(dbID string) BackupSchedule {
	return BackupSchedule{DatabaseID: dbID, Enabled: false, Every: "daily", AtHour: 2,
		Destination: tunnel.BackupDestServer, KeepLast: 14,
		TestEvery: "weekly", TestHour: 4, TestWeekday: 0, TestChecks: []tunnel.TestCheck{}, VerifyAll: true,
		DiffEvery: "off", DiffHour: 2, IncrEvery: "off", IncrHour: 2}
}

// Chains says the schedule takes differentials or incrementals, and so
// fulls they can build on: whole-server on Postgres, ordinary (not
// copy-only) on SQL Server.
func (b BackupSchedule) Chains() bool {
	return (b.DiffEvery != "" && b.DiffEvery != "off") || (b.IncrEvery != "" && b.IncrEvery != "off")
}

// TakesLog says the schedule takes incrementals, which on SQL Server are
// log backups.
func (b BackupSchedule) TakesLog() bool { return b.IncrEvery != "" && b.IncrEvery != "off" }

// FullPlan is what a scheduled full of an engine's database is.
func (b BackupSchedule) FullPlan(engine string) BackupPlan {
	if b.Chains() {
		return BackupPlan{Kind: tunnel.BackupKindFull, Format: tunnel.ChainFormat(engine)}
	}
	return BackupPlan{Kind: tunnel.BackupKindFull, Format: tunnel.BackupFormatLogical}
}

// rhythm is the schedule of one kind, as a full-only schedule.
func (b BackupSchedule) rhythm(kind string) (BackupSchedule, bool) {
	switch kind {
	case tunnel.BackupKindDifferential:
		return BackupSchedule{Every: b.DiffEvery, AtHour: b.DiffHour, AtMinute: b.DiffMinute, Weekday: b.DiffWeekday},
			b.DiffEvery != "" && b.DiffEvery != "off"
	case tunnel.BackupKindIncremental:
		return BackupSchedule{Every: b.IncrEvery, AtHour: b.IncrHour, AtMinute: b.IncrMinute, Weekday: b.IncrWeekday},
			b.IncrEvery != "" && b.IncrEvery != "off"
	}
	return b, true
}

// KindNextRun is when kind next runs after now; nil when it is off.
func (b BackupSchedule) KindNextRun(kind string, now time.Time) *time.Time {
	r, on := b.rhythm(kind)
	if !on || !b.Enabled {
		return nil
	}
	t := r.NextRun(now)
	return &t
}

// DueKind is the kind of backup due at now: the full before the
// differential before the incremental; "" when none is.
func (b BackupSchedule) DueKind(now time.Time) (string, *time.Time) {
	for _, k := range []struct {
		kind string
		at   *time.Time
	}{{tunnel.BackupKindFull, b.NextRunAt}, {tunnel.BackupKindDifferential, b.DiffNextAt},
		{tunnel.BackupKindIncremental, b.IncrNextAt}} {
		if k.at != nil && !k.at.After(now) {
			return k.kind, k.at
		}
	}
	return "", nil
}

func (b *BackupSchedule) validate() error {
	switch b.Every {
	case "hourly", "daily", "weekly":
	default:
		return ErrInvalidDatabase{"every must be hourly, daily or weekly"}
	}
	if b.AtHour < 0 || b.AtHour > 23 || b.AtMinute < 0 || b.AtMinute > 59 || b.Weekday < 0 || b.Weekday > 6 {
		return ErrInvalidDatabase{"the time of day is out of range"}
	}
	switch b.Destination {
	case tunnel.BackupDestServer, tunnel.BackupDestControl, tunnel.BackupDestBoth:
	default:
		return ErrInvalidDatabase{"destination must be server, control or both"}
	}
	if b.KeepLast < 1 || b.KeepLast > 1000 || b.KeepDays < 0 || b.KeepDays > 3650 {
		return ErrInvalidDatabase{"keep the last 1 to 1000 runs, and 0 to 3650 days"}
	}
	switch b.TestEvery {
	case "off", "daily", "weekly":
	case "after":
		if b.Every == "hourly" {
			return ErrInvalidDatabase{"a test restore after every hourly backup would never finish; test daily or weekly"}
		}
	default:
		return ErrInvalidDatabase{"test restores run off, after every backup, daily or weekly"}
	}
	if b.TestHour < 0 || b.TestHour > 23 || b.TestMinute < 0 || b.TestMinute > 59 || b.TestWeekday < 0 || b.TestWeekday > 6 {
		return ErrInvalidDatabase{"the test restore's time of day is out of range"}
	}
	for _, r := range []struct {
		what                  string
		every                 *string
		hour, minute, weekday int
	}{{"differential", &b.DiffEvery, b.DiffHour, b.DiffMinute, b.DiffWeekday},
		{"incremental", &b.IncrEvery, b.IncrHour, b.IncrMinute, b.IncrWeekday}} {
		if *r.every == "" {
			*r.every = "off"
		}
		switch *r.every {
		case "off", "hourly", "daily", "weekly":
		default:
			return ErrInvalidDatabase{r.what + " backups run off, hourly, daily or weekly"}
		}
		if r.hour < 0 || r.hour > 23 || r.minute < 0 || r.minute > 59 || r.weekday < 0 || r.weekday > 6 {
			return ErrInvalidDatabase{"the " + r.what + " backup's time of day is out of range"}
		}
	}
	if err := ValidBackupNamePattern(b.NamePattern); err != nil {
		return ErrInvalidDatabase{err.Error()}
	}
	if !b.Selection.Empty() {
		if err := b.Selection.Validate(); err != nil {
			return ErrInvalidDatabase{err.Error()}
		}
		b.Selection = b.Selection.Normal()
		if b.DiffEvery != "off" || b.IncrEvery != "off" {
			return ErrInvalidDatabase{"a schedule that backs up only some of the database takes full backups; turn differentials and incrementals off, or back up the whole database"}
		}
		if b.TestEvery != "off" && !b.Selection.Testable() {
			return ErrInvalidDatabase{"test restores check the whole database, or everything but the tables left out; turn them off, or exclude tables instead of picking"}
		}
	} else {
		b.Selection = nil
	}
	if b.TestChecks == nil {
		b.TestChecks = []tunnel.TestCheck{}
	}
	for i := range b.TestChecks {
		b.TestChecks[i].Name = strings.TrimSpace(b.TestChecks[i].Name)
		b.TestChecks[i].SQL = strings.TrimSpace(b.TestChecks[i].SQL)
	}
	if err := tunnel.ValidateTestChecks(b.TestChecks); err != nil {
		return ErrInvalidDatabase{err.Error()}
	}
	return nil
}

// TestNextRun is when the next scheduled test restore is due after now;
// nil when tests are off or follow each backup.
func (b BackupSchedule) TestNextRun(now time.Time) *time.Time {
	switch b.TestEvery {
	case "daily", "weekly":
		every := map[string]string{"daily": "daily", "weekly": "weekly"}[b.TestEvery]
		t := BackupSchedule{Every: every, AtHour: b.TestHour, AtMinute: b.TestMinute, Weekday: b.TestWeekday}.NextRun(now)
		return &t
	}
	return nil
}

// TestInterval is how often a test should pass, for the overdue alert;
// zero when tests are off.
func (b BackupSchedule) TestInterval() time.Duration {
	switch b.TestEvery {
	case "daily":
		return 24 * time.Hour
	case "weekly":
		return 7 * 24 * time.Hour
	case "after":
		if b.Every == "weekly" {
			return 7 * 24 * time.Hour
		}
		return 24 * time.Hour
	}
	return 0
}

// DescribeTests is the test schedule in the console's words.
func (b BackupSchedule) DescribeTests() string {
	at := fmt.Sprintf("%02d:%02d", b.TestHour, b.TestMinute)
	switch b.TestEvery {
	case "after":
		return "after every scheduled backup"
	case "daily":
		return "every day at " + at
	case "weekly":
		return "every " + time.Weekday(b.TestWeekday).String() + " at " + at
	}
	return "off"
}

// NextRun is the first time after now the schedule fires.
func (b BackupSchedule) NextRun(now time.Time) time.Time {
	now = now.Local()
	switch b.Every {
	case "hourly":
		t := time.Date(now.Year(), now.Month(), now.Day(), now.Hour(), b.AtMinute, 0, 0, now.Location())
		if !t.After(now) {
			t = t.Add(time.Hour)
		}
		return t
	case "weekly":
		t := time.Date(now.Year(), now.Month(), now.Day(), b.AtHour, b.AtMinute, 0, 0, now.Location())
		for int(t.Weekday()) != b.Weekday || !t.After(now) {
			t = t.AddDate(0, 0, 1)
		}
		return t
	}
	t := time.Date(now.Year(), now.Month(), now.Day(), b.AtHour, b.AtMinute, 0, 0, now.Location())
	if !t.After(now) {
		t = t.AddDate(0, 0, 1)
	}
	return t
}

// Describe is the schedule in the console's words.
func (b BackupSchedule) Describe() string {
	if !b.Enabled {
		return "not scheduled"
	}
	out := describeRhythm(b)
	if b.Chains() {
		out = "full " + out
		if r, on := b.rhythm(tunnel.BackupKindDifferential); on {
			out += ", differential " + describeRhythm(r)
		}
		if r, on := b.rhythm(tunnel.BackupKindIncremental); on {
			out += ", incremental " + describeRhythm(r)
		}
	}
	return out
}

func describeRhythm(b BackupSchedule) string {
	at := fmt.Sprintf("%02d:%02d", b.AtHour, b.AtMinute)
	switch b.Every {
	case "hourly":
		return fmt.Sprintf("every hour at :%02d", b.AtMinute)
	case "weekly":
		return "every " + time.Weekday(b.Weekday).String() + " at " + at
	}
	return "every day at " + at
}

// DatabaseBackup is one backup, running or kept.
type DatabaseBackup struct {
	ID          string `json:"id"`
	DatabaseID  string `json:"databaseId"`
	StartedBy   string `json:"startedBy"`
	Reason      string `json:"reason"`
	State       string `json:"state"`
	Stage       string `json:"stage"`
	Detail      string `json:"detail"`
	Error       string `json:"error"`
	Destination string `json:"destination"`
	// TargetID is the backup destination holding the copy that is not on
	// the server; empty is the control plane's storage.
	TargetID      string     `json:"targetId"`
	OnServer      bool       `json:"onServer"`
	OnControl     bool       `json:"onControl"`
	Bytes         int64      `json:"bytes"`
	SHA256        string     `json:"sha256"`
	KeyID         string     `json:"keyId"`
	ServerVersion string     `json:"serverVersion"`
	DumpVersion   string     `json:"dumpVersion"`
	Verified      bool       `json:"verified"`
	Pinned        bool       `json:"pinned"`
	StartedAt     time.Time  `json:"startedAt"`
	FinishedAt    *time.Time `json:"finishedAt,omitempty"`
	ReportedAt    time.Time  `json:"reportedAt"`
	// Kind is full, differential or incremental; Format logical (pg_dump of
	// the one database) or physical (the whole server). BaseID is the
	// backup this one builds on, ChainID the full that starts its chain;
	// both empty for a backup that builds on nothing and predates chains.
	// Note says why the backup is not the kind that was asked for.
	Kind    string `json:"kind"`
	Format  string `json:"format"`
	BaseID  string `json:"baseId"`
	ChainID string `json:"chainId"`
	Note    string `json:"note"`
	// Selection is what a selective backup holds; nil is the whole
	// database (tunnel/backup_selection.go).
	Selection *tunnel.BackupSelection `json:"selection,omitempty"`
	// FileName is the name the schedule's pattern gave the copy off the
	// server; "" is Argus's own naming.
	FileName string `json:"fileName,omitempty"`
	// SentFrom is how the copy off the server got where it is: "server"
	// straight from the database's server, "control" through the control
	// plane, "" before this was recorded or with no copy off the server.
	SentFrom string `json:"sentFrom,omitempty"`
	// UploadedName is the file an admin uploaded this backup from (a
	// pg_dump archive Argus did not take); "" for Argus's own backups.
	UploadedName string `json:"uploadedName,omitempty"`
	// not sent to the console
	// namePattern is the file name pattern asked for when it was started
	// by hand; nil is the schedule's.
	namePattern *string
	keep        []int
	localPath   string
	storageKey  string
	// told tells the agent what became of the backup it wrote, while its
	// job runs.
	told       func(kept bool)
	wrappedKey string
}

// StorageKey and LocalPath are where the file is.
func (b DatabaseBackup) StorageKey() string { return b.storageKey }
func (b DatabaseBackup) LocalPath() string  { return b.localPath }

// DatabaseRestore is one restore, asked for, running or done.
type DatabaseRestore struct {
	ID          string  `json:"id"`
	BackupID    string  `json:"backupId"`
	DatabaseID  string  `json:"databaseId"`
	Mode        string  `json:"mode"`
	NewName     string  `json:"newName"`
	RequestedBy string  `json:"requestedBy"`
	Reason      string  `json:"reason"`
	RequestID   *string `json:"requestId,omitempty"`
	State       string  `json:"state"`
	Stage       string  `json:"stage"`
	Detail      string  `json:"detail"`
	Error       string  `json:"error"`
	RenamedTo   string  `json:"renamedTo"`
	// StopAt is the moment a SQL Server restore stops at inside the
	// backup's log; nil restores all of it.
	StopAt            *time.Time `json:"stopAt,omitempty"`
	KeepUntil         *time.Time `json:"keepUntil,omitempty"`
	KeptDropped       bool       `json:"keptDropped"`
	CreatedDatabaseID *string    `json:"createdDatabaseId,omitempty"`
	Warnings          int        `json:"warnings"`
	CreatedAt         time.Time  `json:"createdAt"`
	StartedAt         *time.Time `json:"startedAt,omitempty"`
	FinishedAt        *time.Time `json:"finishedAt,omitempty"`
	ReportedAt        time.Time  `json:"reportedAt"`
	// BackupStartedAt and BackupBytes describe the backup, for the card.
	BackupStartedAt time.Time `json:"backupStartedAt"`
	BackupBytes     int64     `json:"backupBytes"`
	BackupReason    string    `json:"backupReason"`
	BackupBy        string    `json:"backupBy"`
	DBName          string    `json:"dbname"`
	Hostname        string    `json:"hostname"`
	// TargetDatabaseID is the database beside which a restore onto
	// another server created its new one; nil is the backup's own server.
	// TargetHostname and TargetDBName name it, for the card.
	TargetDatabaseID *string `json:"targetDatabaseId,omitempty"`
	TargetHostname   string  `json:"targetHostname,omitempty"`
	TargetDBName     string  `json:"targetDbname,omitempty"`
}

// ErrBackupNotFound and ErrRestoreNotFound are what they say.
var (
	ErrBackupNotFound  = errors.New("no such backup")
	ErrRestoreNotFound = errors.New("no such restore")
)

func notUUID(err error) bool {
	return err != nil && strings.Contains(err.Error(), "invalid input syntax for type uuid")
}

/* ── Schedules ───────────────────────────────────────────────────────────── */

const scheduleCols = `database_id::text, enabled, every, at_hour, at_minute, weekday, destination,
	keep_last, keep_days, next_run_at, misses, updated_by, updated_at,
	test_every, test_hour, test_minute, test_weekday, test_next_at, test_checks, test_overdue_at,
	diff_every, diff_hour, diff_minute, diff_weekday, diff_next_at,
	incr_every, incr_hour, incr_minute, incr_weekday, incr_next_at, coalesce(target_id::text, ''), selection, name_pattern,
	verify_all, integrity, retry_at, retry_kind, retries`

func scanSchedule(row rowScanner) (BackupSchedule, error) {
	var b BackupSchedule
	var checks, sel []byte
	err := row.Scan(&b.DatabaseID, &b.Enabled, &b.Every, &b.AtHour, &b.AtMinute, &b.Weekday, &b.Destination,
		&b.KeepLast, &b.KeepDays, &b.NextRunAt, &b.Misses, &b.UpdatedBy, &b.UpdatedAt,
		&b.TestEvery, &b.TestHour, &b.TestMinute, &b.TestWeekday, &b.TestNextAt, &checks, &b.TestOverdueAt,
		&b.DiffEvery, &b.DiffHour, &b.DiffMinute, &b.DiffWeekday, &b.DiffNextAt,
		&b.IncrEvery, &b.IncrHour, &b.IncrMinute, &b.IncrWeekday, &b.IncrNextAt, &b.TargetID, &sel, &b.NamePattern,
		&b.VerifyAll, &b.Integrity, &b.RetryAt, &b.retryKind, &b.Retries)
	b.Selection = unmarshalSelection(sel)
	b.Exists = err == nil
	b.TestChecks = []tunnel.TestCheck{}
	if len(checks) > 0 {
		_ = json.Unmarshal(checks, &b.TestChecks)
	}
	return b, err
}

// BackupSchedule is the database's schedule, the default when none is saved.
func (s *Store) BackupSchedule(ctx context.Context, dbID string) (BackupSchedule, error) {
	b, err := scanSchedule(s.db(ctx).QueryRow(ctx,
		`SELECT `+scheduleCols+` FROM database_backup_schedules WHERE database_id = $1::uuid`, dbID))
	if errors.Is(err, caduceus.ErrNoRows) || notUUID(err) {
		return DefaultBackupSchedule(dbID), nil
	}
	return b, err
}

// SetBackupSchedule saves the schedule and computes its next runs.
func (s *Store) SetBackupSchedule(ctx context.Context, b BackupSchedule, actor string) (BackupSchedule, error) {
	if b.TestEvery == "" {
		b.TestEvery = "off"
	}
	if err := b.validate(); err != nil {
		return b, err
	}
	var next *time.Time
	if b.Enabled {
		t := b.NextRun(time.Now())
		next = &t
	}
	checks, _ := json.Marshal(b.TestChecks)
	now := time.Now()
	out, err := scanSchedule(s.db(ctx).QueryRow(ctx, `
		INSERT INTO database_backup_schedules (database_id, enabled, every, at_hour, at_minute, weekday,
			destination, keep_last, keep_days, next_run_at, misses, updated_by, updated_at,
			test_every, test_hour, test_minute, test_weekday, test_next_at, test_checks,
			diff_every, diff_hour, diff_minute, diff_weekday, diff_next_at,
			incr_every, incr_hour, incr_minute, incr_weekday, incr_next_at, target_id, selection, name_pattern, verify_all, integrity)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10, 0, $11, now(), $12, $13, $14, $15, $16, $17::jsonb,
			$18, $19, $20, $21, $22, $23, $24, $25, $26, $27, nullif($28, '')::uuid, $29::jsonb, $30, $31, $32)
		ON CONFLICT (database_id) DO UPDATE SET enabled = EXCLUDED.enabled, every = EXCLUDED.every,
			at_hour = EXCLUDED.at_hour, at_minute = EXCLUDED.at_minute, weekday = EXCLUDED.weekday,
			destination = EXCLUDED.destination, keep_last = EXCLUDED.keep_last, keep_days = EXCLUDED.keep_days,
			next_run_at = EXCLUDED.next_run_at, misses = 0, retry_at = NULL, retry_kind = '', retries = 0, updated_by = EXCLUDED.updated_by, updated_at = now(),
			test_every = EXCLUDED.test_every, test_hour = EXCLUDED.test_hour, test_minute = EXCLUDED.test_minute,
			test_weekday = EXCLUDED.test_weekday, test_next_at = EXCLUDED.test_next_at,
			test_checks = EXCLUDED.test_checks, test_overdue_at = NULL,
			diff_every = EXCLUDED.diff_every, diff_hour = EXCLUDED.diff_hour, diff_minute = EXCLUDED.diff_minute,
			diff_weekday = EXCLUDED.diff_weekday, diff_next_at = EXCLUDED.diff_next_at,
			incr_every = EXCLUDED.incr_every, incr_hour = EXCLUDED.incr_hour, incr_minute = EXCLUDED.incr_minute,
			incr_weekday = EXCLUDED.incr_weekday, incr_next_at = EXCLUDED.incr_next_at,
			target_id = EXCLUDED.target_id, selection = EXCLUDED.selection, name_pattern = EXCLUDED.name_pattern,
			verify_all = EXCLUDED.verify_all, integrity = EXCLUDED.integrity
		RETURNING `+scheduleCols,
		b.DatabaseID, b.Enabled, b.Every, b.AtHour, b.AtMinute, b.Weekday, b.Destination, b.KeepLast, b.KeepDays,
		next, actor, b.TestEvery, b.TestHour, b.TestMinute, b.TestWeekday, b.TestNextRun(now), string(checks),
		b.DiffEvery, b.DiffHour, b.DiffMinute, b.DiffWeekday, b.KindNextRun(tunnel.BackupKindDifferential, now),
		b.IncrEvery, b.IncrHour, b.IncrMinute, b.IncrWeekday, b.KindNextRun(tunnel.BackupKindIncremental, now),
		b.TargetID, marshalSelection(b.Selection), b.NamePattern, b.VerifyAll, b.Integrity))
	if err != nil && (notUUID(err) || strings.Contains(err.Error(), "foreign key")) {
		return b, ErrDatabaseNotFound
	}
	return out, err
}

// DueBackupSchedules are the enabled schedules whose next run has passed.
func (s *Store) DueBackupSchedules(ctx context.Context, now time.Time) ([]BackupSchedule, error) {
	rows, err := s.db(ctx).Query(ctx, `SELECT `+scheduleCols+` FROM database_backup_schedules
		WHERE enabled AND (next_run_at <= $1 OR diff_next_at <= $1 OR incr_next_at <= $1 OR retry_at <= $1)
		ORDER BY least(next_run_at, diff_next_at, incr_next_at, retry_at)`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BackupSchedule
	for rows.Next() {
		b, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// AdvanceBackupSchedule moves every rhythm that is due past now (the one
// run covers them all: a full due with an incremental is the full),
// counting a miss when the run did not start. A run that starts leaves the
// count alone: whether it produced a backup is known when it ends
// (CountScheduledOutcome). It returns the count after.
func (s *Store) AdvanceBackupSchedule(ctx context.Context, b BackupSchedule, missed bool) (int, error) {
	now := time.Now()
	advance := func(at *time.Time, kind string) *time.Time {
		if at == nil || at.After(now) {
			return at
		}
		return b.KindNextRun(kind, now)
	}
	next := advance(b.NextRunAt, tunnel.BackupKindFull)
	if next == nil {
		t := b.NextRun(now)
		next = &t
	}
	var misses int
	err := s.db(ctx).QueryRow(ctx, `UPDATE database_backup_schedules
		SET next_run_at = $2, misses = CASE WHEN $3 THEN misses + 1 ELSE misses END, diff_next_at = $4, incr_next_at = $5
		WHERE database_id = $1::uuid RETURNING misses`, b.DatabaseID, next, missed,
		advance(b.DiffNextAt, tunnel.BackupKindDifferential), advance(b.IncrNextAt, tunnel.BackupKindIncremental)).Scan(&misses)
	return misses, err
}

// CountScheduledOutcome records how a scheduled run ended: a failure adds to
// the runs in a row that produced no backup, a success clears them. It
// returns the count after.
func (s *Store) CountScheduledOutcome(ctx context.Context, dbID string, ok bool) (int, error) {
	var misses int
	err := s.db(ctx).QueryRow(ctx, `UPDATE database_backup_schedules
		SET misses = CASE WHEN $2 THEN 0 ELSE misses + 1 END
		WHERE database_id = $1::uuid RETURNING misses`, dbID, ok).Scan(&misses)
	if errors.Is(err, caduceus.ErrNoRows) {
		return 0, nil
	}
	return misses, err
}

/* ── Backups ─────────────────────────────────────────────────────────────── */

const backupCols = `id::text, database_id::text, started_by, reason, state, stage, detail, error, destination,
	local_path, storage_key, bytes, sha256, wrapped_key, key_id, server_version, dump_version, verified, pinned,
	started_at, finished_at, reported_at, kind, format, coalesce(base_id::text, ''), coalesce(chain_id::text, ''), note,
	coalesce(target_id::text, ''), selection, keep_list, coalesce(file_name, ''), name_pattern, sent_from, uploaded_name`

func scanBackup(row rowScanner) (DatabaseBackup, error) {
	var b DatabaseBackup
	var sel, keep []byte
	err := row.Scan(&b.ID, &b.DatabaseID, &b.StartedBy, &b.Reason, &b.State, &b.Stage, &b.Detail, &b.Error,
		&b.Destination, &b.localPath, &b.storageKey, &b.Bytes, &b.SHA256, &b.wrappedKey, &b.KeyID,
		&b.ServerVersion, &b.DumpVersion, &b.Verified, &b.Pinned, &b.StartedAt, &b.FinishedAt, &b.ReportedAt,
		&b.Kind, &b.Format, &b.BaseID, &b.ChainID, &b.Note, &b.TargetID, &sel, &keep, &b.FileName, &b.namePattern, &b.SentFrom, &b.UploadedName)
	b.Selection = unmarshalSelection(sel)
	b.FileName = strings.TrimPrefix(b.FileName, "backups/"+b.DatabaseID+"/")
	if len(keep) > 0 {
		_ = json.Unmarshal(keep, &b.keep)
	}
	b.OnServer = b.localPath != ""
	b.OnControl = b.storageKey != ""
	return b, err
}

// ErrBackupRunning means a backup or restore of this database is going.
var ErrBackupRunning = errors.New("a backup of this database is already running")

// StartBackup records a running backup. One per database at a time.
func (s *Store) StartBackup(ctx context.Context, dbID, by, reason, destination string) (DatabaseBackup, error) {
	return s.StartBackupPlan(ctx, dbID, by, reason, destination, BackupPlan{})
}

// StartBackupPlan records a running backup of the kind plan says.
func (s *Store) StartBackupPlan(ctx context.Context, dbID, by, reason, destination string, plan BackupPlan) (DatabaseBackup, error) {
	plan = plan.normal()
	var base *string
	if plan.BaseID != "" {
		base = &plan.BaseID
	}
	b, err := scanBackup(s.db(ctx).QueryRow(ctx, `
		INSERT INTO database_backups (database_id, started_by, reason, destination, kind, format, base_id, note, target_id, selection, name_pattern)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7::uuid, $8, nullif($9, '')::uuid, $10::jsonb, $11) RETURNING `+backupCols,
		dbID, by, reason, destination, plan.Kind, plan.Format, base, plan.Note, plan.Target, marshalSelection(plan.Selection), plan.NamePattern))
	if err != nil {
		switch {
		case strings.Contains(err.Error(), "database_backups_one_running"):
			return b, ErrBackupRunning
		case notUUID(err) || strings.Contains(err.Error(), "foreign key"):
			return b, ErrDatabaseNotFound
		}
	}
	return b, err
}

// ReserveBackupFile gives backup id the key its copy off the server is
// stored under. false is a key a running or kept backup already has in the
// same place (the database_backups_file_name index).
func (s *Store) ReserveBackupFile(ctx context.Context, id, key string) (bool, error) {
	_, err := s.db(ctx).Exec(ctx, `UPDATE database_backups SET file_name = $2 WHERE id = $1::uuid`, id, key)
	if err != nil && strings.Contains(err.Error(), "database_backups_file_name") {
		return false, nil
	}
	return err == nil, err
}

// SetBackupSentFrom records how a backup's copy off the server was sent.
func (s *Store) SetBackupSentFrom(ctx context.Context, id, from string) error {
	_, err := s.db(ctx).Exec(ctx, `UPDATE database_backups SET sent_from = $2 WHERE id = $1::uuid`, id, from)
	return err
}

// RecordBackupOutcome writes a backup that never ran: missed or skipped.
func (s *Store) RecordBackupOutcome(ctx context.Context, dbID, by, state, why string) error {
	_, err := s.db(ctx).Exec(ctx, `INSERT INTO database_backups (database_id, started_by, state, error, finished_at)
		VALUES ($1::uuid, $2, $3, $4, now())`, dbID, by, state, why)
	return err
}

// BackupProgress updates a running backup's stage.
func (s *Store) BackupProgress(ctx context.Context, id, stage, detail string, bytes int64) error {
	_, err := s.db(ctx).Exec(ctx, `UPDATE database_backups SET stage = $2, detail = $3, bytes = $4, reported_at = now()
		WHERE id = $1::uuid AND state = 'running'`, id, stage, detail, bytes)
	return err
}

// FinishBackup records how a backup ended. A backup that is done is what
// the agent says it wrote, which can be a full where an incremental was
// asked for (and the note says why); a full starts a chain of its own, and
// one that builds on another joins its base's chain.
func (s *Store) FinishBackup(ctx context.Context, id string, res tunnel.BackupResult, storageKey, serverVersion string) (DatabaseBackup, error) {
	state := "done"
	if !res.OK {
		state = "failed"
	}
	kind, format := res.Kind, res.Format
	if kind == "" {
		kind = tunnel.BackupKindFull
	}
	if format == "" {
		format = tunnel.BackupFormatLogical
	}
	return scanBackup(s.db(ctx).QueryRow(ctx, `
		UPDATE database_backups SET state = $2, stage = $3, error = $4, local_path = $5, storage_key = $6,
			bytes = $7, sha256 = $8, wrapped_key = $9, key_id = $10, server_version = $11, dump_version = $12,
			compression = $13, verified = $14, finished_at = now(), reported_at = now(), detail = '',
			kind = CASE WHEN $2 = 'done' THEN $15 ELSE kind END,
			format = CASE WHEN $2 = 'done' THEN $16 ELSE format END,
			note = CASE WHEN $2 = 'done' AND $17 <> '' THEN $17 ELSE note END,
			keep_list = CASE WHEN $2 = 'done' THEN $18::jsonb ELSE keep_list END,
			base_id = CASE WHEN $2 = 'done' AND $15 = 'full' THEN NULL ELSE base_id END,
			chain_id = CASE WHEN $2 <> 'done' THEN chain_id WHEN $15 = 'full' THEN id
				ELSE (SELECT b.chain_id FROM database_backups b WHERE b.id = database_backups.base_id) END
		WHERE id = $1::uuid RETURNING `+backupCols,
		id, state, res.Stage, res.Error, res.LocalPath, storageKey, res.Bytes, res.SHA256, res.WrappedKey,
		res.KeyID, serverVersion, res.DumpVersion, res.Compression, res.Verified, kind, format, res.Note, keepJSON(res.Keep)))
}

// FailStaleBackups marks running backups nothing has reported on for too long.
func (s *Store) FailStaleBackups(ctx context.Context, after time.Duration) ([]DatabaseBackup, error) {
	rows, err := s.db(ctx).Query(ctx, `UPDATE database_backups
		SET state = 'failed', error = 'the agent stopped reporting on this backup', finished_at = now()
		WHERE state = 'running' AND reported_at < now() - $1::interval RETURNING `+backupCols,
		fmt.Sprintf("%d seconds", int(after.Seconds())))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DatabaseBackup
	for rows.Next() {
		b, err := scanBackup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// Backup is one backup by id.
func (s *Store) Backup(ctx context.Context, id string) (DatabaseBackup, error) {
	b, err := scanBackup(s.db(ctx).QueryRow(ctx, `SELECT `+backupCols+` FROM database_backups WHERE id = $1::uuid`, id))
	if errors.Is(err, caduceus.ErrNoRows) || notUUID(err) {
		return b, ErrBackupNotFound
	}
	return b, err
}

// WrappedKey is the backup's wrapped data key, for the restore grant.
func (s *Store) WrappedKey(b DatabaseBackup) string { return b.wrappedKey }

// Backups lists a database's backups, newest first, deleted ones last.
func (s *Store) Backups(ctx context.Context, dbID string, limit int) ([]DatabaseBackup, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db(ctx).Query(ctx, `SELECT `+backupCols+` FROM database_backups
		WHERE database_id = $1::uuid AND state <> 'deleted' ORDER BY started_at DESC LIMIT $2`, dbID, limit)
	if err != nil {
		if notUUID(err) {
			return nil, ErrDatabaseNotFound
		}
		return nil, err
	}
	defer rows.Close()
	out := []DatabaseBackup{}
	for rows.Next() {
		b, err := scanBackup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// LastBackups is the newest finished backup per database, for the list.
func (s *Store) LastBackups(ctx context.Context) (map[string]DatabaseBackup, error) {
	rows, err := s.db(ctx).Query(ctx, `SELECT DISTINCT ON (database_id) `+backupCols+` FROM database_backups
		WHERE state IN ('done', 'failed', 'missed', 'running') AND uploaded_name = ''
		ORDER BY database_id, started_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]DatabaseBackup{}
	for rows.Next() {
		b, err := scanBackup(rows)
		if err != nil {
			return nil, err
		}
		out[b.DatabaseID] = b
	}
	return out, rows.Err()
}

// PinBackup sets or clears the pin.
func (s *Store) PinBackup(ctx context.Context, id string, pinned bool) (DatabaseBackup, error) {
	b, err := scanBackup(s.db(ctx).QueryRow(ctx, `UPDATE database_backups SET pinned = $2
		WHERE id = $1::uuid AND state = 'done' RETURNING `+backupCols, id, pinned))
	if errors.Is(err, caduceus.ErrNoRows) || notUUID(err) {
		return b, ErrBackupNotFound
	}
	return b, err
}

// MarkBackupDeleted records that the files are gone.
func (s *Store) MarkBackupDeleted(ctx context.Context, id string) error {
	_, err := s.db(ctx).Exec(ctx, `UPDATE database_backups SET state = 'deleted', local_path = '', storage_key = '',
		wrapped_key = '' WHERE id = $1::uuid`, id)
	return err
}

// ClearBackupLocal records that the server's copy is gone (pruned there).
func (s *Store) ClearBackupLocal(ctx context.Context, id string) error {
	_, err := s.db(ctx).Exec(ctx, `UPDATE database_backups SET local_path = '' WHERE id = $1::uuid`, id)
	return err
}

// RetentionCandidates are the done backups retention no longer keeps, by
// chain: a full and every backup that builds on it are kept or deleted
// together, so a full is never deleted while a kept backup needs it. A
// logical full is a chain of one, so a schedule of fulls keeps runs as it
// always did. Kept: the newest keepLast unpinned chains, and with keepDays
// any chain with a backup newer than that. A chain with a pinned backup, a
// backup being restored or tested, or the last known good (the newest
// backup a test restore passed) is kept whole. Dependents come before
// their bases, so a deletion that stops part way leaves no orphan. An
// uploaded file is not counted or deleted: it is kept until someone deletes it.
func (s *Store) RetentionCandidates(ctx context.Context, dbID string, keepLast, keepDays int) ([]DatabaseBackup, error) {
	rows, err := s.db(ctx).Query(ctx, `
		WITH done AS (
			SELECT b.*, coalesce(b.chain_id, b.id) AS chain FROM database_backups b
			WHERE b.database_id = $1::uuid AND b.state = 'done' AND b.uploaded_name = ''),
		good AS (
			SELECT t.backup_id FROM database_backup_tests t JOIN database_backups g ON g.id = t.backup_id
			WHERE t.database_id = $1::uuid AND t.state IN ('passed', 'warned') AND g.state = 'done'
			ORDER BY g.started_at DESC LIMIT 1),
		chains AS (
			SELECT chain, min(started_at) AS oldest, max(started_at) AS newest, bool_or(pinned) AS pinned,
				bool_or(EXISTS (SELECT 1 FROM database_restores r WHERE r.backup_id = done.id AND r.state = 'running')
					OR EXISTS (SELECT 1 FROM database_backup_tests t WHERE t.backup_id = done.id AND t.state = 'running')
					OR done.id IN (SELECT backup_id FROM good)) AS held
			FROM done GROUP BY chain),
		ranked AS (
			SELECT chain, oldest, newest, held, row_number() OVER (ORDER BY oldest DESC) AS rn
			FROM chains WHERE NOT pinned)
		SELECT `+backupCols+` FROM done JOIN ranked USING (chain)
		WHERE rn > $2 AND ($3 = 0 OR ranked.newest < now() - ($3 || ' days')::interval) AND NOT held
		ORDER BY ranked.oldest, done.started_at DESC`, dbID, keepLast, keepDays)
	if err != nil {
		return nil, err
	}
	return collectBackups(rows)
}

// collectBackups reads every row of a backups query.
func collectBackups(rows *caduceus.Rows) ([]DatabaseBackup, error) {
	defer rows.Close()
	var out []DatabaseBackup
	for rows.Next() {
		b, err := scanBackup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// BackupChain is what a restore of b reads: the full its chain starts
// with, then each backup it builds on in order, ending with b. A backup
// that builds on nothing is a chain of itself.
func (s *Store) BackupChain(ctx context.Context, b DatabaseBackup) ([]DatabaseBackup, error) {
	chain := []DatabaseBackup{b}
	for cur := b; cur.BaseID != ""; {
		if len(chain) > tunnel.MaxBackupParts {
			return nil, fmt.Errorf("the chain is longer than %d backups", tunnel.MaxBackupParts)
		}
		base, err := s.Backup(ctx, cur.BaseID)
		if err != nil {
			return nil, fmt.Errorf("a backup this one builds on is gone: %w", err)
		}
		chain = append([]DatabaseBackup{base}, chain...)
		cur = base
	}
	return chain, nil
}

// BackupDependents are the backups that build on id, directly or through
// another, newest first: deleting id leaves them unrestorable.
func (s *Store) BackupDependents(ctx context.Context, id string) ([]DatabaseBackup, error) {
	rows, err := s.db(ctx).Query(ctx, `
		WITH RECURSIVE dep AS (
			SELECT b.id FROM database_backups b WHERE b.base_id = $1::uuid AND b.state IN ('done', 'running')
			UNION
			SELECT b.id FROM database_backups b JOIN dep ON b.base_id = dep.id WHERE b.state IN ('done', 'running'))
		SELECT `+backupCols+` FROM database_backups WHERE id IN (SELECT id FROM dep) ORDER BY started_at DESC`, id)
	if err != nil {
		if notUUID(err) {
			return nil, ErrBackupNotFound
		}
		return nil, err
	}
	return collectBackups(rows)
}

// BackupBase is what a new backup of kind builds on: for an incremental the
// newest done physical backup, for a differential the full that starts
// the newest chain. Empty when there is nothing to build on yet.
func (s *Store) BackupBase(ctx context.Context, dbID, kind, format string) (string, error) {
	q := `SELECT id::text FROM database_backups WHERE database_id = $1::uuid AND state = 'done'
		AND format = $2 ORDER BY started_at DESC LIMIT 1`
	if kind == tunnel.BackupKindDifferential {
		q = `SELECT id::text FROM database_backups WHERE database_id = $1::uuid AND state = 'done'
			AND format = $2 AND kind = 'full' ORDER BY started_at DESC LIMIT 1`
	}
	var id string
	err := s.db(ctx).QueryRow(ctx, q, dbID, format).Scan(&id)
	if errors.Is(err, caduceus.ErrNoRows) {
		return "", nil
	}
	return id, err
}

/* ── Restores ────────────────────────────────────────────────────────────── */

const restoreCols = `r.id::text, r.backup_id::text, r.database_id::text, r.mode, r.new_name, r.requested_by, r.reason,
	r.request_id::text, r.state, r.stage, r.detail, r.error, r.renamed_to, r.keep_until, r.kept_dropped,
	r.created_database_id::text, r.warnings, r.created_at, r.started_at, r.finished_at, r.reported_at,
	b.started_at, b.bytes, b.reason, b.started_by, d.dbname, a.hostname, r.stop_at,
	r.target_database_id::text, coalesce(ta.hostname, ''), coalesce(td.dbname, '')`

const restoreFrom = ` FROM database_restores r JOIN database_backups b ON b.id = r.backup_id
	JOIN databases d ON d.id = r.database_id JOIN assets a ON a.id = d.asset_id
	LEFT JOIN databases td ON td.id = r.target_database_id LEFT JOIN assets ta ON ta.id = td.asset_id `

func scanRestore(row rowScanner) (DatabaseRestore, error) {
	var r DatabaseRestore
	err := row.Scan(&r.ID, &r.BackupID, &r.DatabaseID, &r.Mode, &r.NewName, &r.RequestedBy, &r.Reason,
		&r.RequestID, &r.State, &r.Stage, &r.Detail, &r.Error, &r.RenamedTo, &r.KeepUntil, &r.KeptDropped,
		&r.CreatedDatabaseID, &r.Warnings, &r.CreatedAt, &r.StartedAt, &r.FinishedAt, &r.ReportedAt,
		&r.BackupStartedAt, &r.BackupBytes, &r.BackupReason, &r.BackupBy, &r.DBName, &r.Hostname, &r.StopAt,
		&r.TargetDatabaseID, &r.TargetHostname, &r.TargetDBName)
	return r, err
}

// CreateRestore records a restore, pending (replace, waiting on an
// approval) or running (new).
func (s *Store) CreateRestore(ctx context.Context, r DatabaseRestore) (DatabaseRestore, error) {
	if r.Mode == tunnel.RestoreNew {
		engine := tunnel.EnginePostgres
		if d, err := s.Database(ctx, r.DatabaseID); err == nil {
			engine = d.Engine
		}
		if !tunnel.ValidBackupDBName(engine, r.NewName) {
			return r, ErrInvalidDatabase{restoreNameRule(engine)}
		}
	}
	if r.Mode == tunnel.RestoreReplace {
		r.NewName = ""
	}
	var id string
	err := s.db(ctx).QueryRow(ctx, `INSERT INTO database_restores (backup_id, database_id, mode, new_name,
		requested_by, reason, state, stop_at, target_database_id) VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8, $9::uuid)
		RETURNING id::text`,
		r.BackupID, r.DatabaseID, r.Mode, r.NewName, r.RequestedBy, r.Reason, r.State, r.StopAt, r.TargetDatabaseID).Scan(&id)
	if err != nil {
		return r, err
	}
	return s.Restore(ctx, id)
}

// Restore is one restore by id.
func (s *Store) Restore(ctx context.Context, id string) (DatabaseRestore, error) {
	r, err := scanRestore(s.db(ctx).QueryRow(ctx, `SELECT `+restoreCols+restoreFrom+`WHERE r.id = $1::uuid`, id))
	if errors.Is(err, caduceus.ErrNoRows) || notUUID(err) {
		return r, ErrRestoreNotFound
	}
	return r, err
}

// RestoreByRequest is the restore an approval request is for.
func (s *Store) RestoreByRequest(ctx context.Context, requestID string) (DatabaseRestore, error) {
	r, err := scanRestore(s.db(ctx).QueryRow(ctx, `SELECT `+restoreCols+restoreFrom+`WHERE r.request_id = $1::uuid`, requestID))
	if errors.Is(err, caduceus.ErrNoRows) || notUUID(err) {
		return r, ErrRestoreNotFound
	}
	return r, err
}

// Restores lists a database's restores, newest first.
func (s *Store) Restores(ctx context.Context, dbID string) ([]DatabaseRestore, error) {
	rows, err := s.db(ctx).Query(ctx, `SELECT `+restoreCols+restoreFrom+
		`WHERE r.database_id = $1::uuid ORDER BY r.created_at DESC LIMIT 50`, dbID)
	if err != nil {
		if notUUID(err) {
			return nil, ErrDatabaseNotFound
		}
		return nil, err
	}
	defer rows.Close()
	out := []DatabaseRestore{}
	for rows.Next() {
		r, err := scanRestore(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LinkRestoreRequest ties a pending restore to its approval request.
func (s *Store) LinkRestoreRequest(ctx context.Context, restoreID, requestID string) error {
	tx, err := s.db(ctx).Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE database_restores SET request_id = $2::uuid WHERE id = $1::uuid`, restoreID, requestID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE access_requests SET restore_id = $2::uuid WHERE id = $1::uuid`, requestID, restoreID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// SetRestoreState moves a restore along.
func (s *Store) SetRestoreState(ctx context.Context, id, state, stage, detail string) error {
	_, err := s.db(ctx).Exec(ctx, `UPDATE database_restores SET state = $2, stage = $3, detail = $4, reported_at = now(),
		started_at = CASE WHEN $2 = 'running' AND started_at IS NULL THEN now() ELSE started_at END
		WHERE id = $1::uuid`, id, state, stage, detail)
	return err
}

// FinishRestore records how it ended.
func (s *Store) FinishRestore(ctx context.Context, id string, res tunnel.BackupResult, keep time.Duration, createdDB string) (DatabaseRestore, error) {
	state := "done"
	if !res.OK {
		state = "failed"
	}
	var keepUntil *time.Time
	if res.OK && res.RenamedTo != "" {
		t := time.Now().Add(keep)
		keepUntil = &t
	}
	var created *string
	if createdDB != "" {
		created = &createdDB
	}
	_, err := s.db(ctx).Exec(ctx, `UPDATE database_restores SET state = $2, stage = $3, error = $4, renamed_to = $5,
		keep_until = $6, created_database_id = $7::uuid, warnings = $8, finished_at = now(), reported_at = now(), detail = $9
		WHERE id = $1::uuid`, id, state, res.Stage, res.Error, res.RenamedTo, keepUntil, created, res.Warnings, res.Note)
	if err != nil {
		return DatabaseRestore{}, err
	}
	return s.Restore(ctx, id)
}

// KeptCopiesDue are the replaced databases whose keep window has passed.
func (s *Store) KeptCopiesDue(ctx context.Context) ([]DatabaseRestore, error) {
	rows, err := s.db(ctx).Query(ctx, `SELECT `+restoreCols+restoreFrom+
		`WHERE r.state = 'done' AND r.renamed_to <> '' AND NOT r.kept_dropped AND r.keep_until < now()`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DatabaseRestore
	for rows.Next() {
		r, err := scanRestore(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// MarkKeptDropped records the kept copy is gone, or that it was put back.
func (s *Store) MarkKeptDropped(ctx context.Context, id string, undone bool) error {
	state := "done"
	if undone {
		state = "undone"
	}
	_, err := s.db(ctx).Exec(ctx, `UPDATE database_restores SET kept_dropped = true, state = $2, reported_at = now()
		WHERE id = $1::uuid`, id, state)
	return err
}

// restoreNameRule says what a new database's name may be, on engine.
func restoreNameRule(engine string) string {
	switch engine {
	case tunnel.EngineMSSQL:
		return "the new database's name must be up to 63 characters, not a system database's"
	case tunnel.EngineMySQL:
		return "the new database's name must be up to 64 characters, with no . / or \\, not a system database's"
	case tunnel.EngineClickHouse:
		return "the new database's name must be up to 63 characters, with no . / \\ or `, not a system database's"
	case tunnel.EngineMongoDB:
		return "the new database's name must be up to 63 characters, with no . / \\ space \" $ * < > : | or ?, not admin, local or config"
	}
	return "the new database's name must be lower-case letters, digits and underscores, up to 63"
}

// BackupPlan is what a new backup is asked to be: a logical full unless it
// says otherwise. Note is why the plan is not what was asked for.
type BackupPlan struct {
	Kind   string `json:"kind"`
	Format string `json:"format"`
	BaseID string `json:"baseId,omitempty"`
	Note   string `json:"note,omitempty"`
	// Target is the backup destination the control-side copy goes to;
	// empty is the control plane's storage (backup_targets.go).
	Target string `json:"target,omitempty"`
	// Selection makes it a selective backup: a Postgres logical full.
	Selection *tunnel.BackupSelection `json:"selection,omitempty"`
	// NamePattern names the copy off the server for this one backup; nil
	// is the schedule's pattern, "" Argus's own naming (backup_name.go).
	NamePattern *string `json:"namePattern,omitempty"`
}

func (p BackupPlan) normal() BackupPlan {
	if p.Kind == "" {
		p.Kind = tunnel.BackupKindFull
	}
	if p.Format == "" {
		p.Format = tunnel.BackupFormatLogical
	}
	if p.Kind != tunnel.BackupKindFull && !tunnel.Chained(p.Format) {
		p.Format = tunnel.BackupFormatPhysical
	}
	return p
}

// normalFor is normal for an engine's database: its differentials and
// incrementals are in its chain format.
func (p BackupPlan) normalFor(engine string) BackupPlan {
	p = p.normal()
	if p.Kind != tunnel.BackupKindFull {
		p.Format = tunnel.ChainFormat(engine)
	}
	return p
}

// marshalSelection is a selection for a JSONB column: NULL for the whole
// database.
func marshalSelection(sel *tunnel.BackupSelection) *string {
	if sel.Empty() {
		return nil
	}
	b, _ := json.Marshal(sel.Normal())
	out := string(b)
	return &out
}

func unmarshalSelection(b []byte) *tunnel.BackupSelection {
	if len(b) == 0 {
		return nil
	}
	var sel tunnel.BackupSelection
	if json.Unmarshal(b, &sel) != nil || sel.Empty() {
		return nil
	}
	return &sel
}

// keepJSON is a restore list for a JSONB column: NULL for all of it.
func keepJSON(keep []int) *string {
	if len(keep) == 0 {
		return nil
	}
	b, _ := json.Marshal(keep)
	out := string(b)
	return &out
}
