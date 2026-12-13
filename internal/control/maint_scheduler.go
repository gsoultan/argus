package control

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The maintenance scheduler. Every minute, for every organization, for each
database with a plan turned on or a run sent to its next window:

  - a plan run still going when its window closes is cancelled, as a
    person's cancel is (a stopped rebuild's copy is dropped);
  - inside a window, with no run going on the database and at least
    maintPlanTail of the window left, it starts one run: first a single run
    sent to the next window, then the next Due item one of the window's
    plans takes on that has not run in this window yet;
  - a run sent to the next window of a database that has no window any
    more is skipped, and says so.

Windows are on the database server's clock: the organization's update time
zone when it set one, else the offset the server's agent reports, the same
clock package update windows use. One run at a time per database is the
database's own rule (db_maint_runs_one_active), so two control planes
sweeping together start one run between them.
*/

const (
	// MaintPlanInterval is how often the scheduler sweeps.
	MaintPlanInterval = time.Minute
	// maintPlanTail is how much of a window must be left to start a run.
	maintPlanTail = 10 * time.Minute
	// maintPlanSurveyAge is how old a survey may be for a plan to act on
	// it: an older one may list work already done.
	maintPlanSurveyAge = 12 * time.Hour
)

// RunMaintPlans sweeps every organization's maintenance plans each
// interval until ctx ends.
func (a *API) RunMaintPlans(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		err := a.store.ForEachTenant(ctx, func(tctx context.Context, _ *Tenant) {
			a.TickMaintPlans(tctx, time.Now().UTC())
		})
		if err != nil {
			a.log.Error("maintenance plans", "error", err)
		}
	}
}

// TickMaintPlans does one minute's work for the organization on ctx.
func (a *API) TickMaintPlans(ctx context.Context, now time.Time) {
	a.closeMaintWindows(ctx, now)
	plans, err := a.store.ActiveMaintPlans(ctx)
	if err != nil {
		a.log.Error("maintenance plans: cannot list them", "error", err)
		return
	}
	scheduled, err := a.store.ScheduledMaintRuns(ctx, "")
	if err != nil {
		a.log.Error("maintenance plans: cannot list scheduled runs", "error", err)
		return
	}
	byDB := map[string][]MaintPlan{}
	order := []string{}
	add := func(id string) {
		if _, ok := byDB[id]; !ok {
			byDB[id] = nil
			order = append(order, id)
		}
	}
	for _, p := range plans {
		add(p.DatabaseID)
		byDB[p.DatabaseID] = append(byDB[p.DatabaseID], p)
	}
	for _, r := range scheduled {
		add(r.DatabaseID)
	}
	for _, id := range order {
		if ctx.Err() != nil {
			return
		}
		a.tickMaintDB(ctx, id, byDB[id], now)
	}
}

// closeMaintWindows cancels the runs still going past their window.
func (a *API) closeMaintWindows(ctx context.Context, now time.Time) {
	runs, err := a.store.MaintRunsPastWindow(ctx, now)
	if err != nil {
		a.log.Error("maintenance plans: cannot list runs past their window", "error", err)
		return
	}
	for _, r := range runs {
		ok, err := a.store.CancellingMaintRun(ctx, r.ID, maintWindowCloser)
		if err != nil || !ok {
			continue
		}
		db, _ := a.store.Database(ctx, r.DatabaseID)
		a.auditDB(ctx, "db.maint_cancelled", "notice", "system", db.Hostname,
			fmt.Sprintf("Cancelled maintenance on %s when its window closed: %s (run %s).", db.Name, r.Statement, r.ID))
		a.jobs.cancel(r.ID)
	}
}

// maintWindowCloser is who cancels a run its window outlived.
const maintWindowCloser = "the maintenance window closing"

// maintClock is the offset from UTC, in minutes, of the clock db's windows
// run on at now.
func (a *API) maintClock(ctx context.Context, db Database, now time.Time) int {
	policy, err := a.store.PackagePolicy(ctx)
	if err != nil {
		policy = PackagePolicy{}
	}
	report, _, _ := a.store.packageReportFor(ctx, db.Hostname)
	return policy.clockOffset(report, now)
}

// openWindow is the window one of plans is in at now, and its plan.
func openWindow(plans []MaintPlan, now time.Time, offset int) (MaintPlan, time.Time, time.Time, bool) {
	for _, p := range plans {
		if start, end, ok := p.window(now, offset); ok {
			return p, start, end, true
		}
	}
	return MaintPlan{}, time.Time{}, time.Time{}, false
}

// tickMaintDB starts at most one run on a database.
func (a *API) tickMaintDB(ctx context.Context, dbID string, plans []MaintPlan, now time.Time) {
	db, err := a.store.Database(ctx, dbID)
	if err != nil {
		return
	}
	if len(plans) == 0 {
		a.skipScheduled(ctx, db, "there is no maintenance plan turned on for this database any more, so there is no window to run it in")
		return
	}
	if !db.TunnelConnected {
		return
	}
	offset := a.maintClock(ctx, db, now)
	plan, start, end, ok := openWindow(plans, now, offset)
	if !ok || end.Sub(now) < maintPlanTail {
		return
	}
	if busy, err := a.store.MaintRunActive(ctx, db.ID); err != nil || busy {
		return
	}
	if a.startScheduled(ctx, db, start, end) {
		return
	}
	a.startPlanWork(ctx, db, plans, plan, start, end, now)
}

// skipScheduled ends a database's scheduled runs, saying why.
func (a *API) skipScheduled(ctx context.Context, db Database, why string) {
	runs, err := a.store.ScheduledMaintRuns(ctx, db.ID)
	if err != nil {
		return
	}
	for _, r := range runs {
		if ok, _ := a.store.MoveMaintRun(ctx, r.ID, []string{"scheduled"}, "skipped", "window", why); ok {
			a.auditDB(ctx, "db.maint_skipped", "notice", "system", db.Hostname,
				fmt.Sprintf("Skipped maintenance on %s: %s (run %s). %s", db.Name, r.Statement, r.ID, why))
		}
	}
}

