package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus"
)

/*
Maintenance plans (the project's db-maintenance design, PR 3): work that
runs itself inside a weekly window on the database's server clock, such as
"vacuum where dead rows are due, Sundays 02:00 for three hours". A plan's
work is a list of Due rules (maint_due.go); in its window the scheduler
(maint_scheduler.go) runs the fix of each matching Due item, one at a time.

A plan is like a package update rule: creating or changing it is the
approval, recorded with its version, and every run it starts names the plan
and its approver. Where a database's changes wait for approval, a change
waits in pending, as the whole plan it would become, until someone else
decides it; the version in force goes on meanwhile. Turning a plan off or
deleting it never waits.

What locks a table never goes in a plan, and the only thing a plan drops is
the invalid copy a cancelled or failed REINDEX CONCURRENTLY left behind.
*/

// MaintPlanWork is one thing a plan fixes: a Due rule.
type MaintPlanWork struct {
	Rule string `json:"rule"`
}

// maintPlanRules are the Due rules a plan may take on, per engine, in the
// order the console lists them.
var maintPlanRules = map[string][]string{
	tunnel.EnginePostgres:   {"stale-stats", "dead-rows", "wraparound", "index-bloat", "invalid-index"},
	tunnel.EngineMSSQL:      {"stale-stats", "fragmented-index", "resumable", "checkdb", "msdb-history", "errorlog"},
	tunnel.EngineMySQL:      {"stale-stats", "data-free"},
	tunnel.EngineMongoDB:    {"validate", "free-space"},
	tunnel.EngineClickHouse: {"parts"},
	tunnel.EngineRedis:      {"aof", "fragmentation"},
}

// planRules are the rules a plan on engine may take on.
func planRules(engine string) []string {
	if engine == "" {
		engine = tunnel.EnginePostgres
	}
	return maintPlanRules[engine]
}

// maintPlanWords names a plan's work in the approval text and the audit.
var maintPlanWords = map[string]string{
	"stale-stats":      "update statistics that are stale",
	"dead-rows":        "vacuum tables with many dead rows",
	"wraparound":       "freeze tables past their freeze age",
	"index-bloat":      "rebuild bloated indexes concurrently",
	"invalid-index":    "drop the invalid copies cancelled rebuilds left",
	"fragmented-index": "reorganize or rebuild fragmented indexes online",
	"resumable":        "resume paused rebuilds",
	"checkdb":          "run CHECKDB when it is due",
	"msdb-history":     "clear msdb's old backup and job history",
	"errorlog":         "cycle the error log",
	"data-free":        "optimize tables with much free space online",
	"validate":         "validate each collection once a month",
	"free-space":       "compact collections with much free space, a secondary at a time",
	"parts":            "merge partitions with too many parts",
	"aof":              "rewrite the append-only file when it has grown",
	"fragmentation":    "defragment memory, or give empty pages back, when it is fragmented",
}

// MaintPlanSpec is what a person sets on a plan.
type MaintPlanSpec struct {
	Name        string          `json:"name"`
	Enabled     bool            `json:"enabled"`
	WindowDays  []int           `json:"windowDays"`
	WindowStart int             `json:"windowStart"`
	WindowLen   int             `json:"windowLen"`
	Work        []MaintPlanWork `json:"work"`
}

// MaintPlan is a plan as stored: the spec in force, and a change waiting.
type MaintPlan struct {
	ID         string `json:"id"`
	DatabaseID string `json:"databaseId"`
	MaintPlanSpec
	Version    int              `json:"version"`
	Pending    *maintPlanChange `json:"pending,omitempty"`
	RequestID  *string          `json:"requestId,omitempty"`
	ChangedBy  string           `json:"changedBy"`
	ApprovedBy *string          `json:"approvedBy,omitempty"`
	CreatedAt  time.Time        `json:"createdAt"`
	UpdatedAt  time.Time        `json:"updatedAt"`
	// NextWindow is when its window next opens, or the start of the one
	// open now; only on reads for the console.
	NextWindow *time.Time `json:"nextWindow,omitempty"`
	InWindow   bool       `json:"inWindow,omitempty"`
}

