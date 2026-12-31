package control

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"slices"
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
	// ending that names both. The run reads done before its audit entry is
	// written, so the ending is waited for rather than read once: reading it
	// once failed on CI when the entry landed a moment later.
	var asked, approved, ended bool
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		events, err := s.AuditEvents(ctx, 50, 0)
		if err != nil {
			t.Fatal(err)
		}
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
		if asked && approved && ended {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("audit: asked %v, approved %v, ended naming both %v", asked, approved, ended)
		}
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

// A statement only an owner may run is proposed as typed. The control
// plane reads whose it is from the statement itself, whatever target the
// request names, waits for approval where changes do, and records who it
// ran as beside who asked and who approved.
func TestMaintAsOwnerReadsItsTargetFromTheStatement(t *testing.T) {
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
	base := "/api/v1/databases/" + db.ID + "/maintenance/runs"

	for _, bad := range []string{
		`{"kind":"pg.as_owner","options":{"sql":"ALTER TABLE orders ADD note text; DROP TABLE orders"}}`,
		`{"kind":"pg.as_owner","options":{"sql":"UPDATE orders SET total = 0"}}`,
		`{"kind":"pg.as_owner","options":{"sql":"ALTER TABLE orders ADD note text","extra":"1"}}`,
	} {
		if w := do(t, h, http.MethodPost, base, "admin-token", bad); w.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s, want refused", bad, w.Code, w.Body)
		}
	}

	// A check reads back what would run, as whose owner, and that it
	// would wait, and makes nothing.
	cw := do(t, h, http.MethodPost, base, "admin-token", `{"kind":"pg.as_owner","check":true,"options":{"sql":"GRANT USAGE ON SCHEMA shop TO reporting"}}`)
	var check struct {
		Statement string             `json:"statement"`
		Target    tunnel.MaintTarget `json:"target"`
		Waits     bool               `json:"waits"`
	}
	_ = json.Unmarshal(cw.Body.Bytes(), &check)
	if cw.Code != http.StatusOK || check.Target != (tunnel.MaintTarget{Object: tunnel.OwnerOfSchema, Schema: "shop"}) || !check.Waits ||
		check.Statement != "GRANT USAGE ON SCHEMA shop TO reporting" {
		t.Fatalf("check: %d %s", cw.Code, cw.Body)
	}
	// A new table is made as the owner of its schema, whatever the request
	// names, and waits like the rest.
	nw := do(t, h, http.MethodPost, base, "admin-token",
		`{"kind":"pg.as_owner","check":true,"target":{"schema":"public"},"options":{"sql":"CREATE TABLE shop.invoices (id bigint PRIMARY KEY);"}}`)
	check.Target, check.Waits, check.Statement = tunnel.MaintTarget{}, false, ""
	_ = json.Unmarshal(nw.Body.Bytes(), &check)
	if nw.Code != http.StatusOK || check.Target != (tunnel.MaintTarget{Object: tunnel.OwnerOfSchema, Schema: "shop"}) || !check.Waits ||
		check.Statement != "CREATE TABLE shop.invoices (id bigint PRIMARY KEY)" {
		t.Fatalf("check of a new table: %d %s", nw.Code, nw.Body)
	}
	if runs, _ := s.MaintRuns(ctx, db.ID, nil, 10); len(runs) != 0 {
		t.Fatalf("a check made a run: %+v", runs)
	}

	// The request names a role to act as; the statement is on a table, and
	// the table's owner is who it runs as.
	body := `{"kind":"pg.as_owner","target":{"schema":"shop","object":"role","role":"postgres"},` +
		`"options":{"sql":"ALTER TABLE orders ADD COLUMN note text;"},"reason":"notes on orders"}`
	w := do(t, h, http.MethodPost, base, "admin-token", body)
	if w.Code != http.StatusAccepted {
		t.Fatalf("run: %d %s", w.Code, w.Body)
	}
	var run MaintRun
	_ = json.Unmarshal(w.Body.Bytes(), &run)
	wantTarget := tunnel.MaintTarget{Object: tunnel.OwnerOfRelation, Schema: "shop", Table: "orders"}
	if run.State != "waiting" || run.RequestID == nil || run.Target != wantTarget || run.Statement != "ALTER TABLE orders ADD COLUMN note text" {
		t.Fatalf("a production change as the owner: %+v", run)
	}
	req, _, err := s.Request(ctx, *run.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(req.Justification, "(run by Argus as the owner of shop.orders)") || !strings.Contains(req.Justification, "notes on orders") {
		t.Fatalf("the approver reads %q", req.Justification)
	}
	if len(f.seen()) != 0 {
		t.Fatalf("something ran before it was approved: %v", f.seen())
	}
	if w := do(t, h, http.MethodPost, "/api/v1/requests/"+*run.RequestID+"/decision", "approver-token", `{"decision":"approved"}`); w.Code != http.StatusOK {
		t.Fatalf("decide: %d %s", w.Code, w.Body)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		r, err := s.MaintRun(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if r.State == "done" {
			if r.RanAs != "shop_app" {
				t.Fatalf("the record of how it ended: %+v", r)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("run stayed %s (%s)", r.State, r.Error)
		}
	}
	// finishMaint records the run as done before it writes the audit entry,
	// so the entry can land a moment after the state this loop saw: wait for
	// it rather than reading once, which failed on a busy CI runner.
	want := "Ran as shop_app, the owner of shop.orders. Asked by " + admin + ", approved by " + approver + "."
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		events, err := s.AuditEvents(ctx, 50, 0)
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(events, func(ev AuditEvent) bool {
			return ev.Action == "db.maint_done" && strings.Contains(ev.Detail, want)
		}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the audit record of the run does not say who it ran as, who asked and who approved")
		}
	}
}

// Handing a table to another role is its own form: the approver reads
// Argus's own statement, with the schema written out, and that it runs on
// the admin account; the audit says whose it was and whose it is now.
func TestMaintHandOverSaysWhoItWentFromAndTo(t *testing.T) {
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
	// Reached through PgBouncer: the entry's pool port changes nothing here.
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: "postgres", Host: "/var/run/postgresql",
		Port: 5432, Name: "athena_db", Label: "production", PoolerHost: "127.0.0.1", PoolerPort: 6432}, admin)
	if err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/databases/" + db.ID + "/maintenance/runs"
	w := do(t, h, http.MethodPost, base, "admin-token",
		`{"kind":"pg.as_owner","target":{"schema":"shop"},"options":{"sql":"alter table orders owner to shop_owner"}}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("run: %d %s", w.Code, w.Body)
	}
	var run MaintRun
	_ = json.Unmarshal(w.Body.Bytes(), &run)
	if run.State != "waiting" || run.Statement != "ALTER TABLE shop.orders OWNER TO shop_owner" {
		t.Fatalf("a production hand-over: %+v", run)
	}
	req, _, err := s.Request(ctx, *run.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(req.Justification, "(run by Argus's admin account, handing shop.orders to shop_owner)") {
		t.Fatalf("the approver reads %q", req.Justification)
	}
	if len(f.seen()) != 0 {
		t.Fatalf("something ran before it was approved: %v", f.seen())
	}
	if w := do(t, h, http.MethodPost, "/api/v1/requests/"+*run.RequestID+"/decision", "approver-token", `{"decision":"approved"}`); w.Code != http.StatusOK {
		t.Fatalf("decide: %d %s", w.Code, w.Body)
	}
	want := "Handed shop.orders from shop_app to shop_owner, run by Argus as postgres. Asked by " + admin + ", approved by " + approver + "."
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		events, err := s.AuditEvents(ctx, 50, 0)
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(events, func(ev AuditEvent) bool {
			return ev.Action == "db.maint_done" && strings.Contains(ev.Detail, want)
		}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the audit record of the hand-over does not say %q", want)
		}
	}
}
