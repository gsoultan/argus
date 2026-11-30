//go:build !windows

package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// A DBA's ALTER SYSTEM SET track_io_timing was refused with 42501: the DBA
// role is not a superuser. settings.set runs it as the postgres account and
// reloads, so the setting is in use at once; a setting that needs a restart
// says so; and when one is refused the ones before it are reloaded and named,
// not left waiting in postgresql.auto.conf for some later reload.
func TestSettingsSetOnServer(t *testing.T) {
	dsn, _, _, _ := pgTest(t)
	ctx := context.Background()
	conn, err := pgConnect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	show := func(name string) string {
		v, err := showText(ctx, conn, "SHOW "+name)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	run := func(ch ...tunnel.PGSettingChange) PGAdminResult {
		return pgAdminOp(ctx, conn, PGAdminRequest{Op: "admin", Admin: &tunnel.PGAdminOp{Kind: tunnel.AdminSettingsSet, Settings: ch}})
	}
	t.Cleanup(func() {
		_ = run(tunnel.PGSettingChange{Name: "track_io_timing", Reset: true}, tunnel.PGSettingChange{Name: "shared_buffers", Reset: true},
			tunnel.PGSettingChange{Name: "work_mem", Reset: true})
	})

	r := run(tunnel.PGSettingChange{Name: "track_io_timing", Value: "on"}, tunnel.PGSettingChange{Name: "shared_buffers", Value: "256MB"})
	if !r.OK {
		t.Fatalf("refused: %+v", r)
	}
	var done PGSettingsDone
	if err := json.Unmarshal(r.Data, &done); err != nil {
		t.Fatal(err)
	}
	if show("track_io_timing") != "on" {
		t.Error("track_io_timing is not on after the reload")
	}
	if strings.Join(done.Restart, ",") != "shared_buffers" {
		t.Errorf("restart = %v, want shared_buffers", done.Restart)
	}

	r = run(tunnel.PGSettingChange{Name: "work_mem", Value: "12MB"}, tunnel.PGSettingChange{Name: "random_page_cost", Value: "lots"})
	if r.OK || !strings.Contains(r.Error, "random_page_cost was refused; work_mem before it was changed and reloaded") {
		t.Fatalf("a refused value: %+v", r)
	}
	// The reload is a signal, which this session takes in a moment.
	for i := 0; i < 20 && show("work_mem") != "12MB"; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if show("work_mem") != "12MB" {
		t.Error("work_mem, set before the refusal, was not reloaded")
	}
}
