package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/gsoultan/caduceus"
)

/*
Deleting files "What uses space" found (migration 133).

An admin ticks files in the largest-files list and confirms with the
server's short name, as for a log cleanup. The control plane plans only from
the report it holds: a file must be in the walk's list for that filesystem,
of a kind deleted by hand (an archive, a dump, a package cache, the trash or
a file the path says nothing about), and is sent with the size and modified
time the walk saw. The agent checks each again just before it goes and
leaves alone, saying why, a file that changed, is open, has other names, or
is a log, a database, swap, a container's or the system's (agent/
space_delete.go). Where the server's log cleanup rule asks for a second
admin, so does this: both remove files for good.
*/

// SpaceDeleteRequest is a deletion put on a heartbeat reply.
type SpaceDeleteRequest struct {
	ID    string      `json:"id"`
	Files []SpaceFile `json:"files"`
}

// SpaceRemoved is a file a deletion removed.
type SpaceRemoved struct {
	Path     string    `json:"path"`
	Bytes    int64     `json:"bytes"`
	Modified time.Time `json:"modified"`
}

// SpaceSkipped is a file a deletion left alone, and why.
type SpaceSkipped struct {
	Path string `json:"path"`
	Why  string `json:"why"`
}

// SpaceRunStatus is what the agent says about a deletion it was sent.
type SpaceRunStatus struct {
	ID      string         `json:"id"`
	State   string         `json:"state"`
	Message string         `json:"message,omitempty"`
	Freed   int64          `json:"freed"`
	Removed []SpaceRemoved `json:"removed,omitempty"`
	Skipped []SpaceSkipped `json:"skipped,omitempty"`
}

// DiskSpaceRun is one deletion, as the console shows it.
type DiskSpaceRun struct {
	ID            string         `json:"id"`
	Hostname      string         `json:"hostname"`
	AssetHostname string         `json:"assetHostname"`
	AssetID       string         `json:"assetId,omitempty"`
	State         string         `json:"state"`
	Mount         string         `json:"mount"`
	Files         []SpaceFile    `json:"files"`
	PlannedBytes  int64          `json:"plannedBytes"`
	Summary       string         `json:"summary"`
	RequestedBy   string         `json:"requestedBy"`
	RequestedAt   time.Time      `json:"requestedAt"`
	DecidedBy     *string        `json:"decidedBy"`
	DecidedAt     *time.Time     `json:"decidedAt"`
	SentAt        *time.Time     `json:"sentAt"`
	StartedAt     *time.Time     `json:"startedAt"`
	FinishedAt    *time.Time     `json:"finishedAt"`
	UpdatedAt     time.Time      `json:"updatedAt"`
	Message       string         `json:"message"`
	Freed         int64          `json:"freed"`
	Removed       []SpaceRemoved `json:"removed"`
	Skipped       []SpaceSkipped `json:"skipped"`
}

const spaceRunCols = `id::text, hostname, asset_hostname, state, mount, files, planned_bytes, summary,
	requested_by, requested_at, decided_by, decided_at, sent_at, started_at, finished_at, updated_at, message,
	freed, removed, skipped`

func scanSpaceRun(row rowScanner) (DiskSpaceRun, error) {
	var (
		r                       DiskSpaceRun
		files, removed, skipped []byte
	)
	err := row.Scan(&r.ID, &r.Hostname, &r.AssetHostname, &r.State, &r.Mount, &files, &r.PlannedBytes, &r.Summary,
		&r.RequestedBy, &r.RequestedAt, &r.DecidedBy, &r.DecidedAt, &r.SentAt, &r.StartedAt, &r.FinishedAt,
		&r.UpdatedAt, &r.Message, &r.Freed, &removed, &skipped)
	if err != nil {
		return r, err
	}
	_ = json.Unmarshal(files, &r.Files)
	_ = json.Unmarshal(removed, &r.Removed)
	_ = json.Unmarshal(skipped, &r.Skipped)
	if r.Files == nil {
		r.Files = []SpaceFile{}
	}
	if r.Removed == nil {
		r.Removed = []SpaceRemoved{}
	}
	if r.Skipped == nil {
		r.Skipped = []SpaceSkipped{}
	}
	return r, nil
}

