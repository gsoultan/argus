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

// A pg_hba.conf change waits for approval of the rules as the file will hold
// them: on production always, even where its other changes no longer wait;
// elsewhere where changes wait, and on every database when a rule lets
// machines off the server in with no password. Each one that runs is in the
// audit log.
func TestPostgresHBAChangeWaits(t *testing.T) {
	a, s, h, db, admin := dbFixture(t)
	ctx := context.Background()
	ana, _ := newAccount(t, s, "operator")
	a.UserTokens["ana"] = ana
	if w := do(t, h, http.MethodPut, "/api/v1/databases/"+db.ID+"/assignments", "admin-token",
		fmt.Sprintf(`{"userEmail":%q,"level":"dba"}`, ana)); w.Code >= 300 {
		t.Fatalf("assign: %d %s", w.Code, w.Body)
	}
	base := strings.Repeat("d", 64)
	change := func(rules ...string) tunnel.PGAdminOp {
		op := tunnel.PGAdminOp{Kind: tunnel.AdminHBASet, HBA: &tunnel.PGHBAChange{Base: base}}
		for _, r := range rules {
			op.HBA.Rules = append(op.HBA.Rules, tunnel.PGHBAItem{Text: r})
		}
		return op
	}
	gate := func(op tunnel.PGAdminOp, approval string) *tunnel.PGAnswer {
		return a.statementGate(ctx, ana, db, tunnel.LevelDBA, &tunnel.PGRequest{ID: 1, Op: "admin", Admin: &op, Approval: approval})
	}
	ask := func(text string) (string, int) {
		body, _ := json.Marshal(map[string]any{"items": []map[string]any{{"sql": text}}, "justification": "the reports server moves"})
		w := do(t, h, http.MethodPost, "/api/v1/databases/"+db.ID+"/statements", "ana", string(body))
		var got StatementAsk
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		return got.RequestID, w.Code
	}
	plain := change("local all postgres peer", "host all all 10.0.0.0/8 scram-sha-256")
	trust := change("local all postgres peer", "host all all 10.0.0.0/8 trust")

	// Production, whose other changes were set not to wait: this still does.
	if w := do(t, h, http.MethodPatch, "/api/v1/databases/"+db.ID, "admin-token", `{"policy":{"writeApproval":false}}`); w.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", w.Code, w.Body)
	}
	db.Label = "production"
	off := false
	db.Policy.WriteApproval = &off
	no := gate(plain, "")
	if no == nil || no.Code != tunnel.GuardNeedsApproval || !strings.Contains(no.Error, "production") ||
		no.Approve != tunnel.PGHBAText(plain) {
		t.Fatalf("production did not wait: %+v", no)
	}
	id, code := ask(no.Approve)
	if code != http.StatusCreated {
		t.Fatalf("asking on production: %d", code)
	}
	if _, err := s.DecideRequest(ctx, id, "approved", "", admin, false); err != nil {
		t.Fatal(err)
	}
	if no := gate(trust, id); no == nil {
		t.Fatal("other rules ran under the approval")
	}
	if no := gate(plain, id); no != nil {
		t.Fatalf("the approved change was stopped: %+v", no)
	}
	if no := gate(plain, id); no == nil {
		t.Fatal("an approval ran twice")
	}
	if !auditHas(t, s, "db.hba_change") {
		t.Fatal("the change is not in the audit log")
	}

	// Staging: an ordinary change runs; trust from elsewhere waits, and may
	// be asked for there.
	if w := do(t, h, http.MethodPatch, "/api/v1/databases/"+db.ID, "admin-token", `{"label":"staging","policy":{}}`); w.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", w.Code, w.Body)
	}
	db.Label, db.Policy.WriteApproval = "staging", nil
	if no := gate(plain, ""); no != nil {
		t.Fatalf("staging waited: %+v", no)
	}
	no = gate(trust, "")
	if no == nil || no.Code != tunnel.GuardNeedsApproval || !strings.Contains(no.Error, "no password") {
		t.Fatalf("trust did not wait: %+v", no)
	}
	if _, code := ask(no.Approve); code != http.StatusCreated {
		t.Fatalf("asking for trust on staging: %d", code)
	}
	if _, code := ask(tunnel.PGHBAText(plain)); code != http.StatusBadRequest {
		t.Fatalf("asking for an ordinary change on staging: %d", code)
	}
	// A bad rule is refused here, before anything reaches the agent.
	if no := gate(change("host all all 10.0.0.0/8"), ""); no == nil || no.Code == tunnel.GuardNeedsApproval {
		t.Fatalf("a bad rule: %+v", no)
	}
	// Not Postgres: refused.
	db.Engine = tunnel.EngineMySQL
	if no := gate(plain, ""); no == nil || !strings.Contains(no.Error, "Postgres") {
		t.Fatalf("MySQL: %+v", no)
	}
}
