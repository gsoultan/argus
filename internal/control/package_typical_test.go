package control

import (
	"context"
	"testing"
)

// A run on a server that never did one of its kind had no estimate: the
// console only had that server's own runs to go by. PackageRunTypical
// gives it the organization's, from runs that finished their work only.
func TestPackageRunTypical(t *testing.T) {
	e := packagesAPI(t)
	asset, _ := e.server(t)
	ctx := context.Background()
	add := func(state string, secs, planned int) {
		t.Helper()
		if _, err := e.s.pool.Exec(ctx, `INSERT INTO package_runs
			(hostname, asset_hostname, mode, trigger, state, requested_by, started_at, finished_at, planned)
			VALUES ($1, $1, 'apt_sources_fix', 'manual', $2, 'admin@example', now() - make_interval(secs => $3), now(), $4)`,
			asset.Hostname, state, secs, planned); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	add("done", 60, 2)
	add("done", 120, 4)
	add("done", 600, 10)
	// A failed run stopped early or late: it says nothing about how long the work takes.
	add("failed", 36000, 1)

	v := e.view(t, asset)
	got, ok := v.Typical["apt_sources_fix"]
	if !ok {
		t.Fatalf("typical = %+v: no apt_sources_fix", v.Typical)
	}
	if got.Runs < 3 {
		t.Fatalf("runs = %d, want at least the three done", got.Runs)
	}
	if got.Runs == 3 {
		// The middle run, not the mean the 600 s one drags up, and not the failed one.
		if got.Ms < 119000 || got.Ms > 121000 {
			t.Errorf("ms = %d, want about 120000", got.Ms)
		}
		if got.PerPackageMs < 29000 || got.PerPackageMs > 61000 {
			t.Errorf("perPackageMs = %d, want 30000 to 60000", got.PerPackageMs)
		}
	}
}
