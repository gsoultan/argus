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

// Ending connections and keeping slots for Argus wait for approval of their
// own text on production, and an approval of one set of connections does
// not end another; an approval without the restart does not cover one with
// it. Reading the connections never waits: on a full server that reading is
// the first thing a DBA needs.
func TestPostgresConnectionsWait(t *testing.T) {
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
	if no := gate(tunnel.PGAdminOp{Kind: tunnel.AdminConns}, ""); no != nil {
		t.Fatalf("reading the connections waited: %+v", no)
	}
	if no := gate(tunnel.PGAdminOp{Kind: tunnel.AdminConnsReserve, Conns: &tunnel.PGConnsSpec{Reserve: 3}, Preview: true}, ""); no != nil {
		t.Fatalf("a preview waited: %+v", no)
	}
	if no := gate(tunnel.PGAdminOp{Kind: tunnel.AdminConnsEnd, Conns: &tunnel.PGConnsSpec{Keys: []string{"1; DROP TABLE x"}}}, ""); no == nil || no.Code == tunnel.GuardNeedsApproval {
		t.Fatalf("a bad key was offered for approval: %+v", no)
	}

	end := tunnel.PGAdminOp{Kind: tunnel.AdminConnsEnd, Conns: &tunnel.PGConnsSpec{Keys: []string{"4242@1700000000000000"}}}
	other := tunnel.PGAdminOp{Kind: tunnel.AdminConnsEnd, Conns: &tunnel.PGConnsSpec{Keys: []string{"4343@1700000000000000"}}}
	no := gate(end, "")
	if no == nil || no.Code != tunnel.GuardNeedsApproval || !strings.Contains(no.Approve, "4242@") {
		t.Fatalf("ending a connection on production did not wait for its own text: %+v", no)
	}
	quiet := tunnel.PGAdminOp{Kind: tunnel.AdminConnsReserve, Conns: &tunnel.PGConnsSpec{Reserve: 3}}
	loud := quiet
	loud.Restart = true
	if no := gate(loud, ""); no == nil || !strings.Contains(no.Approve, "RESTART POSTGRES") ||
		!strings.Contains(no.Approve, "GRANT pg_use_reserved_connections TO argus_people") {
		t.Fatalf("keeping slots with a restart did not wait for its own text: %+v", no)
	}

	approve := func(op tunnel.PGAdminOp) string {
		text, _ := tunnel.PGConnsText(&op)
		body, _ := json.Marshal(map[string]any{"items": []map[string]any{{"sql": text}},
			"justification": "the server is full and nobody can get in"})
		w := do(t, h, http.MethodPost, "/api/v1/databases/"+db.ID+"/statements", "ana", string(body))
		if w.Code != http.StatusCreated {
			t.Fatalf("ask: %d %s", w.Code, w.Body)
		}
		var ask StatementAsk
		_ = json.Unmarshal(w.Body.Bytes(), &ask)
		if _, err := s.DecideRequest(ctx, ask.RequestID, "approved", "", admin, false); err != nil {
			t.Fatal(err)
		}
		return ask.RequestID
	}
	id := approve(end)
	if no := gate(other, id); no == nil {
		t.Fatal("an approval to end one connection ended another")
	}
	if no := gate(end, id); no != nil {
		t.Fatalf("the approved end was stopped: %+v", no)
	}
	id = approve(quiet)
	if no := gate(loud, id); no == nil {
		t.Fatal("a restart ran under an approval that did not include one")
	}
	if no := gate(quiet, id); no != nil {
		t.Fatalf("the approved reserve was stopped: %+v", no)
	}
}
