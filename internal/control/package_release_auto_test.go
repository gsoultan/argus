package control

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestReleaseRuleValidate(t *testing.T) {
	// A rule from a console that knows nothing of release upgrades keeps
	// upgrading them by hand, with a window ready for when it is turned on.
	r := PackageRule{Mode: PackagesSecurity, WindowDays: []int{0}, WindowStartMinute: 120, WindowMinutes: 120}
	if err := r.validateRelease(); err != nil {
		t.Fatal(err)
	}
	if r.Release != ReleaseManual || r.ReleaseWindowMinutes != 240 || r.ReleaseDelayDays != 30 ||
		len(r.ReleaseWindowDays) != 1 {
		t.Errorf("defaults = %+v", r)
	}
	auto := func(patch func(*PackageRule)) error {
		r := PackageRule{Mode: PackagesNotify, Release: ReleaseAuto, ReleaseWindowDays: []int{6, 0, 6},
			ReleaseWindowStartMinute: 60, ReleaseWindowMinutes: 180, ReleaseDelayDays: 14}
		patch(&r)
		return r.validateRelease()
	}
	if err := auto(func(*PackageRule) {}); err != nil {
		t.Errorf("good rule: %v", err)
	}
	for name, c := range map[string]struct {
		patch func(*PackageRule)
		want  string
	}{
		"off":          {func(r *PackageRule) { r.Mode = PackagesOff }, "does not look for updates"},
		"no days":      {func(r *PackageRule) { r.ReleaseWindowDays = nil }, "at least one day"},
		"short window": {func(r *PackageRule) { r.ReleaseWindowMinutes = 60 }, "between 2 and 24 hours"},
		"long delay":   {func(r *PackageRule) { r.ReleaseDelayDays = 400 }, "between 0 and 365"},
		"bad day":      {func(r *PackageRule) { r.ReleaseWindowDays = []int{7} }, "0 (Sunday) to 6"},
		"bad mode":     {func(r *PackageRule) { r.Release = "sometimes" }, "manual or auto"},
	} {
		if err := auto(c.patch); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

func TestReleaseDue(t *testing.T) {
	now := time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC) // a Sunday, 03:00
	rule := PackageRule{Mode: PackagesNotify, Release: ReleaseAuto, ReleaseWindowDays: []int{0},
		ReleaseWindowStartMinute: 120, ReleaseWindowMinutes: 240, ReleaseDelayDays: 30}
	report := func(edit func(*PackageReport)) *PackageReport {
		r := pkgReport(now)
		r.Release = &ReleaseInfo{Distro: "ubuntu", Current: "Ubuntu 24.04.3 LTS", Version: "24.04", Next: "26.04",
			NextName: "Ubuntu 26.04.1 LTS", Tool: "do-release-upgrade"}
		if edit != nil {
			edit(r)
		}
		return r
	}
	longAgo := now.Add(-40 * 24 * time.Hour)
	recent := now.Add(-3 * 24 * time.Hour)
	manual := rule
	manual.Release = ReleaseManual

	for name, c := range map[string]struct {
		rule      PackageRule
		report    *PackageReport
		can       bool
		offered   string
		offeredAt *time.Time
		at        time.Time
		want      string
	}{
		"due":            {rule, report(nil), true, "26.04", &longAgo, now, ""},
		"by hand":        {manual, report(nil), true, "26.04", &longAgo, now, "by hand"},
		"old agent":      {rule, report(nil), false, "26.04", &longAgo, now, "too old"},
		"nothing new":    {rule, report(func(r *PackageReport) { r.Release.Next = "" }), true, "", nil, now, "no newer release"},
		"blocked":        {rule, report(func(r *PackageReport) { r.Release.Blockers = []string{"/ has 1 GB free"} }), true, "26.04", &longAgo, now, "not ready: / has 1 GB free"},
		"half installed": {rule, report(func(r *PackageReport) { r.Unfinished = []string{"grub-pc"} }), true, "26.04", &longAgo, now, "grub-pc"},
		"just offered":   {rule, report(nil), true, "", nil, now, "only just offered"},
		"other release":  {rule, report(nil), true, "25.10", &longAgo, now, "only just offered"},
		"soaking":        {rule, report(nil), true, "26.04", &recent, now, "waiting 30 days"},
		"out of window":  {rule, report(nil), true, "26.04", &longAgo, now.Add(5 * time.Hour), "outside its release window"},
	} {
		start, why := releaseDue(c.rule, c.report, c.can, c.offered, c.offeredAt, c.at)
		if c.want == "" {
			if why != "" || !start.Equal(time.Date(2026, 12, 6, 2, 0, 0, 0, time.UTC)) {
				t.Errorf("%s: start %v, why %q", name, start, why)
			}
			continue
		}
		if !strings.Contains(why, c.want) {
			t.Errorf("%s: why %q, want %q", name, why, c.want)
		}
	}
}

// releaseWindowNow is a release window open now, by a clock offset hours
// ahead of UTC.
func releaseWindowNow(now time.Time, offset int) (day, start int) {
	local := now.Add(time.Duration(offset) * time.Hour)
	start = local.Hour()*60 + local.Minute() - 10
	day = int(local.Weekday())
	if start < 0 {
		start += 1440
		day = (day + 6) % 7
	}
	return day, start
}

// clearReleases ends every release upgrade other tests left going, and
// resumes automatic ones, since both are the organization's and the test
// database is shared.
func clearReleases(t *testing.T, e pkgEnv) {
	t.Helper()
	ctx := context.Background()
	if _, err := e.s.pool.Exec(ctx, `UPDATE package_runs SET state = 'cancelled', finished_at = now()
		WHERE mode = 'release_upgrade' AND state IN ('awaiting_approval','waiting','queued','running','rebooting')`); err != nil {
		t.Fatal(err)
	}
	resume := func() {
		if _, err := e.s.pool.Exec(ctx, `UPDATE gateway_policy SET release_auto_resumed_at = now()`); err != nil {
			t.Errorf("resume: %v", err)
		}
	}
	resume()
	t.Cleanup(resume)
}

// The whole of an automatic release upgrade: offered, waited for, started
// in its window as the same run an admin would ask for, one server at a
// time, and a failure pausing the rest until an admin resumes them.
func TestPackageAutomaticReleaseUpgrade(t *testing.T) {
	e := packagesAPI(t)
	clearReleases(t, e)
	ctx := context.Background()
	tag := unique("relauto")
	first, cred1 := e.server(t, tag)
	second, cred2 := e.server(t, tag)
	now := time.Now().UTC()
	day, start := releaseWindowNow(now, 7)
	e.setRule(t, PackageRule{Tag: tag, Mode: PackagesNotify, WindowMinutes: 120, Release: ReleaseAuto, ReleaseWindowDays: []int{day},
		ReleaseWindowStartMinute: start, ReleaseWindowMinutes: 180, ReleaseDelayDays: 14})
	noble := func() *PackageReport {
		r := pkgReport(time.Now().UTC())
		r.UTCOffsetMinutes = 7 * 60
		r.Release = &ReleaseInfo{Distro: "ubuntu", Current: "Ubuntu 24.04.3 LTS", Version: "24.04", Next: "26.04",
			NextName: "Ubuntu 26.04.1 LTS", Tool: "do-release-upgrade"}
		return r
	}
	beat := func(cred string, a Asset, rep *PackageReport) *PackageOrders {
		_, o := e.beat(t, cred, a.Hostname, &PackageBeat{Supported: true, Reboot: true, ReleaseUpgrade: true, Report: rep})
		return o
	}

	// Offered today: the rule waits 14 days, and the tab says until when.
	for _, c := range []struct {
		cred string
		a    Asset
	}{{cred1, first}, {cred2, second}} {
		if o := beat(c.cred, c.a, noble()); o.Run != nil {
			t.Fatalf("started on the day it was offered: %+v", o.Run)
		}
	}
	v := e.view(t, first)
	if v.AutoRelease == nil || v.AutoRelease.From == nil || v.AutoRelease.NextWindow == nil ||
		v.AutoRelease.From.Sub(now) < 13*24*time.Hour || v.AutoRelease.NextWindow.Before(*v.AutoRelease.From) ||
		v.AutoRelease.Release != "Ubuntu 26.04.1 LTS" {
		t.Fatalf("auto release = %+v", v.AutoRelease)
	}
	// A report that offers the same release does not restart the clock.
	weeksAgo := now.Add(-15 * 24 * time.Hour)
	for _, a := range []Asset{first, second} {
		if _, err := e.s.pool.Exec(ctx, `UPDATE agents SET release_offered = '26.04', release_offered_at = $2
			WHERE lower(hostname) = lower($1)`, a.Hostname, weeksAgo); err != nil {
			t.Fatal(err)
		}
	}

	o := beat(cred1, first, noble())
	if o.Run == nil || o.Run.Mode != PackagesRelease || o.Run.Expect != "26.04" || o.Run.Reboot != "if_needed" {
		t.Fatalf("orders = %+v", o.Run)
	}
	run := e.run(t, o.Run.ID)
	if run.Trigger != "automatic" || run.Release != "26.04" || len(run.Holds) != 0 {
		t.Errorf("run = %+v", run)
	}
	if a := lastAuditOn(t, e.s, first.Hostname); a.Action != "packages.run_started" ||
		!strings.Contains(a.Detail, "to Ubuntu 26.04.1 LTS in its release window") || !strings.Contains(a.Detail, "offered for 15 days") {
		t.Errorf("audit = %s: %s", a.Action, a.Detail)
	}

	// One at a time: the other server waits while this one is going.
	if o := beat(cred2, second, noble()); o.Run != nil {
		t.Fatalf("a second release upgrade started alongside the first: %+v", o.Run)
	}

	// The first fails. Nothing else starts, in this window or any other,
	// until an admin resumes; Settings says which run stopped them.
	at := time.Now().UTC()
	e.beat(t, cred1, first.Hostname, &PackageBeat{Supported: true, ReleaseUpgrade: true, Run: &PackageRunStatus{
		ID: run.ID, State: "failed", StartedAt: &at, FinishedAt: &at, Message: "do-release-upgrade exited 1"}})
	if a := lastAuditOn(t, e.s, first.Hostname); a.Action != "packages.release_paused" {
		t.Errorf("audit = %s: %s", a.Action, a.Detail)
	}
	if o := beat(cred2, second, noble()); o.Run != nil {
		t.Fatalf("started while paused: %+v", o.Run)
	}
	w := do(t, e.h, http.MethodGet, "/api/v1/settings/package-updates", "admin-token", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"runId":"`+run.ID+`"`) {
		t.Fatalf("policy: %d %s", w.Code, w.Body)
	}
	if v := e.view(t, second); v.AutoRelease == nil || v.AutoRelease.Paused == nil || v.AutoRelease.Paused.RunID != run.ID {
		t.Errorf("tab while paused = %+v", v.AutoRelease)
	}

	if w := do(t, e.h, http.MethodPost, "/api/v1/settings/package-updates/release-resume", "operator-token", ""); w.Code != http.StatusForbidden {
		t.Fatalf("operator resumed: %d %s", w.Code, w.Body)
	}
	if w := do(t, e.h, http.MethodPost, "/api/v1/settings/package-updates/release-resume", "admin-token", ""); w.Code != http.StatusOK {
		t.Fatalf("resume: %d %s", w.Code, w.Body)
	}
	if w := do(t, e.h, http.MethodPost, "/api/v1/settings/package-updates/release-resume", "admin-token", ""); w.Code != http.StatusConflict {
		t.Fatalf("resume twice: %d %s", w.Code, w.Body)
	}
	if p, err := e.s.ReleasePause(ctx); err != nil || p != nil {
		t.Fatalf("still paused: %+v %v", p, err)
	}
	o = beat(cred2, second, noble())
	if o.Run == nil || o.Run.Mode != PackagesRelease {
		t.Fatalf("resumed, orders = %+v", o.Run)
	}
	// The failed server's window already had its turn.
	if o := beat(cred1, first, noble()); o.Run != nil {
		t.Fatalf("the failed server started again in the same window: %+v", o.Run)
	}
}

// The window's ordinary updates go first, and do not take the release
// upgrade's turn in that window.
func TestPackageAutomaticReleaseAfterUpdates(t *testing.T) {
	e := packagesAPI(t)
	clearReleases(t, e)
	tag := unique("relboth")
	asset, cred := e.server(t, tag)
	now := time.Now().UTC()
	day, start := releaseWindowNow(now, 0)
	e.setRule(t, PackageRule{Tag: tag, Mode: PackagesSecurity, WindowDays: []int{day}, WindowStartMinute: start,
		WindowMinutes: 180, Release: ReleaseAuto, ReleaseWindowDays: []int{day}, ReleaseWindowStartMinute: start,
		ReleaseWindowMinutes: 180, ReleaseDelayDays: 0})
	rep := func(updates ...PackageUpdate) *PackageReport {
		r := pkgReport(time.Now().UTC(), updates...)
		r.Release = &ReleaseInfo{Distro: "debian", Current: "Debian GNU/Linux 12 (bookworm)", Version: "12", Next: "13",
			NextName: "Debian 13 (trixie)", Tool: "apt"}
		return r
	}
	// Delay 0 still needs the release seen once before: the first report
	// starts the clock, the next one may start the upgrade.
	_, o := e.beat(t, cred, asset.Hostname, &PackageBeat{Supported: true, ReleaseUpgrade: true, Report: rep(openssl)})
	if o.Run == nil || o.Run.Mode != PackagesSecurity {
		t.Fatalf("first = %+v", o.Run)
	}
	_, o = e.beat(t, cred, asset.Hostname, &PackageBeat{Supported: true, ReleaseUpgrade: true})
	at := time.Now().UTC()
	e.beat(t, cred, asset.Hostname, &PackageBeat{Supported: true, ReleaseUpgrade: true, Run: &PackageRunStatus{
		ID: o.Run.ID, State: "done", StartedAt: &at, FinishedAt: &at}})
	_, o = e.beat(t, cred, asset.Hostname, &PackageBeat{Supported: true, ReleaseUpgrade: true, Report: rep()})
	if o.Run == nil || o.Run.Mode != PackagesRelease || o.Run.Expect != "13" {
		t.Fatalf("release = %+v", o.Run)
	}
}
