package control

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus"
)

/*
Database maintenance runs (the project's db-maintenance design; tunnel's
maint.go says what a run is). This file is the record: one row per run in
db_maint_runs, from asked for, through waiting for approval and running, to
how it ended. maint_runs.go runs them; maint_routes.go is the API.

A run's state moves one way:

	waiting -> queued -> running -> (cancelling ->) done | failed | cancelled
	waiting -> denied | cancelled
	(waiting ->) scheduled -> queued: sent to the database's next window
	scheduled -> skipped | cancelled: no window any more, or withdrawn
	queued | running | cancelling -> interrupted (this control plane or its
	agent went away; the sweep finds it)

One run is queued or running on a database at a time
(db_maint_runs_one_active).
*/

// maintPrincipal is the access request a maintenance run waits on.
const maintPrincipal = "db:maint"

// maintStaleAfter is how long a queued or running run may go without a
// word before the sweep calls it interrupted. A running job writes its
// progress every few seconds.
const maintStaleAfter = 2 * time.Minute

// MaintRun is one maintenance run.
type MaintRun struct {
	ID          string                `json:"id"`
	DatabaseID  string                `json:"databaseId"`
	Kind        string                `json:"kind"`
	Target      tunnel.MaintTarget    `json:"target"`
	Statement   string                `json:"statement"`
	Weight      string                `json:"weight"`
	State       string                `json:"state"`
	Stage       string                `json:"stage,omitempty"`
	Error       string                `json:"error,omitempty"`
	RequestedBy string                `json:"requestedBy"`
	RequestID   *string               `json:"requestId,omitempty"`
	DecidedBy   *string               `json:"decidedBy,omitempty"`
	CancelledBy *string               `json:"cancelledBy,omitempty"`
	Progress    *tunnel.MaintProgress `json:"progress,omitempty"`
	BytesBefore int64                 `json:"bytesBefore,omitempty"`
	BytesAfter  int64                 `json:"bytesAfter,omitempty"`
	CleanedUp   []string              `json:"cleanedUp"`
	// Options are a kind's settings (pg.autovacuum), and Undo the settings
	// that put the table back as it was before this run.
	Options      map[string]string `json:"options,omitempty"`
	Undo         map[string]string `json:"undo,omitempty"`
	CleanupError string            `json:"cleanupError,omitempty"`
	// RanAs is, for pg.as_owner, the owner the statement ran as.
	RanAs string `json:"ranAs,omitempty"`
	// PlanID and PlanVersion are the plan that started it; WindowStart and
	// WindowEnd the window it ran in, or the one a scheduled run waits for.
	PlanID      *string    `json:"planId,omitempty"`
	PlanVersion *int       `json:"planVersion,omitempty"`
	WindowStart *time.Time `json:"windowStart,omitempty"`
	WindowEnd   *time.Time `json:"windowEnd,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`
	StartedAt   *time.Time `json:"startedAt,omitempty"`
	FinishedAt  *time.Time `json:"finishedAt,omitempty"`
	UpdatedAt   time.Time  `json:"updatedAt"`
}

// Active says the run is queued or running: it holds the database's one
// slot.
func (r MaintRun) Active() bool {
	switch r.State {
	case "queued", "running", "cancelling":
		return true
	}
	return false
}

var (
	// ErrMaintRunNotFound is a run that does not exist, or not on this
	// database.
	ErrMaintRunNotFound = errors.New("no such maintenance run")
	// ErrMaintBusy is a second run while one is going on the database.
	ErrMaintBusy = errors.New("another maintenance run is going on this database; wait for it, or cancel it")
)

const maintCols = `id::text, database_id::text, kind, target, statement, weight, state, stage, error, requested_by,
	request_id::text, decided_by, cancelled_by, progress, bytes_before, bytes_after, cleaned_up, cleanup_error,
	created_at, started_at, finished_at, updated_at, options, undo, plan_id::text, plan_version, window_start, window_end, ran_as`