// maintPlanChange is a change waiting for approval, and who asked.
type maintPlanChange struct {
	MaintPlanSpec
	By string `json:"by"`
}

// ErrMaintPlanNotFound is a plan that does not exist on this database.
var ErrMaintPlanNotFound = errors.New("no such maintenance plan")

// validate checks and tidies a spec for a database of engine.
func (p *MaintPlanSpec) validate(engine string) error {
	p.Name = strings.TrimSpace(p.Name)
	if p.Name == "" || len(p.Name) > 80 {
		return errors.New("name the plan, in at most 80 characters")
	}
	if len(p.WindowDays) == 0 {
		return errors.New("pick at least one day for its window")
	}
	slices.Sort(p.WindowDays)
	p.WindowDays = slices.Compact(p.WindowDays)
	for _, d := range p.WindowDays {
		if d < 0 || d > 6 {
			return errors.New("window days are 0 (Sunday) to 6 (Saturday)")
		}
	}
	if p.WindowStart < 0 || p.WindowStart > 1439 {
		return errors.New("the window starts between 00:00 and 23:59")
	}
	if p.WindowLen < 30 || p.WindowLen > 720 {
		return errors.New("a window is 30 minutes to 12 hours long")
	}
	seen := map[string]bool{}
	work := p.Work[:0:0]
	for _, w := range p.Work {
		if rules := planRules(engine); !slices.Contains(rules, w.Rule) {
			return fmt.Errorf("a plan cannot take on %q; it takes %s", w.Rule, strings.Join(rules, ", "))
		}
		if !seen[w.Rule] {
			seen[w.Rule] = true
			work = append(work, w)
		}
	}
	if len(work) == 0 {
		return errors.New("give the plan something to do")
	}
	p.Work = work
	return nil
}

// does says whether the spec takes on rule.
func (p MaintPlanSpec) does(rule string) bool {
	return slices.ContainsFunc(p.Work, func(w MaintPlanWork) bool { return w.Rule == rule })
}

// rule is the plan's window as a package rule, whose window maths it
// shares.
func (p MaintPlanSpec) rule() PackageRule {
	return PackageRule{Mode: PackagesAll, WindowDays: p.WindowDays, WindowStartMinute: p.WindowStart, WindowMinutes: p.WindowLen}
}

// window is the window p is in at now on a clock offset minutes from UTC:
// its start and end, and whether it is in one.
func (p MaintPlanSpec) window(now time.Time, offset int) (time.Time, time.Time, bool) {
	start, ok := p.rule().windowStart(now, offset)
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	return start, start.Add(time.Duration(p.WindowLen) * time.Minute), true
}

// next is when p's window next opens after now, or the start of the one
// open now.
func (p MaintPlanSpec) next(now time.Time, offset int) *time.Time {
	return p.rule().nextWindow(now, offset)
}

// words is the spec in a sentence, for the approval and the audit.
func (p MaintPlanSpec) words() string {
	days := make([]string, len(p.WindowDays))
	for i, d := range p.WindowDays {
		days[i] = time.Weekday(d).String()[:3]
	}
	work := make([]string, len(p.Work))
	for i, w := range p.Work {
		work[i] = maintPlanWords[w.Rule]
	}
	end := (p.WindowStart + p.WindowLen) % 1440
	state := ""
	if !p.Enabled {
		state = " (off)"
	}
	return fmt.Sprintf("plan %q%s: %s %02d:%02d to %02d:%02d server time; %s", p.Name, state, strings.Join(days, ", "),
		p.WindowStart/60, p.WindowStart%60, end/60, end%60, strings.Join(work, "; "))
}

/* ── Store ──────────────────────────────────────────────────────────────── */

const maintPlanCols = `id::text, database_id::text, name, version, enabled, window_days, window_start, window_len, work,
	pending, request_id::text, changed_by, approved_by, created_at, updated_at`

