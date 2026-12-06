package control

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/gsoultan/caduceus"
)

/*
What uses each server's disk space (migration 132).

The agent walks each filesystem once a day while the control plane asks it
to, and at once when someone presses Scan, and sends what it found on the
heartbeat (agent/space.go has the walk). This side keeps the last report,
one row a day of each filesystem's folder sizes for what grew this week, and
answers the Disks tab's "What uses space" view. Deleting what it finds is
disk_space_run.go; log files have their own cleanup in the Logs tab.

The report names files and folders, never what is in them. It is shown to
the same people as the Disks tab: administrators, owners and auditors.
*/

// SpaceReport is what one walk of a server's filesystems found, as the
// agent sends it.
type SpaceReport struct {
	ScannedAt   time.Time `json:"scanned_at"`
	Took        int64     `json:"took_ms"`
	Error       string    `json:"error,omitempty"`
	Filesystems []SpaceFS `json:"filesystems"`
}

// SpaceFS is one filesystem's walk.
type SpaceFS struct {
	Mount      string      `json:"mount"`
	FS         string      `json:"fs"`
	Total      uint64      `json:"total"`
	Used       uint64      `json:"used"`
	Avail      uint64      `json:"avail"`
	Counted    int64       `json:"counted"`
	Files      int64       `json:"files"`
	Folders    int64       `json:"folders"`
	Unreadable int         `json:"unreadable,omitempty"`
	Partial    bool        `json:"partial,omitempty"`
	Dirs       []SpaceDir  `json:"dirs"`
	Largest    []SpaceFile `json:"largest"`
	Skipped    []string    `json:"skipped,omitempty"`
}

// SpaceDir is one folder and everything under it on its filesystem.
type SpaceDir struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
	Files int64  `json:"files"`
	Items int    `json:"items"`
	Kind  string `json:"kind,omitempty"`
}

// SpaceFile is one large file.
type SpaceFile struct {
	Path     string    `json:"path"`
	Bytes    int64     `json:"bytes"`
	Modified time.Time `json:"modified"`
	Kind     string    `json:"kind,omitempty"`
}

// Bounds on a report kept here, whatever an agent sends.
const (
	maxSpaceFS        = 8
	maxSpaceDirsTotal = 1500
	maxSpaceLargest   = 50
	maxSpacePath      = 4096
	// spaceHistoryDays is how long a day's sizes are kept.
	spaceHistoryDays = 35
	// spaceWeek is how far back "this week" looks for a walk to compare to.
	spaceWeek = 7
)

// bounded keeps a report within what is stored, and every list a list.
func (r *SpaceReport) bounded() {
	if len(r.Filesystems) > maxSpaceFS {
		r.Filesystems = r.Filesystems[:maxSpaceFS]
	}
	if r.Filesystems == nil {
		r.Filesystems = []SpaceFS{}
	}
	left := maxSpaceDirsTotal
	for i := range r.Filesystems {
		f := &r.Filesystems[i]
		f.Mount, f.FS = clip(f.Mount, maxSpacePath), clip(f.FS, 40)
		n := min(len(f.Dirs), left)
		f.Dirs = f.Dirs[:n]
		left -= n
		for j := range f.Dirs {
			f.Dirs[j].Path, f.Dirs[j].Kind = clip(f.Dirs[j].Path, maxSpacePath), clip(f.Dirs[j].Kind, 20)
		}
		if len(f.Largest) > maxSpaceLargest {
			f.Largest = f.Largest[:maxSpaceLargest]
		}
		for j := range f.Largest {
			f.Largest[j].Path, f.Largest[j].Kind = clip(f.Largest[j].Path, maxSpacePath), clip(f.Largest[j].Kind, 20)
		}
		if len(f.Skipped) > 32 {
			f.Skipped = f.Skipped[:32]
		}
		if f.Dirs == nil {
			f.Dirs = []SpaceDir{}
		}
		if f.Largest == nil {
			f.Largest = []SpaceFile{}
		}
	}
	r.Error = clip(r.Error, 1000)
}