func scanMaintRun(row rowScanner) (MaintRun, error) {
	var (
		r                                        MaintRun
		target, progress, cleaned, options, undo []byte
	)
	err := row.Scan(&r.ID, &r.DatabaseID, &r.Kind, &target, &r.Statement, &r.Weight, &r.State, &r.Stage, &r.Error,
		&r.RequestedBy, &r.RequestID, &r.DecidedBy, &r.CancelledBy, &progress, &r.BytesBefore, &r.BytesAfter,
		&cleaned, &r.CleanupError, &r.CreatedAt, &r.StartedAt, &r.FinishedAt, &r.UpdatedAt, &options, &undo,
		&r.PlanID, &r.PlanVersion, &r.WindowStart, &r.WindowEnd, &r.RanAs)
	if err != nil {
		return r, err
	}
	_ = json.Unmarshal(target, &r.Target)
	if len(progress) > 0 && string(progress) != "null" {
		var p tunnel.MaintProgress
		if json.Unmarshal(progress, &p) == nil {
			r.Progress = &p
		}
	}
	_ = json.Unmarshal(cleaned, &r.CleanedUp)
	if r.CleanedUp == nil {
		r.CleanedUp = []string{}
	}
	_ = json.Unmarshal(options, &r.Options)
	if len(undo) > 0 && string(undo) != "null" {
		_ = json.Unmarshal(undo, &r.Undo)
	}
	return r, nil
}

// CreateMaintRun records a run, waiting for approval or queued to start.
func (s *Store) CreateMaintRun(ctx context.Context, r MaintRun) (MaintRun, error) {
	target, err := json.Marshal(r.Target)
	if err != nil {
		return r, err
	}
	opts := []byte("{}")
	if len(r.Options) > 0 {
		opts, _ = json.Marshal(r.Options)
	}
	var undo *string
	if r.Undo != nil {
		b, _ := json.Marshal(r.Undo)
		u := string(b)
		undo = &u
	}
	out, err := scanMaintRun(s.db(ctx).QueryRow(ctx, `INSERT INTO db_maint_runs
		(database_id, kind, target, statement, weight, state, requested_by, options, undo, plan_id, plan_version,
		 window_start, window_end, decided_by)
		VALUES ($1::uuid, $2, $3::jsonb, $4, $5, $6, $7, $8::jsonb, $9::jsonb, $10::uuid, $11, $12, $13, $14) RETURNING `+maintCols,
		r.DatabaseID, r.Kind, string(target), r.Statement, r.Weight, r.State, r.RequestedBy, string(opts), undo,
		r.PlanID, r.PlanVersion, r.WindowStart, r.WindowEnd, r.DecidedBy))
	if err != nil && isUniqueViolation(err) {
		return r, ErrMaintBusy
	}
	return out, err
}

// MaintRun is one run by id.
func (s *Store) MaintRun(ctx context.Context, id string) (MaintRun, error) {
	r, err := scanMaintRun(s.db(ctx).QueryRow(ctx, `SELECT `+maintCols+` FROM db_maint_runs WHERE id = $1::uuid`, id))
	if errors.Is(err, caduceus.ErrNoRows) || notUUID(err) {
		return r, ErrMaintRunNotFound
	}
	return r, err
}

// MaintRunByRequest is the run an approval request stands for.
func (s *Store) MaintRunByRequest(ctx context.Context, requestID string) (MaintRun, error) {
	r, err := scanMaintRun(s.db(ctx).QueryRow(ctx, `SELECT `+maintCols+` FROM db_maint_runs WHERE request_id = $1::uuid`, requestID))
	if errors.Is(err, caduceus.ErrNoRows) || notUUID(err) {
		return r, ErrMaintRunNotFound
	}
	return r, err
}

