package control

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gsoultan/caduceus"
)

/*
Automatic release upgrades.

An update rule already says whether its servers install security or all
updates on their own in a maintenance window. It now also says what happens
when a server offers its next operating system release (Ubuntu 24.04 to
26.04, Debian 12 to 13, RHEL 9 to 10):

  - manual, the default and what every rule was before: the Updates tab
    offers the upgrade and an admin asks for it.
  - auto: Argus asks for it on its own, as the same release_upgrade run an
    admin would, with every check the agent and the button already make.

A release upgrade replaces every package and reboots, so an automatic one is
held back more than an ordinary update run:

  - It has a window of its own (at least two hours), so it can be put on a
    quieter night than the weekly security updates.
  - The release must have been offered on that server for ReleaseDelayDays
    first (30 by default). A new Ubuntu LTS is offered to LTS servers only
    from its first point release; the delay is the organization's own soak
    on top, and the time to tag a server out of the rule.
  - It starts only when the server is ready: nothing the agent names as a
    blocker, nothing dpkg left half configured, an agent new enough. The
    window's ordinary update run goes first when both are due, since the
    upgrader refuses a release with updates waiting.
  - One server at a time in the organization, whatever the rules: the next
    starts only once the one before has ended.
  - An automatic release upgrade that fails or is interrupted pauses the
    rest, in every rule, until an admin resumes them in Settings › Updates.
    Upgrading by hand is not paused.

The rule is the approval, as it is for automatic update runs: an admin chose
it and the change is audited. A server that must not be upgraded on its own
gets a tag whose rule says manual.
*/

// Release modes of a rule.
const (
	ReleaseManual = "manual"
	ReleaseAuto   = "auto"
)

// Release window bounds: long enough for an upgrade to start in, and the
// default soak before an offered release is installed on its own.
const (
	minReleaseWindowMinutes = 120
	defaultReleaseDelayDays = 30
	maxReleaseDelayDays     = 365
)

// validateRelease checks and fills a rule's release part. A rule from an
// older console sends none of it, and keeps upgrading releases by hand.
func (r *PackageRule) validateRelease() error {
	switch r.Release {
	case "", ReleaseManual:
		r.Release = ReleaseManual
	case ReleaseAuto:
	default:
		return fmt.Errorf("%q is not a way to upgrade releases; use manual or auto", r.Release)
	}
	if r.ReleaseWindowMinutes == 0 && len(r.ReleaseWindowDays) == 0 && r.ReleaseWindowStartMinute == 0 {
		r.ReleaseWindowDays, r.ReleaseWindowStartMinute, r.ReleaseWindowMinutes = []int{0}, 120, 240
		if r.Release == ReleaseManual && r.ReleaseDelayDays == 0 {
			r.ReleaseDelayDays = defaultReleaseDelayDays
		}
	}
	if r.ReleaseWindowStartMinute < 0 || r.ReleaseWindowStartMinute > 1439 {
		return errors.New("a release window starts between 00:00 and 23:59")
	}
	if r.ReleaseWindowMinutes < minReleaseWindowMinutes || r.ReleaseWindowMinutes > 1440 {
		return errors.New("a release window lasts between 2 and 24 hours")
	}
	if r.ReleaseDelayDays < 0 || r.ReleaseDelayDays > maxReleaseDelayDays {
		return errors.New("wait between 0 and 365 days after a release is offered")
	}
	days := map[int]bool{}
	for _, d := range r.ReleaseWindowDays {
		if d < 0 || d > 6 {
			return errors.New("release window days are 0 (Sunday) to 6 (Saturday)")
		}
		days[d] = true
	}
	if r.Release == ReleaseAuto {
		if r.Mode == PackagesOff {
			return errors.New("a rule that does not look for updates cannot upgrade releases on its own; " +
				"choose notify or more first")
		}
		if len(days) == 0 {
			return errors.New("a rule that upgrades releases on its own needs at least one day for its release window")
		}
	}
	r.ReleaseWindowDays = sortedDays(days)
	return nil
}

// releaseWindow is r's release window as a rule windowStart and nextWindow
// can read.
func (r PackageRule) releaseWindow() PackageRule {
	return PackageRule{Mode: PackagesAll, WindowDays: r.ReleaseWindowDays,
		WindowStartMinute: r.ReleaseWindowStartMinute, WindowMinutes: r.ReleaseWindowMinutes}
}

