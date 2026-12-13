package control

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Databases › Maintenance is the maintenance of every database a person may
see, on one page: what each one's latest survey says is due, every plan's
window over one week, and the runs of that week with the ones still waiting
or going.

It reads what the per-database panel reads, from the store only: no agent is
asked anything, so the page costs the same with a hundred databases offline
as with all of them up. Acting stays on each database's own panel, where its
access level, approvals and server facts are.
*/

// maintFleetDays is how far the fleet view looks: one week of windows,
// and runs that ended within the week before.
const maintFleetDays = 7

// maintFleetRuns caps the runs the fleet view lists.
const maintFleetRuns = 200

// maintFleet is the fleet view's read.
type maintFleet struct {
	// From and To are the week the windows are laid out on.
	From      time.Time      `json:"from"`
	To        time.Time      `json:"to"`
	Databases []maintFleetDB `json:"databases"`
	// Runs are every run not finished, and those finished within the week
	// before From, newest first.
	Runs []MaintRun `json:"runs"`
}

// maintFleetDB is one database on the fleet view.
type maintFleetDB struct {
	ID             string     `json:"id"`
	Name           string     `json:"dbname"`
	Engine         string     `json:"engine"`
	Hostname       string     `json:"hostname"`
	Label          string     `json:"label"`
	Level          string     `json:"level"`
	AgentConnected bool       `json:"agentConnected"`
	Due            []MaintDue `json:"due"`
	SurveyedAt     *time.Time `json:"surveyedAt,omitempty"`
	SurveyError    string     `json:"surveyError,omitempty"`
	// Plans counts the plans turned on; Windows are theirs in the week.
	Plans       int           `json:"plans"`
	Windows     []maintWindow `json:"windows"`
	ClockOffset int           `json:"clockOffset"`
}

// maintWindow is one plan window.
type maintWindow struct {
	PlanID string    `json:"planId"`
	Plan   string    `json:"plan"`
	Start  time.Time `json:"start"`
	End    time.Time `json:"end"`
	Work   []string  `json:"work"`
}

// planWindows are the windows of p that are open at some time in
// [from, to) on a clock offset minutes from UTC, in order. One open at
// from counts, with its real start.
func planWindows(p MaintPlan, from, to time.Time, offset int) []maintWindow {
	out := []maintWindow{}
	work := make([]string, len(p.Work))
	for i, w := range p.Work {
		work[i] = w.Rule
	}
	length := time.Duration(p.WindowLen) * time.Minute
	cursor := from
	// A day has at most one window of a plan, so a week has at most 8
	// (one open at from, and one a day after); the bound only guards the
	// loop.
	for range 16 {
		n := p.next(cursor, offset)
		if n == nil || !n.Before(to) {
			break
		}
		end := n.Add(length)
		if len(out) > 0 && !n.After(out[len(out)-1].Start) {
			break
		}
		out = append(out, maintWindow{PlanID: p.ID, Plan: p.Name, Start: *n, End: end, Work: work})
		// The next one opens after this one ends; nextWindow would give
		// back this one's start while inside it.
		cursor = end
		if s, _, open := p.window(cursor, offset); open && s.Equal(*n) {
			cursor = end.Add(time.Minute)
		}
	}
	return out
}

