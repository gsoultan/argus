package control

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestSpaceReportBoundedKeepsListsAndLimits(t *testing.T) {
	r := SpaceReport{Error: strings.Repeat("x", 5000)}
	for range maxSpaceFS + 3 {
		f := SpaceFS{Mount: "/"}
		for range 400 {
			f.Dirs = append(f.Dirs, SpaceDir{Path: "/x"})
		}
		r.Filesystems = append(r.Filesystems, f)
	}
	r.bounded()
	total := 0
	for _, f := range r.Filesystems {
		total += len(f.Dirs)
		if f.Largest == nil || f.Dirs == nil {
			t.Fatal("lists must be lists, never null")
		}
	}
	if len(r.Filesystems) != maxSpaceFS || total != maxSpaceDirsTotal || len(r.Error) > 1010 {
		t.Fatalf("kept %d filesystems, %d folders, an error of %d", len(r.Filesystems), total, len(r.Error))
	}
}

/* ── With a database ─────────────────────────────────────────────────────── */

type spaceEnv struct{ pkgEnv }

func spaceAPI(t *testing.T) spaceEnv {
	t.Helper()
	// The log cleanup rules say whether a deletion waits for approval; they
	// are put back as they were.
	return spaceEnv{logsAPI(t).pkgEnv}
}

func (e spaceEnv) server(t *testing.T, tags ...string) (Asset, string) {
	asset, cred := e.pkgEnv.server(t, tags...)
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = e.s.pool.Exec(ctx, `DELETE FROM disk_space WHERE hostname = lower($1)`, asset.Hostname)
		_, _ = e.s.pool.Exec(ctx, `DELETE FROM disk_space_history WHERE hostname = lower($1)`, asset.Hostname)
		_, _ = e.s.pool.Exec(ctx, `DELETE FROM disk_space_runs WHERE lower(hostname) = lower($1)`, asset.Hostname)
	})
	return asset, cred
}

func (e spaceEnv) beat(t *testing.T, cred, host string, b *SpaceBeat) *SpaceOrders {
	t.Helper()
	body := map[string]any{"hostname": host, "version": "1.2.0", "active_sessions": 0}
	if b != nil {
		body["space"] = b
	}
	raw, _ := json.Marshal(body)
	w := do(t, e.h, http.MethodPost, "/api/v1/report/heartbeat", cred, string(raw))
	if w.Code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", w.Code, w.Body)
	}
	var out map[string]json.RawMessage
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	p, ok := out["space"]
	if !ok {
		return nil
	}
	var o SpaceOrders
	if err := json.Unmarshal(p, &o); err != nil {
		t.Fatalf("space: %v", err)
	}
	return &o
}

func (e spaceEnv) view(t *testing.T, asset Asset, token string, want int) DiskSpaceView {
	t.Helper()
	w := do(t, e.h, http.MethodGet, "/api/v1/assets/"+asset.ID+"/disk-space", token, "")
	if w.Code != want {
		t.Fatalf("view: %d %s, want %d", w.Code, w.Body, want)
	}
	var v DiskSpaceView
	_ = json.Unmarshal(w.Body.Bytes(), &v)
	return v
}

func spaceTestReport(at time.Time, used uint64, varBytes int64) *SpaceReport {
	return &SpaceReport{ScannedAt: at, Took: 1200, Filesystems: []SpaceFS{{
		Mount: "/", FS: "ext4", Total: 40 << 30, Used: used, Avail: 40<<30 - used, Counted: int64(used),
		Dirs:    []SpaceDir{{Path: "/", Bytes: int64(used), Items: 3}, {Path: "/var", Bytes: varBytes, Items: 2}},
		Largest: []SpaceFile{{Path: "/var/log/syslog", Bytes: 1 << 30, Modified: at, Kind: "log"}},
	}}}
}

