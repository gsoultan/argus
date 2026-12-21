package control

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// Setting up pg_stat_statements changes shared_preload_libraries and may
// restart Postgres, so on production it waits for approval of its own text,
// and an approval without the restart does not cover one with it. An
// extension that needs no preloading is refused rather than offered for
// approval: nothing else is ever written into that setting.
func TestPostgresExtensionSetupWaits(t *testing.T) {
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
	if no := gate(tunnel.PGAdminOp{Kind: tunnel.AdminExtensionSetup, Name: "pgcrypto"}, ""); no == nil || no.Code == tunnel.GuardNeedsApproval {
		t.Fatalf("pgcrypto was not refused outright: %+v", no)
	}
	if no := gate(tunnel.PGAdminOp{Kind: tunnel.AdminExtensionSetup, Name: "pg_stat_statements", Preview: true}, ""); no != nil {
		t.Fatalf("a preview waited: %+v", no)
	}
	quiet := tunnel.PGAdminOp{Kind: tunnel.AdminExtensionSetup, Name: "pg_stat_statements"}
	loud := quiet
	loud.Restart = true
	no := gate(loud, "")
	if no == nil || no.Code != tunnel.GuardNeedsApproval || !strings.Contains(no.Approve, "RESTART POSTGRES") {
		t.Fatalf("a production setup with a restart did not wait for its own text: %+v", no)
	}
	quietText, _ := tunnel.PGExtensionSetupText(&quiet)
	body, _ := json.Marshal(map[string]any{"items": []map[string]any{{"sql": quietText}},
		"justification": "see which queries are heavy"})
	w := do(t, h, http.MethodPost, "/api/v1/databases/"+db.ID+"/statements", "ana", string(body))
	if w.Code != http.StatusCreated {
		t.Fatalf("ask: %d %s", w.Code, w.Body)
	}
	var ask StatementAsk
	_ = json.Unmarshal(w.Body.Bytes(), &ask)
	if _, err := s.DecideRequest(ctx, ask.RequestID, "approved", "", admin, false); err != nil {
		t.Fatal(err)
	}
	if no := gate(loud, ask.RequestID); no == nil {
		t.Fatal("a restart ran under an approval that did not include one")
	}
	if no := gate(quiet, ask.RequestID); no != nil {
		t.Fatalf("the approved setup was stopped: %+v", no)
	}
}
