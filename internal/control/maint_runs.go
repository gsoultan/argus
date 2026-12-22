package control

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Running maintenance (maint.go has the record), and its API.

A run goes to the database's agent as a maint job on the backup service:
the grant names the run, its kind and its target, and the agent builds the
same statement from them (tunnel.MaintText). This replica holds the job's
stream for as long as it runs and writes its progress to the row every few
seconds; Cancel cancels the job's context, which sends the agent a cancel,
which cancels the statement in Postgres. If this replica goes away the
stream drops, the agent cancels the statement, and the sweep marks the row
interrupted.

Who must approve: a light run never waits; a heavy one waits where the
database's writes wait for approval (production, by default); one that
locks a table or drops something always waits (none in this release). The
approval is an access request with principal db:maint whose text is the
statement, decided like any other.
*/

// maintProgressEvery is how often a running job's progress is written.
const maintProgressEvery = 5 * time.Second

// maintApprovalMin is how long an approval for a run is open.
const maintApprovalMin = 120

// maintNeedsApproval says whether a run of kind on db waits for someone
// else to approve it.
func maintNeedsApproval(kind string, db Database) bool {
	if tunnel.MaintIsChange(kind) {
		// A setting is a change to the schema, approved where changes are.
		return db.WritesNeedApproval()
	}
	switch tunnel.MaintWeight(kind) {
	case tunnel.MaintLocks, tunnel.MaintDrops:
		return true
	case tunnel.MaintHeavy:
		return db.WritesNeedApproval()
	}
	return false
}

// maintCheck is a run read back without making it.
type maintCheck struct {
	Statement string             `json:"statement"`
	Target    tunnel.MaintTarget `json:"target"`
	Weight    string             `json:"weight"`
	Waits     bool               `json:"waits"`
	// HandsTo is, for ALTER … OWNER TO, the role the object goes to: Argus
	// runs its own statement on the admin account instead of as the owner.
	HandsTo string `json:"handsTo,omitempty"`
}

// maintView is the Maintenance panel's read.
type maintView struct {
	Runs []MaintRun `json:"runs"`
	// Kinds are what may be run here, each with its weight and whether it
	// would wait for approval on this database.
	Kinds []maintKind `json:"kinds"`
	// AgentConnected says a run could start now.
	AgentConnected bool `json:"agentConnected"`
	// Due is what the latest survey says the database needs, and the rest
	// says when it was read and how the latest try went.
	Due         []MaintDue `json:"due"`
	SurveyedAt  *time.Time `json:"surveyedAt,omitempty"`
	SurveyError string     `json:"surveyError,omitempty"`
	SurveyTried *time.Time `json:"surveyTriedAt,omitempty"`
	Surveying   bool       `json:"surveying"`
	SurveyEvery string     `json:"surveyEvery"`
	// Plans are the database's maintenance plans; NextWindow the soonest
	// window of those turned on, and ClockOffset the minutes from UTC of
	// the server clock they run on.
	Plans       []MaintPlan `json:"plans"`
	NextWindow  *time.Time  `json:"nextWindow,omitempty"`
	ClockOffset int         `json:"clockOffset"`
	// Server is what the latest survey says the server can do: for SQL
	// Server, whether it rebuilds online and can pause a rebuild.
	Server *maintServer `json:"server,omitempty"`
	// PlanRules are the Due rules a plan here may take on.
	PlanRules []string `json:"planRules"`
}

// maintServer is what a SQL Server's edition allows.
type maintServer struct {
	Edition   string `json:"edition"`
	Online    bool   `json:"online"`
	Resumable bool   `json:"resumable"`
	// MariaDB and Histograms are MySQL's: which statistics it keeps.
	MariaDB    bool `json:"mariadb,omitempty"`
	Histograms bool `json:"histograms,omitempty"`
	// ReplicaSet and Secondaries are MongoDB's: what a compact works
	// through, and whether there is a primary to step down.
	ReplicaSet  string `json:"replicaSet,omitempty"`
	Secondaries int    `json:"secondaries,omitempty"`
	// Jemalloc, AOF and ActiveDefrag are Redis's: whether it can
	// defragment and purge, has a file to rewrite, and defragments on its
	// own already.
	Jemalloc     bool `json:"jemalloc,omitempty"`
	AOF          bool `json:"aof,omitempty"`
	ActiveDefrag bool `json:"activeDefrag,omitempty"`
}