// From an asked-for scan to the view: the agent is asked until it answers,
// the report is shown, and who asked is on the record.
func TestDiskSpaceScanAskedAndShown(t *testing.T) {
	e := spaceAPI(t)
	asset, cred := e.server(t)

	// Nothing to ask an agent that has not said it can walk its disks.
	if w := do(t, e.h, http.MethodPost, "/api/v1/assets/"+asset.ID+"/disk-space/scan", "admin-token", ""); w.Code != http.StatusConflict {
		t.Fatalf("scan before the agent reported: %d %s", w.Code, w.Body)
	}
	o := e.beat(t, cred, asset.Hostname, &SpaceBeat{Supported: true})
	if o == nil || !o.Scan || o.ScanID != "" {
		t.Fatalf("orders %+v", o)
	}
	if w := do(t, e.h, http.MethodPost, "/api/v1/assets/"+asset.ID+"/disk-space/scan", "auditor-token", ""); w.Code != http.StatusForbidden {
		t.Fatalf("an auditor asked for a scan: %d", w.Code)
	}
	w := do(t, e.h, http.MethodPost, "/api/v1/assets/"+asset.ID+"/disk-space/scan", "admin-token", "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("scan: %d %s", w.Code, w.Body)
	}
	var asked struct{ ScanID string }
	_ = json.Unmarshal(w.Body.Bytes(), &asked)
	// Asking twice keeps the first.
	w = do(t, e.h, http.MethodPost, "/api/v1/assets/"+asset.ID+"/disk-space/scan", "admin-token", "")
	var again struct{ ScanID string }
	_ = json.Unmarshal(w.Body.Bytes(), &again)
	if asked.ScanID == "" || again.ScanID != asked.ScanID {
		t.Fatalf("scan ids %q then %q", asked.ScanID, again.ScanID)
	}
	if v := e.view(t, asset, "auditor-token", http.StatusOK); !v.ScanAsked || v.Report != nil {
		t.Fatalf("view after asking: %+v", v)
	}
	if o := e.beat(t, cred, asset.Hostname, &SpaceBeat{Supported: true, Scanning: true}); o.ScanID != asked.ScanID {
		t.Fatalf("the scan was not sent: %+v", o)
	}
	now := time.Now().UTC().Truncate(time.Second)
	o = e.beat(t, cred, asset.Hostname, &SpaceBeat{Supported: true, ScanID: asked.ScanID,
		Report: spaceTestReport(now, 30<<30, 20<<30)})
	if o.ScanID != "" {
		t.Fatalf("the scan is still asked for once answered: %+v", o)
	}
	v := e.view(t, asset, "auditor-token", http.StatusOK)
	if v.ScanAsked || v.Report == nil || len(v.Report.Filesystems) != 1 || v.Report.Filesystems[0].Dirs[1].Path != "/var" {
		t.Fatalf("view: %+v", v)
	}
	if len(v.Before) != 0 {
		t.Errorf("a first walk has nothing to compare to: %+v", v.Before)
	}
	e.view(t, asset, "operator-token", http.StatusForbidden)

	var n int
	if err := e.s.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM audit_events WHERE action = 'disks.space_scan_requested' AND target = $1`,
		asset.Hostname).Scan(&n); err != nil || n != 2 {
		t.Fatalf("audit rows %d, %v", n, err)
	}
}

// What grew this week: the view compares to the walk closest to a week
// before, and failing that the oldest it has.
func TestDiskSpaceComparesToAWeekBefore(t *testing.T) {
	e := spaceAPI(t)
	asset, cred := e.server(t)
	now := time.Now().UTC().Truncate(time.Second)
	for _, c := range []struct {
		daysAgo int
		used    uint64
		varB    int64
	}{{10, 20 << 30, 10 << 30}, {8, 25 << 30, 15 << 30}, {3, 28 << 30, 18 << 30}} {
		e.beat(t, cred, asset.Hostname, &SpaceBeat{Supported: true,
			Report: spaceTestReport(now.AddDate(0, 0, -c.daysAgo), c.used, c.varB)})
	}
	// The latest report is from 3 days ago: a week before it is 10 days ago.
	v := e.view(t, asset, "admin-token", http.StatusOK)
	if b := v.Before["/"]; b.Used != 20<<30 || b.Dirs["/var"] != 10<<30 {
		t.Fatalf("before %+v, want the walk 10 days ago", b)
	}
	e.beat(t, cred, asset.Hostname, &SpaceBeat{Supported: true, Report: spaceTestReport(now, 30<<30, 20<<30)})
	v = e.view(t, asset, "admin-token", http.StatusOK)
	if b := v.Before["/"]; b.Used != 25<<30 {
		t.Fatalf("before %+v, want the latest walk at least a week before", b)
	}
	// A failed walk keeps no history, and the latest report says why.
	e.beat(t, cred, asset.Hostname, &SpaceBeat{Supported: true, Report: &SpaceReport{ScannedAt: now.Add(time.Minute),
		Error: "boom", Filesystems: []SpaceFS{}}})
	if v := e.view(t, asset, "admin-token", http.StatusOK); v.Report.Error != "boom" {
		t.Fatalf("report %+v", v.Report)
	}

	// With only a recent walk, the oldest at least a day before stands in.
	asset2, cred2 := e.server(t)
	e.beat(t, cred2, asset2.Hostname, &SpaceBeat{Supported: true, Report: spaceTestReport(now.AddDate(0, 0, -2), 28<<30, 18<<30)})
	e.beat(t, cred2, asset2.Hostname, &SpaceBeat{Supported: true, Report: spaceTestReport(now, 30<<30, 20<<30)})
	if b := e.view(t, asset2, "admin-token", http.StatusOK).Before["/"]; b.Used != 28<<30 {
		t.Fatalf("before %+v, want the walk 2 days ago", b)
	}
}

// A control plane that does not know the server sends no orders: its agent
// does not walk its disks for nobody. An older agent gets none either.
func TestDiskSpaceOlderAgent(t *testing.T) {
	e := spaceAPI(t)
	asset, cred := e.server(t)
	if o := e.beat(t, cred, asset.Hostname, nil); o != nil {
		t.Errorf("orders for an older agent: %+v", o)
	}
	if v := e.view(t, asset, "admin-token", http.StatusOK); v.Reported || v.Before == nil {
		t.Errorf("view %+v", v)
	}
}

/* ── Deleting ────────────────────────────────────────────────────────────── */

func spaceDeleteReport(at time.Time) *SpaceReport {
	r := spaceTestReport(at, 30<<30, 20<<30)
	r.Filesystems[0].Largest = []SpaceFile{
		{Path: "/home/deploy/backup.sql.gz", Bytes: 2 << 30, Modified: at.Add(-48 * time.Hour), Kind: "archive"},
		{Path: "/var/log/syslog", Bytes: 1 << 30, Modified: at, Kind: "log"},
		{Path: "/home/deploy/core.1", Bytes: 1 << 29, Modified: at.Add(-time.Hour), Kind: "dump"},
	}
	return r
}

// Only what the last walk listed on that filesystem, and of a kind deleted
// by hand, can be named: the console cannot send an arbitrary path.
func TestPlanSpaceDelete(t *testing.T) {
	r := *spaceDeleteReport(time.Now())
	for _, c := range []struct {
		mount string
		paths []string
		want  string
	}{
		{"/data", []string{"/home/deploy/backup.sql.gz"}, "no filesystem"},
		{"/", nil, "pick the files"},
		{"/", []string{"/etc/shadow"}, "not in the last walk"},
		{"/", []string{"/home/deploy/../deploy/backup.sql.gz"}, "not in the last walk"},
		{"/", []string{"/var/log/syslog"}, "Logs tab"},
	} {
		if _, err := planSpaceDelete(r, c.mount, c.paths); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %v: %v, want %q", c.mount, c.paths, err, c.want)
		}
	}
	many := make([]string, maxSpaceDelete+1)
	for i := range many {
		many[i] = "/home/deploy/backup.sql.gz"
	}
	if _, err := planSpaceDelete(r, "/", many); err == nil {
		t.Error("more files than an agent takes were planned")
	}
	p, err := planSpaceDelete(r, "/", []string{"/home/deploy/backup.sql.gz", "/home/deploy/core.1", "/home/deploy/backup.sql.gz"})
	if err != nil {
		t.Fatal(err)
	}
	// The same file twice is one file; it goes with the size and time the
	// walk saw, which the agent checks again.
	if len(p.Files) != 2 || p.Bytes != 2<<30+1<<29 || !p.Files[0].Modified.Equal(r.Filesystems[0].Largest[0].Modified) {
		t.Fatalf("plan %+v", p)
	}
	if !strings.HasPrefix(p.Summary, "delete 2 files on /") {
		t.Errorf("summary %q", p.Summary)
	}
}

func (e spaceEnv) del(t *testing.T, asset Asset, token, body string, want int) DiskSpaceRun {
	t.Helper()
	w := do(t, e.h, http.MethodPost, "/api/v1/assets/"+asset.ID+"/disk-space/delete", token, body)
	if w.Code != want {
		t.Fatalf("delete: %d %s, want %d", w.Code, w.Body, want)
	}
	var r DiskSpaceRun
	_ = json.Unmarshal(w.Body.Bytes(), &r)
	return r
}

// From asking to the record: typed confirmation, one deletion at a time,
// sent once, no taking back once sent, and every file removed or left
// alone named in the audit, once.
func TestDiskSpaceDeleteFromAskToRecord(t *testing.T) {
	e := spaceAPI(t)
	asset, cred := e.server(t)
	now := time.Now().UTC().Truncate(time.Second)
	e.beat(t, cred, asset.Hostname, &SpaceBeat{Supported: true, Report: spaceDeleteReport(now)})
	v := e.view(t, asset, "admin-token", http.StatusOK)
	if v.Confirm == "" || v.NeedsApproval || len(v.Runs) != 0 {
		t.Fatalf("view %+v", v)
	}
	body := func(confirm string, paths ...string) string {
		b, _ := json.Marshal(spaceDeleteAsk{Mount: "/", Paths: paths, Confirm: confirm})
		return string(b)
	}
	e.del(t, asset, "admin-token", body("", "/home/deploy/backup.sql.gz"), http.StatusBadRequest)
	e.del(t, asset, "operator-token", body(v.Confirm, "/home/deploy/backup.sql.gz"), http.StatusForbidden)
	e.del(t, asset, "admin-token", body(v.Confirm, "/var/log/syslog"), http.StatusBadRequest)
	run := e.del(t, asset, "admin-token", body(v.Confirm, "/home/deploy/backup.sql.gz", "/home/deploy/core.1"), http.StatusAccepted)
	if run.State != RunQueued || len(run.Files) != 2 {
		t.Fatalf("run %+v", run)
	}
	e.del(t, asset, "admin-token", body(v.Confirm, "/home/deploy/core.1"), http.StatusConflict)

	o := e.beat(t, cred, asset.Hostname, &SpaceBeat{Supported: true})
	if o.Run == nil || o.Run.ID != run.ID || len(o.Run.Files) != 2 || o.Run.Files[0].Bytes != 2<<30 {
		t.Fatalf("orders %+v", o.Run)
	}
	if w := do(t, e.h, http.MethodPost, "/api/v1/disk-space-runs/"+run.ID+"/cancel", "admin-token", ""); w.Code != http.StatusConflict {
		t.Fatalf("taken back after it was sent: %d %s", w.Code, w.Body)
	}
	e.beat(t, cred, asset.Hostname, &SpaceBeat{Supported: true, Run: &SpaceRunStatus{ID: run.ID, State: RunRunning}})
	done := &SpaceRunStatus{ID: run.ID, State: RunDone, Freed: 2 << 30,
		Removed: []SpaceRemoved{{Path: "/home/deploy/backup.sql.gz", Bytes: 2 << 30}},
		Skipped: []SpaceSkipped{{Path: "/home/deploy/core.1", Why: "it changed since the scan"}}}
	if o := e.beat(t, cred, asset.Hostname, &SpaceBeat{Supported: true, Run: done}); o.Run != nil {
		t.Fatal("a finished deletion was sent again")
	}
	v = e.view(t, asset, "auditor-token", http.StatusOK)
	if len(v.Runs) != 1 || v.Runs[0].State != RunDone || v.Runs[0].Freed != 2<<30 || len(v.Runs[0].Skipped) != 1 {
		t.Fatalf("runs %+v", v.Runs)
	}
	a := lastAuditOn(t, e.s, asset.Hostname)
	if a.Action != "disks.space_delete_finished" || !strings.Contains(a.Detail, "/home/deploy/backup.sql.gz") ||
		!strings.Contains(a.Detail, "it changed since the scan") {
		t.Errorf("audit = %s: %s", a.Action, a.Detail)
	}
	e.beat(t, cred, asset.Hostname, &SpaceBeat{Supported: true, Run: done})
	if n := auditCount(t, e.s, "disks.space_delete_finished", asset.Hostname); n != 1 {
		t.Errorf("finished audited %d times", n)
	}
	if n := auditCount(t, e.s, "disks.space_delete_requested", asset.Hostname); n != 1 {
		t.Errorf("requested audited %d times", n)
	}
}

// Where the server's log cleanup rule asks for a second admin, so does a
// deletion: nothing is sent until another admin approves, and one waiting
// can be taken back.
func TestDiskSpaceDeleteNeedsAnotherAdmin(t *testing.T) {
	e := spaceAPI(t)
	p, _ := e.s.LogCleanupPolicy(context.Background())
	r := defaultLogRule()
	r.Tag, r.NeedsApproval = "prod", true
	p.Rules = append([]LogCleanupRule{r}, p.Rules...)
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := e.s.SaveLogCleanupPolicy(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	asset, cred := e.server(t, "prod")
	e.beat(t, cred, asset.Hostname, &SpaceBeat{Supported: true, Report: spaceDeleteReport(time.Now().UTC())})
	v := e.view(t, asset, "admin-token", http.StatusOK)
	if !v.NeedsApproval {
		t.Fatal("the view does not say a deletion waits")
	}
	ask := `{"mount":"/","paths":["/home/deploy/core.1"],"confirm":"` + v.Confirm + `"}`
	run := e.del(t, asset, "admin-token", ask, http.StatusAccepted)
	if run.State != RunAwaitingApproval {
		t.Fatalf("state = %s", run.State)
	}
	if o := e.beat(t, cred, asset.Hostname, &SpaceBeat{Supported: true}); o.Run != nil {
		t.Fatal("a deletion waiting for approval was sent")
	}
	if w := do(t, e.h, http.MethodPost, "/api/v1/disk-space-runs/"+run.ID+"/cancel", "admin-token", ""); w.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	run = e.del(t, asset, "admin-token", ask, http.StatusAccepted)
	if w := do(t, e.h, http.MethodPost, "/api/v1/disk-space-runs/"+run.ID+"/approve", "admin-token", ""); w.Code != http.StatusForbidden {
		t.Errorf("self-approval: %d %s", w.Code, w.Body)
	}
	if w := do(t, e.h, http.MethodPost, "/api/v1/disk-space-runs/"+run.ID+"/approve", "second-token", ""); w.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	if o := e.beat(t, cred, asset.Hostname, &SpaceBeat{Supported: true}); o.Run == nil || o.Run.ID != run.ID {
		t.Fatal("an approved deletion was not sent")
	}
	if a := lastAuditOn(t, e.s, asset.Hostname); a.Action != "disks.space_delete_approved" {
		t.Errorf("audit = %s", a.Action)
	}
	if n := auditCount(t, e.s, "disks.space_delete_cancelled", asset.Hostname); n != 1 {
		t.Errorf("cancelled audited %d times", n)
	}
}