// GET /api/v1/maintenance
func (a *API) getMaintFleet(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	from := time.Now().UTC()
	if f := r.URL.Query().Get("from"); f != "" {
		t, err := time.Parse(time.RFC3339Nano, f)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "from must be a time, as RFC 3339")
			return
		}
		from = t.UTC()
	}
	list, access, err := a.maintFleetDatabases(r.Context(), sess.Email, sess.Role)
	if err != nil {
		a.fail(w, "maintenance", err)
		return
	}
	v, err := a.maintFleetView(r.Context(), list, access, from)
	if err != nil {
		a.fail(w, "maintenance", err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// maintFleetDatabases are the databases with maintenance the person may
// read, and the level they have on each. An auditor reads them all, as on
// each database's own panel.
func (a *API) maintFleetDatabases(ctx context.Context, email, role string) ([]Database, map[string]string, error) {
	var (
		list   []Database
		access = map[string]string{}
	)
	if role == "auditor" {
		all, err := a.store.Databases(ctx, "")
		if err != nil {
			return nil, nil, err
		}
		for _, d := range all {
			access[d.ID] = tunnel.LevelRead
		}
		list = all
	} else {
		all, acc, err := a.store.DatabasesFor(ctx, email, role)
		if err != nil {
			return nil, nil, err
		}
		for _, d := range all {
			if l := acc[d.ID].Level; l != "" {
				access[d.ID] = l
				list = append(list, d)
			}
		}
	}
	list = a.filterByService(ctx, list)
	out := list[:0:0]
	for _, d := range list {
		if maintEngine(d.Engine) {
			out = append(out, d)
		}
	}
	return out, access, nil
}

// maintFleetView builds the view of list for the week from from.
func (a *API) maintFleetView(ctx context.Context, list []Database, access map[string]string, from time.Time) (maintFleet, error) {
	to := from.Add(maintFleetDays * 24 * time.Hour)
	v := maintFleet{From: from, To: to, Databases: []maintFleetDB{}, Runs: []MaintRun{}}
	clocks := a.maintFleetClocks(ctx, from)
	ids := make([]string, 0, len(list))
	for _, d := range list {
		ids = append(ids, d.ID)
		row := maintFleetDB{ID: d.ID, Name: d.Name, Engine: d.Engine, Hostname: d.Hostname, Label: d.Label,
			Level: access[d.ID], AgentConnected: d.TunnelConnected, Due: []MaintDue{}, Windows: []maintWindow{},
			ClockOffset: clocks(d.Hostname)}
		if row.Engine == "" {
			row.Engine = tunnel.EnginePostgres
		}
		sv, ok, err := a.store.MaintSurvey(ctx, d.ID)
		if err != nil {
			return v, err
		}
		if ok {
			row.SurveyedAt, row.SurveyError = sv.ReadAt, sv.Error
			if sv.has() {
				row.Due = sv.due()
			}
		}
		plans, err := a.store.MaintPlans(ctx, d.ID)
		if err != nil {
			return v, err
		}
		for _, p := range plans {
			if !p.Enabled || p.Version == 0 {
				continue
			}
			row.Plans++
			row.Windows = append(row.Windows, planWindows(p, from, to, row.ClockOffset)...)
		}
		slices.SortFunc(row.Windows, func(x, y maintWindow) int { return x.Start.Compare(y.Start) })
		v.Databases = append(v.Databases, row)
	}
	slices.SortFunc(v.Databases, func(x, y maintFleetDB) int {
		return cmp.Or(strings.Compare(strings.ToLower(x.Hostname), strings.ToLower(y.Hostname)),
			strings.Compare(x.Name, y.Name), strings.Compare(x.ID, y.ID))
	})
	runs, err := a.store.MaintRunsFleet(ctx, ids, from.Add(-maintFleetDays*24*time.Hour), maintFleetRuns)
	if err != nil {
		return v, err
	}
	v.Runs = runs
	return v, nil
}

// maintFleetClocks gives the server clock offset of each host, reading the
// update policy once and each host's report once.
func (a *API) maintFleetClocks(ctx context.Context, now time.Time) func(host string) int {
	policy, err := a.store.PackagePolicy(ctx)
	if err != nil {
		policy = PackagePolicy{}
	}
	seen := map[string]int{}
	return func(host string) int {
		key := strings.ToLower(host)
		if off, ok := seen[key]; ok {
			return off
		}
		report, _, _ := a.store.packageReportFor(ctx, host)
		off := policy.clockOffset(report, now)
		seen[key] = off
		return off
	}
}

// MaintRunsFleet lists the runs on the databases ids that have not
// finished, and those that finished since since, newest first, at most
// limit.
func (s *Store) MaintRunsFleet(ctx context.Context, ids []string, since time.Time, limit int) ([]MaintRun, error) {
	if len(ids) == 0 {
		return []MaintRun{}, nil
	}
	return s.queryMaintRuns(ctx, `WHERE database_id::text = ANY($1::text[])
		AND (finished_at IS NULL OR finished_at >= $2)
		ORDER BY created_at DESC, id LIMIT $3`, ids, since, limit)
}
