package control

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// An index change on production is proposed by a DBA, waits for someone
// else, and only then runs, as Argus. The record of how it ended names
// both people, so a reconstruction needs no other row. A drop waits
// everywhere, staging included; an older agent's refusal says to update it.
func TestMaintIndexChangesWaitForApprovalAndNameBothPeople(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	pub, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	f := &maintAgent{t: t, pub: pub}
	a.openAgent = f.open
	approver, _ := newAccount(t, s, "approver")
	a.UserTokens["approver-token"] = approver
	asset, _ := enrolledAsset(t, s, h)
	if _, err := s.pool.Exec(ctx, `UPDATE agent_credentials SET tunnel_seen_at = now() WHERE lower(hostname) = lower($1)`, asset.Hostname); err != nil {
		t.Fatal(err)
	}
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: "postgres", Host: "/var/run/postgresql",
		Port: 5432, Name: "shop", Label: "production"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/databases/" + db.ID + "/maintenance"
	run := func(body string, want int) MaintRun {
		t.Helper()
		w := do(t, h, http.MethodPost, base+"/runs", "admin-token", body)
		if w.Code != want {
			t.Fatalf("run %s: %d %s, want %d", body, w.Code, w.Body, want)
		}
		var r MaintRun
		_ = json.Unmarshal(w.Body.Bytes(), &r)
		return r
	}
	wait := func(id string, states ...string) MaintRun {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			r, err := s.MaintRun(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			for _, st := range states {
				if r.State == st {
					return r
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("run %s stayed %s (%s), want %v", id, r.State, r.Error, states)
			}
		}
	}
	decide := func(id string) {
		t.Helper()
		if w := do(t, h, http.MethodPost, "/api/v1/requests/"+id+"/decision", "approver-token", `{"decision":"approved"}`); w.Code != http.StatusOK {
			t.Fatalf("decide: %d %s", w.Code, w.Body)
		}
	}

	// What the console cannot express is refused here too: no WHERE, no
	// expression, nothing typed reaches the statement.
	run(`{"kind":"pg.create_index","target":{"schema":"public","table":"orders","index":"i"},"options":{"columns":"[{\"name\":\"a\"}]","where":"true"}}`, http.StatusBadRequest)

	opts, _ := json.Marshal(tunnel.MaintIndexOptions(tunnel.MaintIndexSpec{Columns: []tunnel.MaintIndexColumn{{Name: "customer_id"}}}))
	cr := run(`{"kind":"pg.create_index","target":{"schema":"public","table":"orders","index":"orders_customer_id_idx"},"options":`+string(opts)+`,"reason":"slow order lookups"}`, http.StatusAccepted)
	if cr.State != "waiting" || cr.RequestID == nil {
		t.Fatalf("a production index build did not wait: %+v", cr)
	}
	if len(f.seen()) != 0 {
		t.Fatalf("something ran before it was approved: %v", f.seen())
	}
	decide(*cr.RequestID)
	done := wait(cr.ID, "done", "failed")
	want := "CREATE INDEX CONCURRENTLY orders_customer_id_idx ON public.orders USING btree (customer_id)"
	if done.State != "done" || done.Statement != want || done.DecidedBy == nil || *done.DecidedBy != approver {
		t.Fatalf("approved build: %+v", done)
	}
	if ran := f.seen(); len(ran) != 1 || ran[0] != want {
		t.Fatalf("the agent ran %v; want exactly the approved statement", ran)
	}

	// The audit chain: asked by the DBA, approved by someone else, and an
	// ending that names both.
	events, err := s.AuditEvents(ctx, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	var asked, approved, ended bool
	for _, ev := range events {
		switch {
		case ev.Action == "db.maint_requested" && ev.ActorEmail == admin && strings.Contains(ev.Detail, want):
			asked = true
		case ev.Action == "db.maint_approved" && ev.ActorEmail == approver && strings.Contains(ev.Detail, "asked by "+admin):
			approved = true
		case ev.Action == "db.maint_done" && strings.Contains(ev.Detail, want) &&
			strings.Contains(ev.Detail, "Asked by "+admin+", approved by "+approver+"."):
			ended = true
		}
	}
	if !asked || !approved || !ended {
		t.Fatalf("audit: asked %v, approved %v, ended naming both %v", asked, approved, ended)
	}

	// A drop waits even on staging.
	if _, err := s.pool.Exec(ctx, `UPDATE databases SET label = 'staging' WHERE id::text = $1`, db.ID); err != nil {
		t.Fatal(err)
	}
	dr := run(`{"kind":"pg.drop_index","target":{"schema":"public","index":"orders_old_idx"}}`, http.StatusAccepted)
	if dr.State != "waiting" || dr.Weight != tunnel.MaintDrops {
		t.Fatalf("a staging drop did not wait: %+v", dr)
	}

	// An agent from before these kinds refuses the job; the run says to
	// update it rather than repeating the agent's words alone.
	f.mu.Lock()
	f.fail = `unknown maintenance kind "pg.drop_index"`
	f.mu.Unlock()
	decide(*dr.RequestID)
	failed := wait(dr.ID, "failed")
	if !strings.Contains(failed.Error, "older than this control plane") {
		t.Fatalf("an old agent's refusal: %q", failed.Error)
	}
}