// startScheduled starts the oldest run sent to this window, if any.
func (a *API) startScheduled(ctx context.Context, db Database, start, end time.Time) bool {
	runs, err := a.store.ScheduledMaintRuns(ctx, db.ID)
	if err != nil || len(runs) == 0 {
		return false
	}
	r := runs[0]
	ok, err := a.store.QueueScheduledMaintRun(ctx, r.ID, start, end)
	if err != nil || !ok {
		return err == nil
	}
	r.State, r.WindowStart, r.WindowEnd = "queued", &start, &end
	a.auditDB(ctx, "db.maint_started", "notice", r.RequestedBy, db.Hostname,
		fmt.Sprintf("Started maintenance on %s in its window, as asked by %s: %s (run %s).", db.Name, r.RequestedBy, r.Statement, r.ID))
	a.startMaint(ctx, db, r)
	return true
}

// planWork is the Due item a plan's window takes on next: the fix of the
// first item one of plans covers that has not run in this window.
func planWork(due []MaintDue, plans []MaintPlan, done map[string]bool) (MaintAction, MaintPlan, bool) {
	for _, d := range due {
		if d.Action == nil || done[maintKey(d.Action.Kind, d.Action.Target, d.Action.Options)] {
			continue
		}
		for _, p := range plans {
			if planCovers(p.MaintPlanSpec, d) {
				return *d.Action, p, true
			}
		}
	}
	return MaintAction{}, MaintPlan{}, false
}

// planCovers says whether a plan takes on a Due item: its rule is the
// plan's, nothing that locks a table, and nothing dropped but a rebuild's
// leftover copy.
func planCovers(p MaintPlanSpec, d MaintDue) bool {
	if d.Action == nil || !p.does(d.Rule) {
		return false
	}
	switch d.Action.Weight {
	case tunnel.MaintLocks:
		return false
	case tunnel.MaintDrops:
		return d.Rule == "invalid-index" && d.Action.Kind == tunnel.MaintPGDropInvalid && isCcopy(d.Action.Target.Index)
	}
	return true
}

// resumableUntil is opts with a time limit that pauses a resumable
// rebuild five minutes before the window ends.
func resumableUntil(opts map[string]string, end, now time.Time) map[string]string {
	out := maps.Clone(opts)
	if out == nil {
		out = map[string]string{}
	}
	out["maxMinutes"] = strconv.Itoa(max(1, int(end.Sub(now).Minutes())-5))
	return out
}

// maintKey names a run by what it does, to tell whether it ran already.
func maintKey(kind string, t tunnel.MaintTarget, opts map[string]string) string {
	b, _ := json.Marshal(t)
	k := kind + " " + string(b)
	// A ClickHouse partition is a target of its own: a window merges each
	// partition of a table that is due, not only the first.
	if p := opts["partition"]; p != "" {
		k += " partition " + p
	}
	return k
}

// startPlanWork starts the next piece of plan work in the window open now.
func (a *API) startPlanWork(ctx context.Context, db Database, plans []MaintPlan, open MaintPlan, start, end, now time.Time) {
	sv, ok, err := a.store.MaintSurvey(ctx, db.ID)
	if err != nil || !ok || !sv.has() || now.Sub(*sv.ReadAt) > maintPlanSurveyAge {
		return
	}
	done, err := a.store.MaintWindowRuns(ctx, db.ID, start)
	if err != nil {
		return
	}
	// The plans whose window is the one open now.
	var inWindow []MaintPlan
	offset := a.maintClock(ctx, db, now)
	for _, p := range plans {
		if s, _, ok := p.window(now, offset); ok && s.Equal(start) {
			inWindow = append(inWindow, p)
		}
	}
	if len(inWindow) == 0 {
		inWindow = []MaintPlan{open}
	}
	act, p, ok := planWork(sv.due(), inWindow, done)
	if !ok {
		return
	}
	switch {
	case tunnel.MaintResumable(act.Kind, act.Options):
		// A resumable rebuild pauses itself before the window closes,
		// keeping what it built for the next one.
		act.Options = resumableUntil(act.Options, end, now)
	case act.Kind == tunnel.MaintRDDefrag:
		// Defragmenting ends with the window, if it has not before.
		if int(end.Sub(now).Minutes())-5 < tunnel.MaintRDDefragMinutes {
			act.Options = resumableUntil(act.Options, end, now)
		}
	}
	stmt, err := tunnel.MaintText(act.Kind, act.Target, act.Options)
	if err != nil {
		return
	}
	version := p.Version
	by := fmt.Sprintf("plan “%s” v%d", p.Name, p.Version)
	run, err := a.store.CreateMaintRun(ctx, MaintRun{DatabaseID: db.ID, Kind: act.Kind, Target: act.Target, Options: act.Options,
		Statement: stmt, Weight: tunnel.MaintWeight(act.Kind), State: "queued", RequestedBy: by, DecidedBy: p.ApprovedBy,
		PlanID: &p.ID, PlanVersion: &version, WindowStart: &start, WindowEnd: &end})
	if err != nil {
		return
	}
	approved := ""
	if p.ApprovedBy != nil {
		approved = ", approved by " + *p.ApprovedBy
	}
	a.auditDB(ctx, "db.maint_started", "notice", "system", db.Hostname,
		fmt.Sprintf("Started maintenance on %s from %s%s: %s (run %s).", db.Name, by, approved, stmt, run.ID))
	a.startMaint(ctx, db, run)
}