func sortedDays(days map[int]bool) []int {
	out := []int{}
	for d := 0; d < 7; d++ {
		if days[d] {
			out = append(out, d)
		}
	}
	return out
}

func intDays(in []int32) []int {
	out := make([]int, 0, len(in))
	for _, d := range in {
		out = append(out, int(d))
	}
	return out
}

func int32Days(in []int) []int32 {
	out := make([]int32, len(in))
	for i, d := range in {
		out[i] = int32(d)
	}
	return out
}

// offeredRelease is the release a report offers, or "" for none: no
// newer release, a distribution Argus does not upgrade, or a check that
// failed and so says nothing either way.
func offeredRelease(r *PackageReport) (string, bool) {
	if r == nil || r.Error != "" {
		return "", false
	}
	if r.Release == nil || r.Release.Next == "" || r.Release.Reason != "" {
		return "", true
	}
	return r.Release.Next, true
}

// releaseDue says whether rule upgrades the server's release now: the
// window it would start in, or why it does not. offered and offeredAt are
// the release the server offers and since when, as kept on agents.
func releaseDue(rule PackageRule, report *PackageReport, canRelease bool, offered string, offeredAt *time.Time,
	now time.Time) (time.Time, string) {
	switch {
	case rule.Release != ReleaseAuto:
		return time.Time{}, "its rule upgrades releases by hand"
	case rule.Mode == PackagesOff:
		return time.Time{}, "its rule does not look for updates"
	case !canRelease:
		return time.Time{}, "its agent is too old to upgrade the operating system; update the agent first"
	case report == nil || !report.Supported:
		return time.Time{}, "its agent has not said what it can update yet"
	}
	next, _ := offeredRelease(report)
	if next == "" {
		return time.Time{}, "no newer release is offered"
	}
	if why := releaseBlocked(report); why != "" {
		return time.Time{}, why
	}
	if offered != next || offeredAt == nil {
		return time.Time{}, "the release was only just offered"
	}
	if from := offeredAt.Add(time.Duration(rule.ReleaseDelayDays) * 24 * time.Hour); now.Before(from) {
		return time.Time{}, "waiting " + plural0(rule.ReleaseDelayDays, "day") + " after the release was offered"
	}
	start, ok := rule.releaseWindow().windowStart(now, report.UTCOffsetMinutes)
	if !ok {
		return time.Time{}, "outside its release window"
	}
	return start, ""
}

// releaseBlocked is what keeps the server from being upgraded now, in the
// agent's words, or "".
func releaseBlocked(report *PackageReport) string {
	if len(report.Unfinished) > 0 {
		return "dpkg has left " + strings.Join(report.Unfinished, ", ") + " half installed"
	}
	if b := report.Release.Blockers; len(b) > 0 {
		return "not ready: " + strings.Join(b, "; ")
	}
	return ""
}

