package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// The helper is asked to add the library, Postgres is restarted only when
// the person asked and the library is not loaded yet, and the extension is
// installed after the restart, not before: timescaledb and pg_cron refuse
// CREATE EXTENSION until their library is loaded.
func TestExtensionSetupOrder(t *testing.T) {
	var steps []string
	loaded := false
	admin := func(_ context.Context, req PGAdminRequest) PGAdminResult {
		op := req.Admin
		switch {
		case op.Kind == tunnel.AdminExtensionSetup && op.Preview:
			steps = append(steps, "read")
		case op.Kind == tunnel.AdminExtensionSetup:
			steps = append(steps, "preload")
		case op.Kind == tunnel.AdminExtensionCreate:
			steps = append(steps, "create")
			return PGAdminResult{OK: true}
		}
		b, _ := json.Marshal(PGPreload{Library: "pg_stat_statements", Listed: true, Loaded: loaded, PID: 1})
		return PGAdminResult{OK: true, Data: b}
	}
	var restarted []string
	s, st := pgNetSession(t, nil, nil, &restarted)
	s.admin = admin
	s.cfg.Restart = func(context.Context, string) error {
		restarted = append(restarted, "x")
		loaded = true
		steps = append(steps, "restart")
		return nil
	}
	oldSvc := serviceOf
	serviceOf = func(int, ...string) string { return "postgresql@16-main.service" }
	t.Cleanup(func() { serviceOf = oldSvc })

	op := tunnel.PGAdminOp{Kind: tunnel.AdminExtensionSetup, Name: "pg_stat_statements", Restart: true}
	if err := s.extensionSetup(t.Context(), tunnel.PGRequest{ID: 1, Op: "admin", Admin: &op}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(steps, ","); got != "preload,restart,read,create" {
		t.Fatalf("steps: %s", got)
	}
	ans, recs := answers(t, st)
	var out PGExtensionSetup
	_ = json.Unmarshal(ans[0].Admin, &out)
	if !out.Restarted || !out.Installed || !out.Preload.Loaded {
		t.Fatalf("answer: %+v", out)
	}
	if len(recs) != 2 || recs[0].Kind != "admin" || recs[1].Kind != "done" {
		t.Fatalf("records: %+v", recs)
	}

	// Loaded already: no restart, whatever was asked.
	steps, restarted = nil, nil
	if err := s.extensionSetup(t.Context(), tunnel.PGRequest{ID: 2, Op: "admin", Admin: &op}); err != nil {
		t.Fatal(err)
	}
	if len(restarted) != 0 || strings.Join(steps, ",") != "preload,create" {
		t.Fatalf("restarted a Postgres that had the library: %v %v", restarted, steps)
	}
}

// A database the agent reaches over the network, or through a pooler, is
// not one it can restart: refused before anything is recorded or changed.
func TestExtensionSetupOnlyLocal(t *testing.T) {
	var restarted []string
	s, st := pgNetSession(t, nil, nil, &restarted)
	s.db.Host = "10.0.0.5"
	s.admin = func(context.Context, PGAdminRequest) PGAdminResult {
		t.Fatal("the helper was asked")
		return PGAdminResult{}
	}
	op := tunnel.PGAdminOp{Kind: tunnel.AdminExtensionSetup, Name: "pg_stat_statements", Restart: true}
	if err := s.extensionSetup(t.Context(), tunnel.PGRequest{ID: 1, Op: "admin", Admin: &op}); err != nil {
		t.Fatal(err)
	}
	ans, recs := answers(t, st)
	if len(ans) != 1 || ans[0].Type != "error" || len(recs) != 0 {
		t.Fatalf("answers %+v records %+v", ans, recs)
	}
}