type maintKind struct {
	Kind     string `json:"kind"`
	Weight   string `json:"weight"`
	Approval bool   `json:"approval"`
}

// GET /api/v1/databases/{id}/maintenance
func (a *API) getMaintenance(w http.ResponseWriter, r *http.Request, _ string, db Database, _ string) {
	var before *time.Time
	if b := r.URL.Query().Get("before"); b != "" {
		t, err := time.Parse(time.RFC3339Nano, b)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "before must be a time, as RFC 3339")
			return
		}
		before = &t
	}
	runs, err := a.store.MaintRuns(r.Context(), db.ID, before, 50)
	if err != nil {
		a.dbErr(w, "maintenance", err)
		return
	}
	v := maintView{Runs: runs, AgentConnected: db.TunnelConnected, Kinds: []maintKind{}, Due: []MaintDue{},
		SurveyEvery: "6h", PlanRules: planRules(db.Engine)}
	if err := a.maintPlansView(r.Context(), db, &v, time.Now()); err != nil {
		a.dbErr(w, "maintenance", err)
		return
	}
	if sv, ok, err := a.store.MaintSurvey(r.Context(), db.ID); err != nil {
		a.dbErr(w, "maintenance", err)
		return
	} else if ok {
		now := time.Now()
		v.SurveyedAt, v.SurveyError, v.Surveying = sv.ReadAt, sv.Error, sv.surveying(now)
		v.SurveyTried = &sv.TriedAt
		if sv.has() {
			v.Due = sv.due()
		}
		if sv.MS != nil {
			v.Server = &maintServer{Edition: sv.MS.Edition, Online: sv.MS.Online, Resumable: sv.MS.Resumable}
		}
		if sv.My != nil {
			v.Server = &maintServer{Edition: sv.My.Version, Online: true, MariaDB: sv.My.MariaDB, Histograms: sv.My.Histograms}
		}
		if sv.Mo != nil {
			v.Server = &maintServer{Edition: sv.Mo.Version, Online: true, ReplicaSet: sv.Mo.ReplicaSet, Secondaries: sv.Mo.Secondaries}
		}
		if sv.Ch != nil {
			v.Server = &maintServer{Edition: sv.Ch.Version, Online: true}
		}
		if r := sv.Rd; r != nil {
			v.Server = &maintServer{Edition: rdName(r) + " " + r.Version, Online: true, Jemalloc: r.Jemalloc(), AOF: r.AOF, ActiveDefrag: r.ActiveDefrag}
		}
	}
	for _, k := range tunnel.MaintKinds {
		if tunnel.MaintEngine(k) == db.Engine {
			wt := tunnel.MaintWeight(k)
			v.Kinds = append(v.Kinds, maintKind{Kind: k, Weight: wt, Approval: maintNeedsApproval(k, db)})
		}
	}
	writeJSON(w, http.StatusOK, v)
}

// GET /api/v1/databases/{id}/maintenance/runs/{run}
func (a *API) getMaintRun(w http.ResponseWriter, r *http.Request, _ string, db Database, _ string) {
	run, err := a.store.MaintRun(r.Context(), r.PathValue("run"))
	if err != nil || run.DatabaseID != db.ID {
		writeErr(w, http.StatusNotFound, "no such maintenance run")
		return
	}
	writeJSON(w, http.StatusOK, run)
}