// SpaceBeat is the space part of a heartbeat. Absent from an agent older
// than it.
type SpaceBeat struct {
	Supported bool         `json:"supported"`
	Reason    string       `json:"reason,omitempty"`
	Report    *SpaceReport `json:"report,omitempty"`
	ScanID    string       `json:"scan_id,omitempty"`
	Scanning  bool         `json:"scanning,omitempty"`
	// Run is the last deletion the agent was sent, and how it went.
	Run *SpaceRunStatus `json:"run,omitempty"`
}

// SpaceOrders is what goes on a heartbeat reply.
type SpaceOrders struct {
	Scan   bool   `json:"scan"`
	ScanID string `json:"scan_id,omitempty"`
	// Run is a deletion to start, approved where it had to be.
	Run *SpaceDeleteRequest `json:"run,omitempty"`
}

type spaceState struct {
	Supported bool   `json:"supported"`
	Reason    string `json:"reason,omitempty"`
	Scanning  bool   `json:"scanning,omitempty"`
}

// SpaceBefore is a filesystem as an earlier walk found it, for what grew
// since.
type SpaceBefore struct {
	ScannedAt time.Time        `json:"scannedAt"`
	Used      int64            `json:"used"`
	Dirs      map[string]int64 `json:"dirs"`
}

// DiskSpaceView is the Disks tab's "What uses space".
type DiskSpaceView struct {
	Hostname  string       `json:"hostname"`
	Enrolled  bool         `json:"enrolled"`
	Reported  bool         `json:"reported"`
	Supported bool         `json:"supported"`
	Reason    string       `json:"reason,omitempty"`
	Scanning  bool         `json:"scanning"`
	ScanAsked bool         `json:"scanAsked"`
	Report    *SpaceReport `json:"report"`
	// Before is each filesystem, by mount, as the walk closest to a week
	// before the report found it; a filesystem with no earlier walk has
	// none.
	Before map[string]SpaceBefore `json:"before"`
	// Runs are the server's deletions, newest first.
	Runs []DiskSpaceRun `json:"runs"`
	// NeedsApproval is whether a deletion here waits for a second admin:
	// the server's log cleanup rule says, as both remove files for good.
	NeedsApproval bool `json:"needsApproval"`
	// Confirm is what an admin types to delete: the server's short name.
	Confirm string `json:"confirm"`
}

/* ── What the agent reported ─────────────────────────────────────────────── */

// recordSpaceBeat keeps what the agent on host said.
func (s *Store) recordSpaceBeat(ctx context.Context, host string, b SpaceBeat) error {
	st, err := json.Marshal(spaceState{Supported: b.Supported, Reason: clip(b.Reason, 500), Scanning: b.Scanning})
	if err != nil {
		return err
	}
	if _, err := s.db(ctx).Exec(ctx, `
		INSERT INTO disk_space (hostname, state) VALUES (lower($1), $2::jsonb)
		ON CONFLICT (hostname) DO UPDATE SET state = EXCLUDED.state, updated_at = now()
		 WHERE disk_space.state IS DISTINCT FROM EXCLUDED.state`, host, st); err != nil {
		return err
	}
	if b.ScanID != "" {
		if _, err := s.db(ctx).Exec(ctx, `
			UPDATE disk_space SET scan_id = NULL, scan_at = NULL
			 WHERE hostname = lower($1) AND scan_id = $2`, host, b.ScanID); err != nil {
			return err
		}
	}
	if b.Report == nil {
		return nil
	}
	r := *b.Report
	r.bounded()
	rb, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if _, err := s.db(ctx).Exec(ctx, `
		UPDATE disk_space SET report = $2::jsonb, updated_at = now() WHERE hostname = lower($1)`, host, rb); err != nil {
		return err
	}
	if r.Error != "" {
		return nil
	}
	return s.recordSpaceHistory(ctx, host, r)
}