func plural0(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

/* ── What the control plane keeps ────────────────────────────────────────── */

// noteReleaseOffered keeps since when the server has offered the release
// its report offers. A failed check says nothing and changes nothing; a
// different release starts the clock again.
func (s *Store) noteReleaseOffered(ctx context.Context, host string, r *PackageReport) error {
	next, known := offeredRelease(r)
	if !known {
		return nil
	}
	var want *string
	if next != "" {
		want = &next
	}
	_, err := s.db(ctx).Exec(ctx, `
		UPDATE agents SET release_offered = $2,
		       release_offered_at = CASE WHEN $2::text IS NULL THEN NULL ELSE now() END
		 WHERE lower(hostname) = lower($1) AND release_offered IS DISTINCT FROM $2::text`, host, want)
	return err
}

// releaseOffered is the release host offers and since when.
func (s *Store) releaseOffered(ctx context.Context, host string) (string, *time.Time, error) {
	var (
		offered *string
		at      *time.Time
	)
	err := s.db(ctx).QueryRow(ctx, `SELECT release_offered, release_offered_at FROM agents WHERE lower(hostname) = lower($1)`,
		host).Scan(&offered, &at)
	if errors.Is(err, caduceus.ErrNoRows) || offered == nil {
		return "", nil, nil
	}
	return *offered, at, err
}

// ReleasePause is the automatic release upgrade that ended badly and so
// stops the others until an admin resumes them.
type ReleasePause struct {
	RunID    string    `json:"runId"`
	Hostname string    `json:"hostname"`
	Release  string    `json:"release"`
	State    string    `json:"state"`
	At       time.Time `json:"at"`
}

// ReleasePause is the run that pauses automatic release upgrades, or nil.
func (s *Store) ReleasePause(ctx context.Context) (*ReleasePause, error) {
	return releasePause(ctx, s.db(ctx))
}

func releasePause(ctx context.Context, q pgxQuerier) (*ReleasePause, error) {
	var p ReleasePause
	err := q.QueryRow(ctx, `
		SELECT id::text, asset_hostname, expect, state, COALESCE(finished_at, updated_at)
		  FROM package_runs
		 WHERE mode = 'release_upgrade' AND trigger = 'automatic' AND state IN ('failed', 'interrupted')
		   AND COALESCE(finished_at, updated_at) >
		       COALESCE((SELECT release_auto_resumed_at FROM gateway_policy LIMIT 1), '-infinity'::timestamptz)
		 ORDER BY COALESCE(finished_at, updated_at) DESC LIMIT 1`).Scan(&p.RunID, &p.Hostname, &p.Release, &p.State, &p.At)
	if errors.Is(err, caduceus.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// ResumeReleaseUpgrades lets automatic release upgrades start again after
// one ended badly.
func (s *Store) ResumeReleaseUpgrades(ctx context.Context) error {
	_, err := s.db(ctx).Exec(ctx, `UPDATE gateway_policy SET release_auto_resumed_at = now()`)
	return err
}

// Why an automatic release upgrade did not start, from startAutoRelease.
var (
	errReleasePaused = errors.New("automatic release upgrades are paused")
	errReleaseBusy   = errors.New("another server's release upgrade is going")
)

// startAutoRelease creates an automatic release upgrade, unless they are
// paused or another server in the organization has one going or waiting.
// The check and the insert are one transaction under a lock, so two
// servers checking in at once cannot both start.
func (s *Store) startAutoRelease(ctx context.Context, n newRun) (PackageRun, error) {
	tx, err := s.db(ctx).Begin(ctx)
	if err != nil {
		return PackageRun{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The schema is the organization: one lock per organization.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('argus.release_auto:' || current_schema()))`); err != nil {
		return PackageRun{}, err
	}
	if p, err := releasePause(ctx, tx); err != nil {
		return PackageRun{}, err
	} else if p != nil {
		return PackageRun{}, errReleasePaused
	}
	var busy bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM package_runs WHERE mode = 'release_upgrade'
		                  AND state IN ('awaiting_approval','waiting','queued','running','rebooting'))`).Scan(&busy); err != nil {
		return PackageRun{}, err
	}
	if busy {
		return PackageRun{}, errReleaseBusy
	}
	run, err := s.insertRun(ctx, tx, n)
	if err != nil {
		return run, err
	}
	return run, tx.Commit(ctx)
}

/* ── On a heartbeat ──────────────────────────────────────────────────────── */

// startAutomaticRelease starts the release upgrade rule calls for on host,
// once per release window, when everything releaseDue asks is so.
func (a *API) startAutomaticRelease(ctx context.Context, host, assetHost string, rule PackageRule,
	policy PackagePolicy, now time.Time) {
	if rule.Release != ReleaseAuto || rule.Mode == PackagesOff {
		return
	}
	report, st, err := a.store.packageReportFor(ctx, host)
	if err != nil {
		return
	}
	offered, offeredAt, err := a.store.releaseOffered(ctx, host)
	if err != nil {
		a.log.Error("cannot read since when a release is offered", "hostname", host, "error", err)
		return
	}
	start, why := releaseDue(rule, policy.onClock(report, now), st != nil && st.Release, offered, offeredAt, now)
	if why != "" {
		return
	}
	if pending, err := a.store.hasPendingRun(ctx, a.store.db(ctx), host); err != nil || pending {
		return
	}
	run, err := a.store.startAutoRelease(ctx, newRun{
		Hostname: host, AssetHostname: assetHost, Mode: PackagesRelease, Holds: []string{}, Reboot: "if_needed",
		Trigger: "automatic", State: RunQueued, RequestedBy: "", WindowStart: &start, Expect: offered,
	})
	switch {
	case errors.Is(err, ErrRunActive), errors.Is(err, errReleasePaused), errors.Is(err, errReleaseBusy):
		return
	case err != nil:
		a.log.Error("cannot start an automatic release upgrade", "hostname", host, "error", err)
		return
	}
	a.auditPackages(ctx, AuditEvent{
		Action: "packages.run_started", Severity: "notice", Target: assetHost,
		Detail: fmt.Sprintf("Started upgrading %s from %s to %s in its release window, as its update rule (%s) says: "+
			"offered for %s, the rule waits %s. The server reboots into the new release.",
			assetHost, report.Release.Current, report.Release.nextLabel(), ruleName(rule),
			plural0(int(now.Sub(*offeredAt).Hours()/24), "day"), plural0(rule.ReleaseDelayDays, "day")),
	})
	a.log.Info("automatic release upgrade started", "hostname", host, "run", run.ID, "release", offered)
}

/* ── On the Updates tab ──────────────────────────────────────────────────── */

// AutoRelease is what a server's rule will do about the release it
// offers, for the Updates tab: nil when the rule upgrades by hand or no
// release is offered.
type AutoRelease struct {
	Release string `json:"release"`
	// From is when the rule's wait is over; NextWindow the first moment
	// at or after it that a release window is open.
	OfferedAt  *time.Time `json:"offeredAt"`
	From       *time.Time `json:"from"`
	NextWindow *time.Time `json:"nextWindow"`
	DelayDays  int        `json:"delayDays"`
	// Waiting is what stands in the way other than time: a blocker, an
	// old agent. Empty when only the clock does.
	Waiting string        `json:"waiting,omitempty"`
	Paused  *ReleasePause `json:"paused,omitempty"`
}

// autoReleaseFor fills the Updates tab's AutoRelease.
func (a *API) autoReleaseFor(ctx context.Context, agent string, v PackagesView, now time.Time) (*AutoRelease, error) {
	next, _ := offeredRelease(v.Report)
	if v.Rule.Release != ReleaseAuto || v.Rule.Mode == PackagesOff || next == "" {
		return nil, nil
	}
	offered, offeredAt, err := a.store.releaseOffered(ctx, agent)
	if err != nil {
		return nil, err
	}
	out := &AutoRelease{Release: v.Report.Release.nextLabel(), DelayDays: v.Rule.ReleaseDelayDays}
	from := now
	if offered == next && offeredAt != nil {
		f := offeredAt.Add(time.Duration(v.Rule.ReleaseDelayDays) * 24 * time.Hour)
		out.OfferedAt, out.From = offeredAt, &f
		if f.After(from) {
			from = f
		}
	}
	// A window already open at from may start it at from, not when the
	// window opened.
	if w := v.Rule.releaseWindow().nextWindow(from, v.ClockOffsetMinutes); w != nil && w.Before(from) {
		out.NextWindow = &from
	} else {
		out.NextWindow = w
	}
	if !v.CanUpgradeRelease {
		out.Waiting = "its agent is too old to upgrade the operating system; update the agent first"
	} else {
		out.Waiting = releaseBlocked(v.Report)
	}
	if out.Paused, err = a.store.ReleasePause(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

/* ── Settings ────────────────────────────────────────────────────────────── */

func (a *API) postResumeReleaseUpgrades(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !a.privileged(w, sess, "resuming automatic release upgrades", "admin", "owner") {
		return
	}
	p, err := a.store.ReleasePause(r.Context())
	if err != nil {
		a.fail(w, "release upgrades", err)
		return
	}
	if p == nil {
		writeErr(w, http.StatusConflict, "automatic release upgrades are not paused")
		return
	}
	if err := a.store.ResumeReleaseUpgrades(r.Context()); err != nil {
		a.fail(w, "release upgrades", err)
		return
	}
	a.auditAsset(r, AuditEvent{
		Action: "packages.release_resumed", Severity: "notice", ActorEmail: sess.Email, Target: "package updates",
		Detail: fmt.Sprintf("Resumed automatic release upgrades, paused since the upgrade of %s to %s %s (run %s).",
			p.Hostname, p.Release, strings.ReplaceAll(p.State, "_", " "), p.RunID),
	})
	writeJSON(w, http.StatusOK, map[string]bool{"resumed": true})
}

// pausesReleases is a run whose end pauses automatic release upgrades.
func pausesReleases(r PackageRun) bool {
	return r.Mode == PackagesRelease && r.Trigger == "automatic" && (r.State == RunFailed || r.State == RunInterrupted)
}