// POST /api/v1/databases/{id}/maintenance/runs: run one statement now, or
// ask for approval of it.
func (a *API) postMaintRun(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	var in struct {
		Kind   string             `json:"kind"`
		Target tunnel.MaintTarget `json:"target"`
		// Options are pg.autovacuum's settings, "" to reset one.
		Options map[string]string `json:"options"`
		// Reason is shown to approvers; asked for only when it waits.
		Reason string `json:"reason"`
		// When is "now" (the default) or "window": the database's next
		// maintenance window.
		When string `json:"when"`
		// Check reads the run back without making it: the statement, the
		// target (for pg.as_owner, the object whose owner it runs as) and
		// whether it would wait, for the console to show before it is sent.
		Check bool `json:"check"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	weight := tunnel.MaintWeight(in.Kind)
	if weight == "" || tunnel.MaintEngine(in.Kind) != db.Engine {
		writeErr(w, http.StatusBadRequest, "not a maintenance kind for "+engineName(db.Engine)+": "+in.Kind)
		return
	}
	if in.Kind == tunnel.MaintPGAsOwner {
		// The statement says whose it is; the console sends at most the
		// schema a name it leaves to the search path is in.
		s, err := tunnel.ParseOwnerStatement(in.Options[tunnel.MaintOwnerSQL])
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		schema := in.Target.Schema
		if schema == "" {
			schema = "public"
		}
		in.Target = s.OwnerTarget(schema)
	}
	stmt, err := tunnel.MaintText(in.Kind, in.Target, in.Options)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	wait := maintNeedsApproval(in.Kind, db)
	if in.Check {
		writeJSON(w, http.StatusOK, maintCheck{Statement: stmt, Target: in.Target, Weight: weight, Waits: wait,
			HandsTo: maintHandsTo(MaintRun{Kind: in.Kind, Options: in.Options})})
		return
	}
	var windowStart, windowEnd *time.Time
	switch in.When {
	case "", "now":
		if !wait && !db.TunnelConnected {
			writeErr(w, http.StatusConflict, "the agent on "+db.Hostname+" is not connected, so nothing can run there")
			return
		}
	case "window":
		start, end, err := a.nextMaintWindow(r.Context(), db, time.Now())
		if err != nil {
			a.fail(w, "maintenance window", err)
			return
		}
		if start == nil {
			writeErr(w, http.StatusConflict, db.Name+" has no maintenance window: add a plan with one, or run it now")
			return
		}
		windowStart, windowEnd = start, end
	default:
		writeErr(w, http.StatusBadRequest, `when is "now" or "window"`)
		return
	}
	state := "queued"
	switch {
	case wait:
		state = "waiting"
	case windowStart != nil:
		state = "scheduled"
	}
	run, err := a.store.CreateMaintRun(r.Context(), MaintRun{DatabaseID: db.ID, Kind: in.Kind, Target: in.Target,
		Statement: stmt, Weight: weight, State: state, RequestedBy: email, Options: in.Options,
		WindowStart: windowStart, WindowEnd: windowEnd})
	if errors.Is(err, ErrMaintBusy) {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		a.fail(w, "maintenance run", err)
		return
	}
	if state == "scheduled" {
		a.auditDB(r.Context(), "db.maint_scheduled", "notice", email, db.Hostname,
			fmt.Sprintf("Sent maintenance on %s to its next window, %s: %s (run %s).", db.Name, windowStart.UTC().Format(time.RFC3339), stmt, run.ID))
		writeJSON(w, http.StatusAccepted, run)
		return
	}
	if !wait {
		a.auditDB(r.Context(), "db.maint_started", "notice", email, db.Hostname,
			fmt.Sprintf("Started maintenance on %s: %s (run %s).", db.Name, stmt, run.ID))
		a.startMaint(r.Context(), db, run)
		writeJSON(w, http.StatusAccepted, run)
		return
	}
	reason := strings.TrimSpace(in.Reason)
	just := "Maintenance on " + db.Name + ": " + stmt
	if windowStart != nil {
		just = "Maintenance on " + db.Name + " in its next window: " + stmt
	}
	if to := maintHandsTo(MaintRun{Kind: in.Kind, Options: in.Options}); to != "" {
		just += " (run by Argus's admin account, handing " + in.Target.String() + " to " + to + ")"
	} else if in.Kind == tunnel.MaintPGAsOwner {
		just += " (run by Argus as the owner of " + in.Target.String() + ")"
	}
	if reason != "" {
		just += " — " + clip(reason, 500)
	}
	req, err := a.store.CreateRequest(r.Context(), AccessRequest{RequesterEmail: email, AssetHostnames: []string{db.Hostname},
		Principal: maintPrincipal, Justification: just, DurationMinutes: maintApprovalMin})
	if err != nil {
		_, _ = a.store.MoveMaintRun(r.Context(), run.ID, []string{"waiting"}, "failed", "approval", "could not file the approval request: "+err.Error())
		a.fail(w, "maintenance request", err)
		return
	}
	if err := a.store.LinkMaintRequest(r.Context(), run.ID, req.ID); err != nil {
		a.fail(w, "maintenance request", err)
		return
	}
	a.auditDB(r.Context(), "db.maint_requested", "notice", email, db.Hostname,
		fmt.Sprintf("Asked to run maintenance on %s: %s. Waiting for an approver (request %s, run %s).", db.Name, stmt, req.ID, run.ID))
	if _, ok := a.approveByPolicy(r.Context(), req, db.Label, "Maintenance on "+db.Name+": "+stmt); !ok {
		a.alertRequestWaiting(r.Context(), req)
	}
	run, _ = a.store.MaintRun(r.Context(), run.ID)
	writeJSON(w, http.StatusAccepted, run)
}

// POST /api/v1/databases/{id}/maintenance/runs/{run}/cancel
func (a *API) postMaintCancel(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	run, err := a.store.MaintRun(r.Context(), r.PathValue("run"))
	if err != nil || run.DatabaseID != db.ID {
		writeErr(w, http.StatusNotFound, "no such maintenance run")
		return
	}
	switch run.State {
	case "waiting":
		if run.RequestID == nil {
			writeErr(w, http.StatusConflict, "this run is not waiting on a request")
			return
		}
		out, err := a.store.CancelRequest(r.Context(), *run.RequestID, email, "the maintenance run was withdrawn")
		switch {
		case errors.Is(err, ErrNotYourRequest):
			writeErr(w, http.StatusForbidden, "only "+run.RequestedBy+", who asked, can withdraw it; an approver who does not want it denies it")
			return
		case err != nil:
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		a.closeRequestAlerts(r.Context(), out)
		a.maintDecided(r.Context(), out.ID, "cancelled", email, "")
	case "scheduled":
		if ok, err := a.store.MoveMaintRun(r.Context(), run.ID, []string{"scheduled"}, "cancelled", "window", "withdrawn by "+email+" before its window"); err != nil {
			a.fail(w, "maintenance cancel", err)
			return
		} else if !ok {
			writeErr(w, http.StatusConflict, "it has just started; cancel it again to stop it")
			return
		}
		a.auditDB(r.Context(), "db.maint_cancelled", "info", email, db.Hostname,
			fmt.Sprintf("Withdrew maintenance on %s before its window: %s (run %s).", db.Name, run.Statement, run.ID))
	case "queued", "running":
		if ok, err := a.store.CancellingMaintRun(r.Context(), run.ID, email); err != nil {
			a.fail(w, "maintenance cancel", err)
			return
		} else if !ok {
			writeErr(w, http.StatusConflict, "it has just ended")
			return
		}
		a.auditDB(r.Context(), "db.maint_cancelled", "notice", email, db.Hostname,
			fmt.Sprintf("Cancelled maintenance on %s: %s (run %s).", db.Name, run.Statement, run.ID))
		// The replica running it sees the state on its next progress
		// write if it is not this one.
		a.jobs.cancel(run.ID)
	case "cancelling":
	default:
		writeErr(w, http.StatusConflict, "it has already ended ("+run.State+")")
		return
	}
	run, _ = a.store.MaintRun(r.Context(), run.ID)
	writeJSON(w, http.StatusOK, run)
}

// maintDecided carries an approval request's outcome to the run it stands
// for: approved starts it, denied and cancelled end it.
func (a *API) maintDecided(ctx context.Context, requestID, decision, by, note string) {
	run, err := a.store.MaintRunByRequest(ctx, requestID)
	if err != nil {
		// Not a run: a plan's change waits on it.
		a.maintPlanDecided(ctx, requestID, decision, by, note)
		return
	}
	if run.State != "waiting" {
		return
	}
	db, err := a.store.Database(ctx, run.DatabaseID)
	if err != nil {
		return
	}
	switch decision {
	case "approved":
		_ = a.store.DecideMaintRun(ctx, run.ID, by)
		if run.WindowStart != nil {
			// Sent to the next window: it waits for it, approved.
			if ok, _ := a.store.MoveMaintRun(ctx, run.ID, []string{"waiting"}, "scheduled", "", ""); ok {
				a.auditDB(ctx, "db.maint_approved", "notice", by, db.Hostname,
					fmt.Sprintf("Approved maintenance on %s in its next window, asked by %s: %s (run %s).", db.Name, run.RequestedBy, run.Statement, run.ID))
			}
			return
		}
		moved, err := a.store.MoveMaintRun(ctx, run.ID, []string{"waiting"}, "queued", "", "")
		if errors.Is(err, ErrMaintBusy) {
			_, _ = a.store.MoveMaintRun(ctx, run.ID, []string{"waiting"}, "failed", "approval",
				"another maintenance run was going on "+db.Name+" when this was approved; run it again from History")
			return
		}
		if err != nil || !moved {
			return
		}
		a.auditDB(ctx, "db.maint_approved", "notice", by, db.Hostname,
			fmt.Sprintf("Approved maintenance on %s, asked by %s: %s (run %s).", db.Name, run.RequestedBy, run.Statement, run.ID))
		run.State = "queued"
		run.DecidedBy = &by
		a.startMaint(ctx, db, run)
	case "denied":
		if ok, _ := a.store.MoveMaintRun(ctx, run.ID, []string{"waiting"}, "denied", "approval", "denied by "+by+": "+note); ok {
			_ = a.store.DecideMaintRun(ctx, run.ID, by)
			a.auditDB(ctx, "db.maint_denied", "notice", by, db.Hostname,
				fmt.Sprintf("Denied maintenance on %s, asked by %s: %s (run %s). %s", db.Name, run.RequestedBy, run.Statement, run.ID, note))
		}
	default:
		if ok, _ := a.store.MoveMaintRun(ctx, run.ID, []string{"waiting"}, "cancelled", "approval", "withdrawn by "+by+" before it was decided"); ok {
			a.auditDB(ctx, "db.maint_cancelled", "info", by, db.Hostname,
				fmt.Sprintf("Withdrew maintenance on %s before it was decided: %s (run %s).", db.Name, run.Statement, run.ID))
		}
	}
}

// maintHandsTo is the role a pg.as_owner run hands its object to (ALTER …
// OWNER TO), or "" for a run that acts as the owner.
func maintHandsTo(run MaintRun) string {
	if run.Kind != tunnel.MaintPGAsOwner {
		return ""
	}
	s, err := tunnel.ParseOwnerStatement(run.Options[tunnel.MaintOwnerSQL])
	if err != nil {
		return ""
	}
	return s.NewOwner
}

// startMaint runs a queued run in the background, past the request that
// started it.
func (a *API) startMaint(ctx context.Context, db Database, run MaintRun) {
	go a.RunMaint(context.WithoutCancel(ctx), db, run)
}

// RunMaint runs a queued run on its database's agent and records how it
// went. It returns when the run has ended.
func (a *API) RunMaint(ctx context.Context, db Database, run MaintRun) {
	if ok, err := a.store.MoveMaintRun(ctx, run.ID, []string{"queued"}, "running", "starting", ""); err != nil || !ok {
		return
	}
	jctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a.jobs.add(run.ID, cancel)
	defer a.jobs.remove(run.ID)

	var (
		mu   sync.Mutex
		last time.Time
	)
	g := tunnel.GrantBackup{Job: tunnel.BackupJobMaint, Reason: "maintenance " + run.Kind,
		Maint: &tunnel.GrantMaint{RunID: run.ID, Kind: run.Kind, Target: run.Target, Options: run.Options}}
	res, err := a.replicaJob(jctx, run.RequestedBy, db, g, func(p tunnel.BackupProgress, _ func(tunnel.BackupRequest) error) {
		mu.Lock()
		due := time.Since(last) >= maintProgressEvery
		if due {
			last = time.Now()
		}
		mu.Unlock()
		if !due {
			return
		}
		_ = a.store.MaintRunProgress(ctx, run.ID, p.Stage, p.Maint)
		// A cancel asked on another replica shows up as the state.
		if now, err := a.store.MaintRun(ctx, run.ID); err == nil && now.State == "cancelling" {
			cancel()
		}
	})
	a.finishMaint(ctx, db, run, res, err)
}

// finishMaint records and audits how a run ended.
func (a *API) finishMaint(ctx context.Context, db Database, run MaintRun, res tunnel.BackupResult, err error) {
	state, stage, why := "done", "", ""
	switch {
	case err != nil:
		state, stage, why = "failed", "start", maintAgentError(db, err)
	case res.Maint != nil && res.Maint.Cancelled:
		state, stage = "cancelled", "cancelled"
	case !res.OK:
		state, stage, why = "failed", res.Stage, maintAgentError(db, errors.New(res.Error))
	}
	if res.Maint != nil && res.Maint.Paused {
		// A resumable rebuild kept what it built: the console offers to
		// resume it.
		stage = "paused"
	}
	if ferr := a.store.FinishMaintRun(ctx, run.ID, state, stage, why, res.Maint); ferr != nil {
		a.log.Error("maintenance: could not record how a run ended", "run", run.ID, "error", ferr)
	}
	// Who asked and who approved, on the record of how it ended: the one
	// entry a reconstruction of a schema change starts from.
	who := maintWho(run)
	if m := res.Maint; m != nil && m.RanAs != "" {
		if to := maintHandsTo(run); to != "" {
			who = " Handed " + run.Target.String() + " from " + m.HandedFrom + " to " + to + ", run by Argus as " + m.RanAs + "." + who
		} else {
			who = " Ran as " + m.RanAs + ", the owner of " + run.Target.String() + "." + who
		}
	}
	switch state {
	case "done":
		detail := fmt.Sprintf("Finished maintenance on %s: %s (run %s).", db.Name, run.Statement, run.ID)
		if m := res.Maint; m != nil && m.Paused {
			detail = fmt.Sprintf("Maintenance on %s reached its time limit and paused: %s (run %s). What it built is kept; Due offers to resume it.", db.Name, run.Statement, run.ID)
		} else if m != nil && m.BytesBefore > 0 {
			detail += fmt.Sprintf(" Size %d bytes before, %d after.", m.BytesBefore, m.BytesAfter)
		} else if m != nil && run.Kind == tunnel.MaintPGCreateIndex && m.BytesAfter > 0 {
			detail += fmt.Sprintf(" The new index is %d bytes.", m.BytesAfter)
		}
		a.auditDB(ctx, "db.maint_done", "info", run.RequestedBy, db.Hostname, detail+who)
	case "cancelled":
		detail := fmt.Sprintf("Maintenance on %s stopped by its cancel: %s (run %s).", db.Name, run.Statement, run.ID)
		if m := res.Maint; m != nil && m.Paused {
			detail = fmt.Sprintf("Maintenance on %s paused by its cancel: %s (run %s). What it built is kept; Due offers to resume it.", db.Name, run.Statement, run.ID)
		}
		if m := res.Maint; m != nil && len(m.CleanedUp) > 0 {
			detail += " Dropped what it left: " + strings.Join(m.CleanedUp, ", ") + "."
		}
		if m := res.Maint; m != nil && m.CleanupError != "" {
			detail += " Could not drop what it left: " + m.CleanupError
		}
		a.auditDB(ctx, "db.maint_stopped", "info", run.RequestedBy, db.Hostname, detail+who)
	default:
		detail := fmt.Sprintf("Maintenance on %s failed at %s: %s (run %s): %s", db.Name, stage, run.Statement, run.ID, why)
		if m := res.Maint; m != nil && len(m.CleanedUp) > 0 {
			detail += " Dropped what it left: " + strings.Join(m.CleanedUp, ", ") + "."
		}
		if m := res.Maint; m != nil && m.CleanupError != "" {
			detail += " Could not drop what it left: " + m.CleanupError
		}
		a.auditDB(ctx, "db.maint_failed", "warning", run.RequestedBy, db.Hostname, detail+who)
	}
}

// maintWho is who asked for a run and who approved it, for its audit
// entries.
func maintWho(run MaintRun) string {
	switch {
	case run.DecidedBy != nil && *run.DecidedBy != "":
		return fmt.Sprintf(" Asked by %s, approved by %s.", run.RequestedBy, *run.DecidedBy)
	case run.RequestID != nil:
		return fmt.Sprintf(" Asked by %s.", run.RequestedBy)
	}
	return fmt.Sprintf(" Asked by %s; it needed no approval.", run.RequestedBy)
}

// maintAgentError words a job that could not reach its agent, or that the
// agent refused.
func maintAgentError(db Database, err error) string {
	if strings.Contains(err.Error(), `unknown backup job "maint`) {
		return "the agent on " + db.Hostname + " is older than this control plane and does not run maintenance yet; update it from the server's page"
	}
	if strings.Contains(err.Error(), "unknown maintenance kind") {
		return "the agent on " + db.Hostname + " is older than this control plane and does not run this kind of maintenance yet; update it from the server's page (" + err.Error() + ")"
	}
	return err.Error()
}

// MaintSweep ends runs nothing reports on any more. It runs in the
// per-organization sweep.
func (a *API) MaintSweep(ctx context.Context) {
	stale, err := a.store.InterruptStaleMaintRuns(ctx, maintStaleAfter)
	if err != nil {
		a.log.Error("maintenance: sweep failed", "error", err)
		return
	}
	for _, r := range stale {
		a.log.Warn("maintenance: a run stopped reporting", "run", r.ID, "database", r.DatabaseID)
	}
}