// recordSpaceHistory keeps the day's folder sizes of each filesystem a walk
// finished, and forgets days past spaceHistoryDays.
func (s *Store) recordSpaceHistory(ctx context.Context, host string, r SpaceReport) error {
	day := r.ScannedAt.UTC().Format(time.DateOnly)
	for _, f := range r.Filesystems {
		if f.Partial {
			continue
		}
		dirs := make(map[string]int64, len(f.Dirs))
		for _, d := range f.Dirs {
			dirs[d.Path] = d.Bytes
		}
		db, err := json.Marshal(dirs)
		if err != nil {
			return err
		}
		if _, err := s.db(ctx).Exec(ctx, `
			INSERT INTO disk_space_history (hostname, mount, day, scanned_at, used, dirs)
			VALUES (lower($1), $2, $3, $4, $5, $6::jsonb)
			ON CONFLICT (hostname, mount, day) DO UPDATE
			   SET scanned_at = EXCLUDED.scanned_at, used = EXCLUDED.used, dirs = EXCLUDED.dirs`,
			host, f.Mount, day, r.ScannedAt, int64(f.Used), db); err != nil {
			return err
		}
	}
	oldest := r.ScannedAt.UTC().AddDate(0, 0, -spaceHistoryDays).Format(time.DateOnly)
	_, err := s.db(ctx).Exec(ctx, `DELETE FROM disk_space_history WHERE hostname = lower($1) AND day < $2`, host, oldest)
	return err
}

// spaceFor reads what host's agent last reported.
func (s *Store) spaceFor(ctx context.Context, host string) (*SpaceReport, *spaceState, bool, error) {
	var (
		rb, sb []byte
		scan   *string
	)
	err := s.db(ctx).QueryRow(ctx, `SELECT report, state, scan_id FROM disk_space WHERE hostname = lower($1)`,
		host).Scan(&rb, &sb, &scan)
	if errors.Is(err, caduceus.ErrNoRows) {
		return nil, nil, false, nil
	}
	if err != nil {
		return nil, nil, false, err
	}
	var (
		r  *SpaceReport
		st *spaceState
	)
	if len(rb) > 0 {
		r = &SpaceReport{}
		if json.Unmarshal(rb, r) != nil {
			r = nil
		}
	}
	if len(sb) > 0 {
		st = &spaceState{}
		if json.Unmarshal(sb, st) != nil {
			st = nil
		}
	}
	return r, st, scan != nil, nil
}

// spaceBefore reads, for each of r's filesystems, the walk to compare it
// to: the latest at least a week before it, or failing that the earliest at
// least a day before it.
func (s *Store) spaceBefore(ctx context.Context, host string, r SpaceReport) (map[string]SpaceBefore, error) {
	out := map[string]SpaceBefore{}
	today := r.ScannedAt.UTC().Format(time.DateOnly)
	week := r.ScannedAt.UTC().AddDate(0, 0, -spaceWeek).Format(time.DateOnly)
	for _, f := range r.Filesystems {
		var (
			at   time.Time
			used int64
			db   []byte
		)
		err := s.db(ctx).QueryRow(ctx, `
			SELECT scanned_at, used, dirs FROM disk_space_history
			 WHERE hostname = lower($1) AND mount = $2 AND day < $3
			 ORDER BY CASE WHEN day <= $4 THEN 0 ELSE 1 END,
			          CASE WHEN day <= $4 THEN day END DESC, day ASC
			 LIMIT 1`, host, f.Mount, today, week).Scan(&at, &used, &db)
		if errors.Is(err, caduceus.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		b := SpaceBefore{ScannedAt: at, Used: used, Dirs: map[string]int64{}}
		if json.Unmarshal(db, &b.Dirs) != nil {
			continue
		}
		out[f.Mount] = b
	}
	return out, nil
}

func (s *Store) spaceScanAsked(ctx context.Context, host string) (string, error) {
	var id *string
	err := s.db(ctx).QueryRow(ctx, `SELECT scan_id FROM disk_space WHERE hostname = lower($1)`, host).Scan(&id)
	if errors.Is(err, caduceus.ErrNoRows) || id == nil {
		return "", nil
	}
	return *id, err
}

// askSpaceScan asks host's agent for a walk now, keeping one already asked
// for.
func (s *Store) askSpaceScan(ctx context.Context, host string) (string, error) {
	var id string
	err := s.db(ctx).QueryRow(ctx, `
		INSERT INTO disk_space (hostname, scan_id, scan_at) VALUES (lower($1), gen_random_uuid()::text, now())
		ON CONFLICT (hostname) DO UPDATE
		   SET scan_id = COALESCE(disk_space.scan_id, EXCLUDED.scan_id),
		       scan_at = COALESCE(disk_space.scan_at, EXCLUDED.scan_at)
		RETURNING scan_id`, host).Scan(&id)
	return id, err
}