// MaintRuns lists a database's runs, newest first, before the given time
// when it is set (the next page of History).
func (s *Store) MaintRuns(ctx context.Context, dbID string, before *time.Time, limit int) ([]MaintRun, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db(ctx).Query(ctx, `SELECT `+maintCols+` FROM db_maint_runs
		WHERE database_id = $1::uuid AND ($2::timestamptz IS NULL OR created_at < $2)
		ORDER BY created_at DESC LIMIT $3`, dbID, before, limit)
	if err != nil {
		if notUUID(err) {
			return nil, ErrDatabaseNotFound
		}
		return nil, err
	}
	defer rows.Close()
	out := []MaintRun{}
	for rows.Next() {
		r, err := scanMaintRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LinkMaintRequest records the approval request a waiting run stands for.
func (s *Store) LinkMaintRequest(ctx context.Context, id, requestID string) error {
	_, err := s.db(ctx).Exec(ctx, `UPDATE db_maint_runs SET request_id = $2::uuid, updated_at = now() WHERE id = $1::uuid`, id, requestID)
	return err
}

// MoveMaintRun changes a run's state from one of from to to, and says
// whether it did: a run that moved on meanwhile is left as it is. Moving
// into the active slot while another run holds it is ErrMaintBusy.
func (s *Store) MoveMaintRun(ctx context.Context, id string, from []string, to, stage, errText string) (bool, error) {
	tag, err := s.db(ctx).Exec(ctx, `UPDATE db_maint_runs SET state = $3,
		stage = CASE WHEN $4 = '' THEN stage ELSE $4 END,
		error = CASE WHEN $5 = '' THEN error ELSE $5 END,
		started_at = CASE WHEN $3 = 'running' THEN now() ELSE started_at END,
		finished_at = CASE WHEN $3 IN ('done', 'failed', 'cancelled', 'denied', 'interrupted', 'skipped') THEN now() ELSE finished_at END,
		updated_at = now()
		WHERE id = $1::uuid AND state = ANY($2::text[])`, id, from, to, stage, errText)
	if err != nil {
		if isUniqueViolation(err) {
			return false, ErrMaintBusy
		}
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// DecideMaintRun records who decided a waiting run.
func (s *Store) DecideMaintRun(ctx context.Context, id, by string) error {
	_, err := s.db(ctx).Exec(ctx, `UPDATE db_maint_runs SET decided_by = $2, updated_at = now() WHERE id = $1::uuid`, id, by)
	return err
}

// CancellingMaintRun marks a running run as being cancelled, by whom.
func (s *Store) CancellingMaintRun(ctx context.Context, id, by string) (bool, error) {
	tag, err := s.db(ctx).Exec(ctx, `UPDATE db_maint_runs SET state = 'cancelling', cancelled_by = $2, updated_at = now()
		WHERE id = $1::uuid AND state IN ('queued', 'running')`, id, by)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// MaintRunProgress keeps a running run's latest progress.
func (s *Store) MaintRunProgress(ctx context.Context, id, stage string, p *tunnel.MaintProgress) error {
	var b []byte
	if p != nil {
		b, _ = json.Marshal(p)
	}
	_, err := s.db(ctx).Exec(ctx, `UPDATE db_maint_runs SET stage = CASE WHEN $2 = '' THEN stage ELSE $2 END,
		progress = coalesce($3::jsonb, progress), updated_at = now()
		WHERE id = $1::uuid AND state IN ('running', 'cancelling')`, id, stage, nullJSON(b))
	return err
}

// FinishMaintRun records how a run ended.
func (s *Store) FinishMaintRun(ctx context.Context, id, state, stage, errText string, m *tunnel.MaintResult) error {
	var before, after int64
	cleaned, cleanupErr, ranAs := []byte("[]"), "", ""
	if m != nil {
		before, after, cleanupErr, ranAs = m.BytesBefore, m.BytesAfter, m.CleanupError, m.RanAs
		if len(m.CleanedUp) > 0 {
			cleaned, _ = json.Marshal(m.CleanedUp)
		}
	}
	// The undo is kept only for a run that changed something.
	var undo *string
	if m != nil && len(m.Before) > 0 && state == "done" {
		b, _ := json.Marshal(m.Before)
		u := string(b)
		undo = &u
	}
	_, err := s.db(ctx).Exec(ctx, `UPDATE db_maint_runs SET state = $2, stage = $3, error = $4,
		bytes_before = $5, bytes_after = $6, cleaned_up = $7::jsonb, cleanup_error = $8,
		undo = $9::jsonb, ran_as = $10, finished_at = now(), updated_at = now()
		WHERE id = $1::uuid AND state IN ('queued', 'running', 'cancelling')`,
		id, state, stage, errText, before, after, string(cleaned), cleanupErr, undo, ranAs)
	return err
}

// InterruptStaleMaintRuns ends the queued and running runs nothing has
// reported on for longer than after: the control plane that ran them, or
// their agent, went away. Waiting runs whose request was settled without
// a decision (it expired) end as cancelled.
func (s *Store) InterruptStaleMaintRuns(ctx context.Context, after time.Duration) ([]MaintRun, error) {
	rows, err := s.db(ctx).Query(ctx, `UPDATE db_maint_runs SET state = 'interrupted',
		error = 'nothing was heard from it for '||$1::text||' seconds: the control plane or the agent restarted while it ran. If it was still running in Postgres, the agent cancelled it when the connection dropped.',
		finished_at = now(), updated_at = now()
		WHERE state IN ('queued', 'running', 'cancelling') AND updated_at < now() - make_interval(secs => $1::int)
		RETURNING `+maintCols, int(after.Seconds()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MaintRun
	for rows.Next() {
		r, err := scanMaintRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	_, err = s.db(ctx).Exec(ctx, `UPDATE db_maint_runs r SET state = 'cancelled',
		error = 'its approval request ended without a decision', finished_at = now(), updated_at = now()
		FROM access_requests q WHERE r.request_id = q.id AND r.state = 'waiting' AND q.state NOT IN ('pending', 'approved')`)
	return out, err
}

// queryMaintRuns reads runs by a condition.
func (s *Store) queryMaintRuns(ctx context.Context, where string, args ...any) ([]MaintRun, error) {
	rows, err := s.db(ctx).Query(ctx, `SELECT `+maintCols+` FROM db_maint_runs `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MaintRun{}
	for rows.Next() {
		r, err := scanMaintRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ScheduledMaintRuns lists the runs waiting for a window, oldest first: on
// one database, or on all when dbID is "".
func (s *Store) ScheduledMaintRuns(ctx context.Context, dbID string) ([]MaintRun, error) {
	if dbID == "" {
		return s.queryMaintRuns(ctx, `WHERE state = 'scheduled' ORDER BY created_at, id`)
	}
	return s.queryMaintRuns(ctx, `WHERE state = 'scheduled' AND database_id = $1::uuid ORDER BY created_at, id`, dbID)
}

// MaintRunsPastWindow lists the runs still going after their window
// closed.
func (s *Store) MaintRunsPastWindow(ctx context.Context, now time.Time) ([]MaintRun, error) {
	return s.queryMaintRuns(ctx, `WHERE state IN ('queued', 'running') AND window_end IS NOT NULL AND window_end <= $1
		ORDER BY created_at`, now)
}

// MaintRunActive says whether a run holds the database's one slot.
func (s *Store) MaintRunActive(ctx context.Context, dbID string) (bool, error) {
	var n int
	err := s.db(ctx).QueryRow(ctx, `SELECT count(*) FROM db_maint_runs WHERE database_id = $1::uuid
		AND state IN ('queued', 'running', 'cancelling')`, dbID).Scan(&n)
	return n > 0, err
}

// QueueScheduledMaintRun moves a scheduled run into the window open now.
func (s *Store) QueueScheduledMaintRun(ctx context.Context, id string, start, end time.Time) (bool, error) {
	tag, err := s.db(ctx).Exec(ctx, `UPDATE db_maint_runs SET state = 'queued', window_start = $2, window_end = $3,
		updated_at = now() WHERE id = $1::uuid AND state = 'scheduled'`, id, start, end)
	if err != nil {
		if isUniqueViolation(err) {
			return false, ErrMaintBusy
		}
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// MaintWindowRuns says what ran on a database in the window that opened
// at start, by kind and target (maintKey), whatever became of it: a window
// tries each thing once.
func (s *Store) MaintWindowRuns(ctx context.Context, dbID string, start time.Time) (map[string]bool, error) {
	runs, err := s.queryMaintRuns(ctx, `WHERE database_id = $1::uuid AND window_start = $2`, dbID, start)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, r := range runs {
		out[maintKey(r.Kind, r.Target, r.Options)] = true
	}
	return out, nil
}