// ErrSpaceRunActive is a deletion asked of a server that already has one.
var ErrSpaceRunActive = errors.New("this server already has a deletion going or waiting; " +
	"wait for it to finish or take it back")

// ErrSpaceRunNotFound is a deletion that does not exist.
var ErrSpaceRunNotFound = errors.New("no such deletion")

// maxSpaceDelete is the most files one deletion names; the agent refuses more.
const maxSpaceDelete = 50

// spaceDeletable are the kinds deleted by hand from the console; "" is a
// file the path says nothing about. The agent keeps the same list.
var spaceDeletable = map[string]bool{"": true, "dump": true, "archive": true, "packages": true, "trash": true}

// spacePlan is a deletion planned from a report.
type spacePlan struct {
	Mount   string
	Files   []SpaceFile
	Bytes   int64
	Summary string
}

// planSpaceDelete plans deleting paths on the filesystem at mount, from the
// report's own list of largest files there: nothing else can be named.
func planSpaceDelete(r SpaceReport, mount string, paths []string) (spacePlan, error) {
	var fs *SpaceFS
	for i := range r.Filesystems {
		if r.Filesystems[i].Mount == mount {
			fs = &r.Filesystems[i]
		}
	}
	if fs == nil {
		return spacePlan{}, fmt.Errorf("this server's last walk has no filesystem at %q; scan it again", mount)
	}
	if len(paths) == 0 {
		return spacePlan{}, fmt.Errorf("pick the files to delete")
	}
	if len(paths) > maxSpaceDelete {
		return spacePlan{}, fmt.Errorf("pick at most %d files at once", maxSpaceDelete)
	}
	listed := make(map[string]SpaceFile, len(fs.Largest))
	for _, f := range fs.Largest {
		listed[f.Path] = f
	}
	p := spacePlan{Mount: mount}
	seen := map[string]bool{}
	for _, name := range paths {
		f, ok := listed[name]
		switch {
		case seen[name]:
			continue
		case !ok || path.Clean(name) != name:
			return spacePlan{}, fmt.Errorf("%s is not in the last walk's largest files on %s; scan again", name, mount)
		case !spaceDeletable[f.Kind]:
			return spacePlan{}, fmt.Errorf("%s is %s and is not deleted from here", name, spaceKindName(f.Kind))
		}
		seen[name] = true
		p.Files = append(p.Files, f)
		p.Bytes += f.Bytes
	}
	noun := "files"
	if len(p.Files) == 1 {
		noun = "file"
	}
	p.Summary = fmt.Sprintf("delete %d %s on %s, %s", len(p.Files), noun, mount, gbytes(p.Bytes))
	return p, nil
}

// spaceKindName names a kind of file in a sentence.
func spaceKindName(kind string) string {
	switch kind {
	case "log":
		return "a log (clean it from the Logs tab)"
	case "database":
		return "a database's file"
	case "container":
		return "a container's file"
	case "swap":
		return "swap"
	case "argus":
		return "Argus's own file"
	}
	return "a " + kind + " file"
}

type newSpaceRun struct {
	Hostname, AssetHostname string
	State                   string
	Plan                    spacePlan
	RequestedBy             string
}

// CreateSpaceRun creates a deletion, unless the server has one pending.
func (s *Store) CreateSpaceRun(ctx context.Context, n newSpaceRun) (DiskSpaceRun, error) {
	tx, err := s.db(ctx).Begin(ctx)
	if err != nil {
		return DiskSpaceRun{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('disk-space:' || lower($1)))`, n.Hostname); err != nil {
		return DiskSpaceRun{}, err
	}
	var pending int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM disk_space_runs
		 WHERE lower(hostname) = lower($1) AND state IN ('awaiting_approval','queued','running')`,
		n.Hostname).Scan(&pending); err != nil {
		return DiskSpaceRun{}, err
	}
	if pending > 0 {
		return DiskSpaceRun{}, ErrSpaceRunActive
	}
	files, err := json.Marshal(n.Plan.Files)
	if err != nil {
		return DiskSpaceRun{}, err
	}
	r, err := scanSpaceRun(tx.QueryRow(ctx, `
		INSERT INTO disk_space_runs (hostname, asset_hostname, state, mount, files, planned_bytes, summary, requested_by)
		VALUES ($1,$2,$3,$4,$5::jsonb,$6,$7,$8)
		RETURNING `+spaceRunCols, n.Hostname, n.AssetHostname, n.State, n.Plan.Mount, files, n.Plan.Bytes,
		n.Plan.Summary, n.RequestedBy))
	if err != nil {
		if isUniqueViolation(err) {
			return r, ErrSpaceRunActive
		}
		return r, err
	}
	return r, tx.Commit(ctx)
}