func scanMaintPlan(row rowScanner) (MaintPlan, error) {
	var (
		p             MaintPlan
		days          []int32
		work, pending []byte
	)
	err := row.Scan(&p.ID, &p.DatabaseID, &p.Name, &p.Version, &p.Enabled, &days, &p.WindowStart, &p.WindowLen, &work,
		&pending, &p.RequestID, &p.ChangedBy, &p.ApprovedBy, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return p, err
	}
	p.WindowDays = make([]int, len(days))
	for i, d := range days {
		p.WindowDays[i] = int(d)
	}
	_ = json.Unmarshal(work, &p.Work)
	if p.Work == nil {
		p.Work = []MaintPlanWork{}
	}
	if len(pending) > 0 && string(pending) != "null" {
		var c maintPlanChange
		if json.Unmarshal(pending, &c) == nil {
			p.Pending = &c
		}
	}
	return p, nil
}

func (s *Store) queryMaintPlans(ctx context.Context, where string, args ...any) ([]MaintPlan, error) {
	rows, err := s.db(ctx).Query(ctx, `SELECT `+maintPlanCols+` FROM db_maint_plans `+where+` ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MaintPlan{}
	for rows.Next() {
		p, err := scanMaintPlan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// MaintPlans lists a database's plans, oldest first.
func (s *Store) MaintPlans(ctx context.Context, dbID string) ([]MaintPlan, error) {
	return s.queryMaintPlans(ctx, `WHERE database_id = $1::uuid`, dbID)
}

// ActiveMaintPlans lists every plan in force and turned on, across the
// organization's databases.
func (s *Store) ActiveMaintPlans(ctx context.Context) ([]MaintPlan, error) {
	return s.queryMaintPlans(ctx, `WHERE enabled AND version > 0`)
}

// MaintPlan reads one plan.
func (s *Store) MaintPlan(ctx context.Context, id string) (MaintPlan, error) {
	if !uuidRE.MatchString(id) {
		return MaintPlan{}, ErrMaintPlanNotFound
	}
	p, err := scanMaintPlan(s.db(ctx).QueryRow(ctx, `SELECT `+maintPlanCols+` FROM db_maint_plans WHERE id = $1::uuid`, id))
	if errors.Is(err, caduceus.ErrNoRows) {
		return p, ErrMaintPlanNotFound
	}
	return p, err
}

// MaintPlanByRequest reads the plan whose change waits on a request.
func (s *Store) MaintPlanByRequest(ctx context.Context, requestID string) (MaintPlan, error) {
	p, err := scanMaintPlan(s.db(ctx).QueryRow(ctx, `SELECT `+maintPlanCols+` FROM db_maint_plans WHERE request_id = $1::uuid`, requestID))
	if errors.Is(err, caduceus.ErrNoRows) {
		return p, ErrMaintPlanNotFound
	}
	return p, err
}

func planDays(d []int) []int32 {
	out := make([]int32, len(d))
	for i, v := range d {
		out[i] = int32(v)
	}
	return out
}

// CreateMaintPlan records a new plan: in force at version 1, or, when
// pending, off at version 0 until its approval.
func (s *Store) CreateMaintPlan(ctx context.Context, dbID string, spec MaintPlanSpec, by string, pending bool) (MaintPlan, error) {
	work, _ := json.Marshal(spec.Work)
	version, enabled := 1, spec.Enabled
	var change *string
	if pending {
		version, enabled = 0, false
		b, _ := json.Marshal(maintPlanChange{MaintPlanSpec: spec, By: by})
		c := string(b)
		change = &c
	}
	return scanMaintPlan(s.db(ctx).QueryRow(ctx, `INSERT INTO db_maint_plans
		(database_id, name, version, enabled, window_days, window_start, window_len, work, pending, changed_by)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8::jsonb, $9::jsonb, $10) RETURNING `+maintPlanCols,
		dbID, spec.Name, version, enabled, planDays(spec.WindowDays), spec.WindowStart, spec.WindowLen, string(work), change, by))
}

// ApplyMaintPlan puts spec in force as the next version, clearing any
// change that waited.
func (s *Store) ApplyMaintPlan(ctx context.Context, id string, spec MaintPlanSpec, by string, approvedBy *string) (MaintPlan, error) {
	work, _ := json.Marshal(spec.Work)
	p, err := scanMaintPlan(s.db(ctx).QueryRow(ctx, `UPDATE db_maint_plans SET name = $2, enabled = $3, window_days = $4,
		window_start = $5, window_len = $6, work = $7::jsonb, version = version + 1, pending = NULL, request_id = NULL,
		changed_by = $8, approved_by = $9, updated_at = now()
		WHERE id = $1::uuid RETURNING `+maintPlanCols,
		id, spec.Name, spec.Enabled, planDays(spec.WindowDays), spec.WindowStart, spec.WindowLen, string(work), by, approvedBy))
	if errors.Is(err, caduceus.ErrNoRows) {
		return p, ErrMaintPlanNotFound
	}
	return p, err
}

// PendMaintPlan records a change that waits for approval, unless one
// already waits: false then.
func (s *Store) PendMaintPlan(ctx context.Context, id string, spec MaintPlanSpec, by string) (bool, error) {
	b, _ := json.Marshal(maintPlanChange{MaintPlanSpec: spec, By: by})
	tag, err := s.db(ctx).Exec(ctx, `UPDATE db_maint_plans SET pending = $2::jsonb, updated_at = now()
		WHERE id = $1::uuid AND pending IS NULL`, id, string(b))
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// LinkMaintPlanRequest records the request a plan's change waits on.
func (s *Store) LinkMaintPlanRequest(ctx context.Context, id, requestID string) error {
	_, err := s.db(ctx).Exec(ctx, `UPDATE db_maint_plans SET request_id = $2::uuid, updated_at = now() WHERE id = $1::uuid`, id, requestID)
	return err
}

// DropMaintPlanChange forgets a change that was denied or withdrawn; a
// plan that was never approved goes with it.
func (s *Store) DropMaintPlanChange(ctx context.Context, id string) error {
	if _, err := s.db(ctx).Exec(ctx, `DELETE FROM db_maint_plans WHERE id = $1::uuid AND version = 0`, id); err != nil {
		return err
	}
	_, err := s.db(ctx).Exec(ctx, `UPDATE db_maint_plans SET pending = NULL, request_id = NULL, updated_at = now()
		WHERE id = $1::uuid`, id)
	return err
}

// DeleteMaintPlan removes a plan. The runs it started keep their record.
func (s *Store) DeleteMaintPlan(ctx context.Context, id string) error {
	_, err := s.db(ctx).Exec(ctx, `DELETE FROM db_maint_plans WHERE id = $1::uuid`, id)
	return err
}

/* ── Approval ───────────────────────────────────────────────────────────── */

// maintPlanNeedsApproval says whether changing from (nil for a new plan)
// to spec on db waits for someone else: only where the database's changes
// do, and never to turn a plan off.
func maintPlanNeedsApproval(db Database, from *MaintPlan, spec MaintPlanSpec) bool {
	if !db.WritesNeedApproval() {
		return false
	}
	if from == nil {
		return true
	}
	off := from.MaintPlanSpec
	off.Enabled = false
	return !(spec.Enabled == false && slices.Equal(spec.WindowDays, off.WindowDays) && spec.Name == off.Name &&
		spec.WindowStart == off.WindowStart && spec.WindowLen == off.WindowLen && slices.Equal(spec.Work, off.Work))
}

// askMaintPlan files the approval request for a plan's pending change.
func (a *API) askMaintPlan(ctx context.Context, db Database, p MaintPlan, spec MaintPlanSpec, by, reason string) error {
	just := "Maintenance " + spec.words() + " on " + db.Name
	if r := strings.TrimSpace(reason); r != "" {
		just += " — " + clip(r, 500)
	}
	req, err := a.store.CreateRequest(ctx, AccessRequest{RequesterEmail: by, AssetHostnames: []string{db.Hostname},
		Principal: maintPrincipal, Justification: just, DurationMinutes: maintApprovalMin})
	if err != nil {
		_ = a.store.DropMaintPlanChange(ctx, p.ID)
		return err
	}
	if err := a.store.LinkMaintPlanRequest(ctx, p.ID, req.ID); err != nil {
		return err
	}
	a.auditDB(ctx, "db.maint_plan_requested", "notice", by, db.Hostname,
		fmt.Sprintf("Asked to change maintenance on %s: %s. Waiting for an approver (request %s, plan %s).", db.Name, spec.words(), req.ID, p.ID))
	if _, ok := a.approveByPolicy(ctx, req, db.Label, "Maintenance plan on "+db.Name+": "+spec.Name); !ok {
		a.alertRequestWaiting(ctx, req)
	}
	return nil
}

// maintPlanDecided carries an approval request's outcome to the plan
// change it stands for.
func (a *API) maintPlanDecided(ctx context.Context, requestID, decision, by, note string) {
	p, err := a.store.MaintPlanByRequest(ctx, requestID)
	if err != nil || p.Pending == nil {
		return
	}
	db, err := a.store.Database(ctx, p.DatabaseID)
	if err != nil {
		return
	}
	spec := p.Pending.MaintPlanSpec
	switch decision {
	case "approved":
		if _, err := a.store.ApplyMaintPlan(ctx, p.ID, spec, p.Pending.By, &by); err != nil {
			a.log.Error("maintenance plan: could not apply an approved change", "plan", p.ID, "error", err)
			return
		}
		a.auditDB(ctx, "db.maint_plan_approved", "notice", by, db.Hostname,
			fmt.Sprintf("Approved maintenance on %s, asked by %s: %s (plan %s, version %d).", db.Name, p.Pending.By, spec.words(), p.ID, p.Version+1))
	default:
		if err := a.store.DropMaintPlanChange(ctx, p.ID); err != nil {
			return
		}
		what := "Denied"
		if decision != "denied" {
			what = "Withdrew"
		}
		a.auditDB(ctx, "db.maint_plan_"+decision, "notice", by, db.Hostname,
			fmt.Sprintf("%s a maintenance plan change on %s, asked by %s: %s (plan %s). %s", what, db.Name, p.Pending.By, spec.words(), p.ID, note))
	}
}

/* ── API ────────────────────────────────────────────────────────────────── */

// maintPlansView fills the panel's read with db's plans and windows.
func (a *API) maintPlansView(ctx context.Context, db Database, v *maintView, now time.Time) error {
	plans, err := a.store.MaintPlans(ctx, db.ID)
	if err != nil {
		return err
	}
	v.ClockOffset = a.maintClock(ctx, db, now)
	for i := range plans {
		p := &plans[i]
		if !p.Enabled || p.Version == 0 {
			continue
		}
		_, _, p.InWindow = p.window(now, v.ClockOffset)
		p.NextWindow = p.next(now, v.ClockOffset)
		if p.NextWindow != nil && (v.NextWindow == nil || p.NextWindow.Before(*v.NextWindow)) {
			v.NextWindow = p.NextWindow
		}
	}
	v.Plans = plans
	return nil
}

// nextMaintWindow is db's next window of a plan turned on: the one open now
// while it has room left, else the soonest after; nil when it has none.
func (a *API) nextMaintWindow(ctx context.Context, db Database, now time.Time) (*time.Time, *time.Time, error) {
	plans, err := a.store.MaintPlans(ctx, db.ID)
	if err != nil {
		return nil, nil, err
	}
	offset := a.maintClock(ctx, db, now)
	var start, end *time.Time
	for _, p := range plans {
		if !p.Enabled || p.Version == 0 {
			continue
		}
		s, e, open := p.window(now, offset)
		if !open || e.Sub(now) < maintPlanTail {
			// The next one to open: after this one when it is open.
			from := now
			if open {
				from = e
			}
			n := p.rule().nextWindow(from, offset)
			if n == nil {
				continue
			}
			s, e = *n, n.Add(time.Duration(p.WindowLen)*time.Minute)
		}
		if start == nil || s.Before(*start) {
			s, e := s, e
			start, end = &s, &e
		}
	}
	return start, end, nil
}

// maintPlanInput is a plan as the console sends it.
type maintPlanInput struct {
	MaintPlanSpec
	// Reason is shown to approvers when the change waits.
	Reason string `json:"reason"`
}

// POST /api/v1/databases/{id}/maintenance/plans
func (a *API) postMaintPlan(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	var in maintPlanInput
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := in.validate(db.Engine); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	wait := maintPlanNeedsApproval(db, nil, in.MaintPlanSpec)
	p, err := a.store.CreateMaintPlan(r.Context(), db.ID, in.MaintPlanSpec, email, wait)
	if err != nil {
		a.fail(w, "maintenance plan", err)
		return
	}
	if !wait {
		a.auditDB(r.Context(), "db.maint_plan_changed", "notice", email, db.Hostname,
			fmt.Sprintf("Set up maintenance on %s: %s (plan %s, version 1).", db.Name, in.words(), p.ID))
		writeJSON(w, http.StatusCreated, p)
		return
	}
	if err := a.askMaintPlan(r.Context(), db, p, in.MaintPlanSpec, email, in.Reason); err != nil {
		a.fail(w, "maintenance plan request", err)
		return
	}
	p, _ = a.store.MaintPlan(r.Context(), p.ID)
	writeJSON(w, http.StatusAccepted, p)
}

// PUT /api/v1/databases/{id}/maintenance/plans/{plan}
func (a *API) putMaintPlan(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	p, err := a.store.MaintPlan(r.Context(), r.PathValue("plan"))
	if err != nil || p.DatabaseID != db.ID {
		writeErr(w, http.StatusNotFound, ErrMaintPlanNotFound.Error())
		return
	}
	var in maintPlanInput
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := in.validate(db.Engine); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if p.Pending != nil {
		writeErr(w, http.StatusConflict, "a change to this plan already waits for approval; withdraw it in Approvals, or wait for it to be decided")
		return
	}
	if !maintPlanNeedsApproval(db, &p, in.MaintPlanSpec) {
		out, err := a.store.ApplyMaintPlan(r.Context(), p.ID, in.MaintPlanSpec, email, nil)
		if err != nil {
			a.fail(w, "maintenance plan", err)
			return
		}
		a.auditDB(r.Context(), "db.maint_plan_changed", "notice", email, db.Hostname,
			fmt.Sprintf("Changed maintenance on %s: %s (plan %s, version %d).", db.Name, in.words(), p.ID, out.Version))
		writeJSON(w, http.StatusOK, out)
		return
	}
	if ok, err := a.store.PendMaintPlan(r.Context(), p.ID, in.MaintPlanSpec, email); err != nil {
		a.fail(w, "maintenance plan", err)
		return
	} else if !ok {
		writeErr(w, http.StatusConflict, "a change to this plan already waits for approval")
		return
	}
	if err := a.askMaintPlan(r.Context(), db, p, in.MaintPlanSpec, email, in.Reason); err != nil {
		a.fail(w, "maintenance plan request", err)
		return
	}
	p, _ = a.store.MaintPlan(r.Context(), p.ID)
	writeJSON(w, http.StatusAccepted, p)
}

// DELETE /api/v1/databases/{id}/maintenance/plans/{plan}: never waits; a
// change that waited is withdrawn with it.
func (a *API) deleteMaintPlan(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	p, err := a.store.MaintPlan(r.Context(), r.PathValue("plan"))
	if err != nil || p.DatabaseID != db.ID {
		writeErr(w, http.StatusNotFound, ErrMaintPlanNotFound.Error())
		return
	}
	if err := a.store.DeleteMaintPlan(r.Context(), p.ID); err != nil {
		a.fail(w, "maintenance plan", err)
		return
	}
	if p.RequestID != nil && p.Pending != nil {
		if out, err := a.store.CancelRequest(r.Context(), *p.RequestID, p.Pending.By, "the maintenance plan was deleted"); err == nil {
			a.closeRequestAlerts(r.Context(), out)
		}
	}
	a.auditDB(r.Context(), "db.maint_plan_deleted", "notice", email, db.Hostname,
		fmt.Sprintf("Deleted maintenance %s on %s (plan %s).", p.words(), db.Name, p.ID))
	w.WriteHeader(http.StatusNoContent)
}
