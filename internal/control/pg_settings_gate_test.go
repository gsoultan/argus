package control

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// A server settings change runs as the postgres account, so on production it
// waits for approval of its own statements, runs once under it, and never
// under an approval for other values. A setting Argus does not change (one
// that runs a program) is refused outright rather than offered for approval.
func TestPostgresSettingsChangeWaits(t *testing.T) {
	a, s, h, db, admin := dbFixture(t)
	ctx := context.Background()
	ana, _ := newAccount(t, s, "operator")
	a.UserTokens["ana"] = ana
	if w := do(t, h, http.MethodPut, "/api/v1/databases/"+db.ID+"/assignments", "admin-token",
		fmt.Sprintf(`{"userEmail":%q,"level":"dba"}`, ana)); w.Code >= 300 {
		t.Fatalf("assign: %d %s", w.Code, w.Body)
	}
	gate := func(op tunnel.PGAdminOp, approval string) *tunnel.PGAnswer {
		return a.statementGate(ctx, ana, db, tunnel.LevelDBA, &tunnel.PGRequest{ID: 1, Op: "admin", Admin: &op, Approval: approval})
	}
	bad := tunnel.PGAdminOp{Kind: tunnel.AdminSettingsSet, Settings: []tunnel.PGSettingChange{{Name: "archive_command", Value: "true"}}}
	if no := gate(bad, ""); no == nil || no.Code == tunnel.GuardNeedsApproval {
		t.Fatalf("archive_command was not refused outright: %+v", no)
	}
	set := tunnel.PGAdminOp{Kind: tunnel.AdminSettingsSet, Settings: []tunnel.PGSettingChange{{Name: "track_io_timing", Value: "on"}}}
	no := gate(set, "")
	if no == nil || no.Code != tunnel.GuardNeedsApproval ||
		no.Approve != "ALTER SYSTEM SET track_io_timing = 'on';\nSELECT pg_reload_conf()" {
		t.Fatalf("a production settings change did not wait for its own text: %+v", no)
	}
	body, _ := json.Marshal(map[string]any{"items": []map[string]any{{"sql": no.Approve}},
		"justification": "see how much time queries wait on the disk"})
	w := do(t, h, http.MethodPost, "/api/v1/databases/"+db.ID+"/statements", "ana", string(body))
	if w.Code != http.StatusCreated {
		t.Fatalf("ask: %d %s", w.Code, w.Body)
	}
	var ask StatementAsk
	_ = json.Unmarshal(w.Body.Bytes(), &ask)
	if no := gate(set, ask.RequestID); no == nil {
		t.Fatal("ran before anyone approved it")
	}
	if _, err := s.DecideRequest(ctx, ask.RequestID, "approved", "", admin, false); err != nil {
		t.Fatal(err)
	}
	other := tunnel.PGAdminOp{Kind: tunnel.AdminSettingsSet, Settings: []tunnel.PGSettingChange{{Name: "track_io_timing", Value: "off"}}}
	if no := gate(other, ask.RequestID); no == nil {
		t.Fatal("another value was set under this approval")
	}
	if no := gate(set, ask.RequestID); no != nil {
		t.Fatalf("the approved change was stopped: %+v", no)
	}
	if no := gate(set, ask.RequestID); no == nil {
		t.Fatal("an approval was used twice")
	}

	if w := do(t, h, http.MethodPatch, "/api/v1/databases/"+db.ID, "admin-token", `{"label":"staging","policy":{}}`); w.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", w.Code, w.Body)
	}
	db.Label = "staging"
	if no := gate(set, ""); no != nil {
		t.Fatalf("a staging change waited: %+v", no)
	}
}