// SpaceRunByID reads a deletion.
func (s *Store) SpaceRunByID(ctx context.Context, id string) (DiskSpaceRun, error) {
	r, err := scanSpaceRun(s.db(ctx).QueryRow(ctx, `SELECT `+spaceRunCols+` FROM disk_space_runs WHERE id::text = $1`, id))
	if errors.Is(err, caduceus.ErrNoRows) {
		return r, ErrSpaceRunNotFound
	}
	return r, err
}

// SpaceRunsFor lists host's deletions, newest first.
func (s *Store) SpaceRunsFor(ctx context.Context, host string, limit int) ([]DiskSpaceRun, error) {
	rows, err := s.db(ctx).Query(ctx, `SELECT `+spaceRunCols+` FROM disk_space_runs
		WHERE lower(hostname) = lower($1) ORDER BY requested_at DESC LIMIT $2`, host, limit)
	return collectSpaceRuns(rows, err)
}

func collectSpaceRuns(rows *caduceus.Rows, err error) ([]DiskSpaceRun, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DiskSpaceRun{}
	for rows.Next() {
		r, err := scanSpaceRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// spaceRunToSend is the deletion to put on host's heartbeat reply, marking
// it sent: from then on it cannot be taken back.
func (s *Store) spaceRunToSend(ctx context.Context, host string) (*DiskSpaceRun, error) {
	r, err := scanSpaceRun(s.db(ctx).QueryRow(ctx, `
		UPDATE disk_space_runs SET sent_at = COALESCE(sent_at, now())
		 WHERE id = (SELECT id FROM disk_space_runs
		              WHERE lower(hostname) = lower($1) AND state IN ('queued','running')
		              ORDER BY requested_at LIMIT 1)
		RETURNING `+spaceRunCols, host))
	if errors.Is(err, caduceus.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// recordSpaceRunStatus keeps what the agent said about a deletion it was
// sent. It returns the deletion when the report ended it, so the end is
// audited once.
func (s *Store) recordSpaceRunStatus(ctx context.Context, host string, st SpaceRunStatus) (*DiskSpaceRun, error) {
	switch st.State {
	case RunRunning, RunDone, RunFailed, RunInterrupted:
	default:
		return nil, nil
	}
	if len(st.Removed) > maxSpaceDelete {
		st.Removed = st.Removed[:maxSpaceDelete]
	}
	if len(st.Skipped) > maxSpaceDelete {
		st.Skipped = st.Skipped[:maxSpaceDelete]
	}
	for i := range st.Removed {
		st.Removed[i].Path = clip(st.Removed[i].Path, maxSpacePath)
	}
	for i := range st.Skipped {
		st.Skipped[i].Path, st.Skipped[i].Why = clip(st.Skipped[i].Path, maxSpacePath), clip(st.Skipped[i].Why, 300)
	}
	removed, err := json.Marshal(nonNil(st.Removed))
	if err != nil {
		return nil, err
	}
	skipped, err := json.Marshal(nonNil(st.Skipped))
	if err != nil {
		return nil, err
	}
	row := s.db(ctx).QueryRow(ctx, `
		UPDATE disk_space_runs SET
		       state = $3, message = $4, freed = $5, removed = $6::jsonb, skipped = $7::jsonb,
		       started_at = COALESCE(started_at, now()),
		       finished_at = CASE WHEN $3 IN ('done','failed','interrupted') THEN now() ELSE NULL END,
		       updated_at = now()
		 WHERE id::text = $2 AND lower(hostname) = lower($1)
		   AND (state IN ('queued','running') OR (state = 'interrupted' AND message LIKE 'the server stopped reporting%'))
		   AND ((state, message, freed) IS DISTINCT FROM ($3, $4, $5) OR updated_at < now() - interval '5 minutes')
		RETURNING `+spaceRunCols, host, st.ID, st.State, clip(st.Message, 2000), max(st.Freed, 0), removed, skipped)
	r, err := scanSpaceRun(row)
	if errors.Is(err, caduceus.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !runFinished(r.State) {
		return nil, nil
	}
	return &r, nil
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// DecideSpaceRun approves or denies a deletion waiting for approval. The one
// who asked cannot decide it, unless own says nobody else could.
func (s *Store) DecideSpaceRun(ctx context.Context, id, by string, approve, own bool) (DiskSpaceRun, error) {
	r, err := s.SpaceRunByID(ctx, id)
	if err != nil {
		return r, err
	}
	if r.State != RunAwaitingApproval {
		return r, fmt.Errorf("%w: this deletion is %s, not waiting for approval", ErrRunState,
			strings.ReplaceAll(r.State, "_", " "))
	}
	if !own && strings.EqualFold(r.RequestedBy, by) {
		return r, errOwnRun{"a deletion you asked for is approved by another admin"}
	}
	next := RunDenied
	if approve {
		next = RunQueued
	}
	row := s.db(ctx).QueryRow(ctx, `
		UPDATE disk_space_runs SET state = $2, decided_by = $3, decided_at = now(), updated_at = now(),
		       finished_at = CASE WHEN $2 = 'denied' THEN now() ELSE NULL END,
		       message = CASE WHEN $2 = 'denied' THEN 'denied by ' || $3 ELSE message END
		 WHERE id::text = $1 AND state = 'awaiting_approval'
		RETURNING `+spaceRunCols, id, next, by)
	r, err = scanSpaceRun(row)
	if errors.Is(err, caduceus.ErrNoRows) {
		return r, fmt.Errorf("%w: someone decided this deletion already", ErrRunState)
	}
	if err != nil && isUniqueViolation(err) {
		return r, ErrSpaceRunActive
	}
	return r, err
}

// CancelSpaceRun takes back a deletion that has not reached the server.
func (s *Store) CancelSpaceRun(ctx context.Context, id, by string) (DiskSpaceRun, error) {
	row := s.db(ctx).QueryRow(ctx, `
		UPDATE disk_space_runs SET state = 'cancelled', finished_at = now(), updated_at = now(),
		       message = 'taken back by ' || $2
		 WHERE id::text = $1
		   AND (state = 'awaiting_approval' OR (state = 'queued' AND sent_at IS NULL))
		RETURNING `+spaceRunCols, id, by)
	r, err := scanSpaceRun(row)
	if errors.Is(err, caduceus.ErrNoRows) {
		cur, gerr := s.SpaceRunByID(ctx, id)
		if gerr != nil {
			return cur, gerr
		}
		return cur, fmt.Errorf("%w: the server has already started this deletion; it reports how it ended", ErrRunState)
	}
	return r, err
}

// expireStaleSpaceRuns ends deletions the server stopped reporting on. A
// deletion takes moments; an hour of silence is a server that is down.
func (s *Store) expireStaleSpaceRuns(ctx context.Context, host string) ([]DiskSpaceRun, error) {
	rows, err := s.db(ctx).Query(ctx, `
		UPDATE disk_space_runs SET state = 'interrupted', finished_at = now(), updated_at = now(),
		       message = 'the server stopped reporting on this deletion for an hour; scan it again to see what is left'
		 WHERE state IN ('queued','running') AND sent_at IS NOT NULL AND updated_at < now() - interval '1 hour'
		   AND sent_at < now() - interval '1 hour'
		   AND ($1 = '' OR lower(hostname) = lower($1))
		RETURNING `+spaceRunCols, host)
	return collectSpaceRuns(rows, err)
}
