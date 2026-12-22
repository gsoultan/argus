//go:build !windows

package agent

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"testing"

	"github.com/gsoultan/caduceus"
	"github.com/gsoultan/caduceus/wire"

	"github.com/gsoultan/argus/internal/tunnel"
)

// Keeping slots is recorded before the helper runs it, and Postgres is
// restarted only when the person asked and the setting waits for a restart;
// asked again once it no longer waits, nothing is restarted.
func TestConnectionsReserveRestartsOnlyWhenWaiting(t *testing.T) {
	pending := true
	var steps []string
	var restarted []string
	s, st := pgNetSession(t, nil, nil, &restarted)
	s.admin = func(_ context.Context, req PGAdminRequest) PGAdminResult {
		steps = append(steps, req.Admin.Kind)
		out := tunnel.PGConns{PGConnCount: tunnel.PGConnCount{VersionNum: 160004, Max: 100, SuperuserReserved: 3, InUse: 97},
			ReservedNext: 3, PendingRestart: pending, PID: 1}
		b, _ := json.Marshal(out)
		return PGAdminResult{OK: true, Data: b}
	}
	s.cfg.Restart = func(_ context.Context, unit string) error {
		restarted = append(restarted, unit)
		pending = false
		return nil
	}
	oldSvc := serviceOf
	serviceOf = func(int, ...string) string { return "postgresql@16-main.service" }
	t.Cleanup(func() { serviceOf = oldSvc })

	op := tunnel.PGAdminOp{Kind: tunnel.AdminConnsReserve, Conns: &tunnel.PGConnsSpec{Reserve: 3}, Restart: true}
	if err := s.connections(t.Context(), tunnel.PGRequest{ID: 1, Op: "admin", Admin: &op}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(steps, ",") != "connections.reserve,connections" || len(restarted) != 1 {
		t.Fatalf("steps %v restarted %v", steps, restarted)
	}
	ans, recs := answers(t, st)
	var out tunnel.PGConns
	_ = json.Unmarshal(ans[0].Admin, &out)
	if !out.Restarted || out.PendingRestart || !strings.Contains(out.SQL, "RESTART POSTGRES") {
		t.Fatalf("answer: %+v", out)
	}
	if len(recs) != 2 || recs[0].Kind != "admin" || !strings.Contains(recs[0].SQL, "GRANT pg_use_reserved_connections") || recs[1].Kind != "done" {
		t.Fatalf("records: %+v", recs)
	}

	steps, restarted = nil, nil
	if err := s.connections(t.Context(), tunnel.PGRequest{ID: 2, Op: "admin", Admin: &op}); err != nil {
		t.Fatal(err)
	}
	if len(restarted) != 0 {
		t.Fatalf("restarted a Postgres that had nothing waiting: %v", restarted)
	}
}

// Reading is not recorded; a database the agent does not reach directly on
// its own server is refused before the helper is asked.
func TestConnectionsReadAndOnlyLocal(t *testing.T) {
	var restarted []string
	s, st := pgNetSession(t, nil, nil, &restarted)
	asked := 0
	s.admin = func(context.Context, PGAdminRequest) PGAdminResult {
		asked++
		b, _ := json.Marshal(tunnel.PGConns{Backends: []tunnel.PGBackend{{Key: "5@1", PID: 5, Role: "app"}}})
		return PGAdminResult{OK: true, Data: b}
	}
	if err := s.connections(t.Context(), tunnel.PGRequest{ID: 1, Op: "admin", Admin: &tunnel.PGAdminOp{Kind: tunnel.AdminConns}}); err != nil {
		t.Fatal(err)
	}
	ans, recs := answers(t, st)
	if len(ans) != 1 || ans[0].Type != "admin" || len(recs) != 0 || asked != 1 {
		t.Fatalf("answers %+v records %+v", ans, recs)
	}

	s, st = pgNetSession(t, nil, nil, &restarted)
	s.db.Host = "10.0.0.5"
	s.admin = func(context.Context, PGAdminRequest) PGAdminResult {
		t.Fatal("the helper was asked")
		return PGAdminResult{}
	}
	op := tunnel.PGAdminOp{Kind: tunnel.AdminConnsEnd, Conns: &tunnel.PGConnsSpec{Keys: []string{"5@1"}}}
	if err := s.connections(t.Context(), tunnel.PGRequest{ID: 1, Op: "admin", Admin: &op}); err != nil {
		t.Fatal(err)
	}
	ans, recs = answers(t, st)
	if len(ans) != 1 || ans[0].Type != "error" || len(recs) != 0 {
		t.Fatalf("answers %+v records %+v", ans, recs)
	}
}

// A refusal for want of a slot used to read "the server's pg_hba.conf must
// let it in", which sent people to edit pg_hba.conf on a server whose only
// problem was that it was full. It now says what happened and what gets
// them in.
func TestFullIsNotBlamedOnPgHBA(t *testing.T) {
	err := error(&errPGFull{role: "ana_sari", err: &wire.Error{Code: "53300", Message: "remaining connection slots are reserved"}})
	if strings.Contains(err.Error(), "pg_hba") || !strings.Contains(err.Error(), "SQLSTATE 53300") || !strings.Contains(err.Error(), "DBA") {
		t.Fatal(err)
	}
	if !pgFull(fmt.Errorf("dial: %w", &wire.Error{Code: "53300"})) || pgFull(&wire.Error{Code: "28P01"}) || pgFull(errors.New("53300")) {
		t.Fatal("pgFull reads the code, and only the code")
	}
	for _, tc := range []struct {
		req tunnel.PGRequest
		ok  bool
	}{
		{tunnel.PGRequest{Op: "admin", Admin: &tunnel.PGAdminOp{Kind: tunnel.AdminConns}}, true},
		{tunnel.PGRequest{Op: "admin", Admin: &tunnel.PGAdminOp{Kind: tunnel.AdminConnsEnd}}, true},
		{tunnel.PGRequest{Op: "admin", Admin: &tunnel.PGAdminOp{Kind: tunnel.AdminSettingsSet}}, false},
		{tunnel.PGRequest{Op: "run", SQL: "SELECT 1"}, false},
		{tunnel.PGRequest{Op: "schema"}, false},
		{tunnel.PGRequest{Op: "admin"}, false},
	} {
		if pgFullAllows(tc.req) != tc.ok {
			t.Errorf("%+v: allowed %v", tc.req, !tc.ok)
		}
	}
}

/*
The whole of it against a real Postgres 16 (ARGUS_TEST_PG_SUPER_DSN): fill
the ordinary slots, see a write-level session refused with the new words,
see a DBA session open anyway for Connections only, end the connections
that filled it, and keep slots for argus_people.
*/
func TestConnectionsOnAFullPostgres(t *testing.T) {
	dsn, _, _, _ := pgTest(t)
	ctx := context.Background()
	superExec(t, dsn, "DROP ROLE IF EXISTS argus_filler", "CREATE ROLE argus_filler LOGIN")
	t.Cleanup(func() {
		superExec(t, dsn, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = 'argus_filler'",
			"ALTER SYSTEM RESET reserved_connections", "SELECT pg_reload_conf()")
	})
	// A session first, so the roles exist, as on a server Argus has opened before.
	openPG(t, tunnel.LevelDBA, nil).close()

	u, _ := url.Parse(dsn)
	u.User = url.User("argus_filler")
	var held []*caduceus.Conn
	t.Cleanup(func() {
		for _, c := range held {
			_ = c.Close(ctx)
		}
	})
	for range 1000 {
		c, err := pgConnect(ctx, u.String())
		if pgFull(err) {
			break
		}
		if err != nil {
			t.Fatalf("filling: %v", err)
		}
		held = append(held, c)
	}
	if len(held) == 0 || len(held) == 1000 {
		t.Fatalf("held %d connections", len(held))
	}

	// Below DBA: refused, in words about slots.
	refused := openPGRefused(t, tunnel.LevelWrite)
	if !strings.Contains(refused, "no connections left") || strings.Contains(refused, "pg_hba") {
		t.Fatalf("refusal: %s", refused)
	}

	h := openPG(t, tunnel.LevelDBA, nil)
	if !h.ready.Full {
		t.Fatalf("ready: %+v", h.ready)
	}
	if _, _, a := h.run(1, "SELECT 1", 10); a.Type != "error" || a.Code != tunnel.PGFullCode {
		t.Fatalf("a statement on a full session: %+v", a)
	}
	_, _, a := h.do(tunnel.PGRequest{ID: 2, Op: "admin", Admin: &tunnel.PGAdminOp{Kind: tunnel.AdminConns}})
	var now tunnel.PGConns
	if err := json.Unmarshal(a.Admin, &now); err != nil || a.Type != "admin" {
		t.Fatalf("%+v %v", a, err)
	}
	var keys []string
	for _, b := range now.Backends {
		if b.Role == "argus_filler" {
			keys = append(keys, b.Key)
		}
	}
	if len(keys) != len(held) || !now.NearlyFull() {
		t.Fatalf("listed %d of %d fillers; %+v", len(keys), len(held), now.PGConnCount)
	}
	_, _, a = h.do(tunnel.PGRequest{ID: 3, Op: "admin", Admin: &tunnel.PGAdminOp{Kind: tunnel.AdminConnsEnd,
		Conns: &tunnel.PGConnsSpec{Keys: keys[:5]}}})
	var after tunnel.PGConns
	_ = json.Unmarshal(a.Admin, &after)
	if a.Type != "admin" || after.Ended != 5 {
		t.Fatalf("end: %+v %+v", a, after)
	}
	if n := len(h.rec); n < 2 || h.rec[n-2].Kind != "admin" || !strings.HasPrefix(h.rec[n-2].SQL, "END CONNECTIONS") || h.rec[n-1].Kind != "done" {
		t.Fatalf("records: %+v", h.rec)
	}
	// A key whose pid now belongs to nobody, or to another start, ends nothing.
	_, _, a = h.do(tunnel.PGRequest{ID: 4, Op: "admin", Admin: &tunnel.PGAdminOp{Kind: tunnel.AdminConnsEnd,
		Conns: &tunnel.PGConnsSpec{Keys: []string{keys[0], strings.Split(keys[6], "@")[0] + "@1"}}}})
	after = tunnel.PGConns{}
	_ = json.Unmarshal(a.Admin, &after)
	if after.Ended != 0 {
		t.Fatalf("ended %d stale connections", after.Ended)
	}

	_, _, a = h.do(tunnel.PGRequest{ID: 5, Op: "admin", Admin: &tunnel.PGAdminOp{Kind: tunnel.AdminConnsReserve,
		Conns: &tunnel.PGConnsSpec{Reserve: 3}}})
	after = tunnel.PGConns{}
	_ = json.Unmarshal(a.Admin, &after)
	if a.Type != "admin" || after.ReservedNext != 3 || !after.PendingRestart || !after.ArgusReserved {
		t.Fatalf("reserve: %+v %+v", a, after)
	}
	_, _, a = h.do(tunnel.PGRequest{ID: 6, Op: "admin", Admin: &tunnel.PGAdminOp{Kind: tunnel.AdminConnsReserve,
		Conns: &tunnel.PGConnsSpec{Reserve: 20}}})
	if a.Type != "error" || !strings.Contains(a.Error, "would leave applications") {
		t.Fatalf("keeping 20 of a small server: %+v", a)
	}
	h.close()
}

// openPGRefused opens a session the agent is expected to refuse, and
// returns why.
func openPGRefused(t *testing.T, level string) string {
	t.Helper()
	dsn, host, port, dbname := pgTest(t)
	key, _ := tunnel.GrantKeyFromSecret(strings.Repeat("s", 32))
	svc := Postgres(PostgresConfig{Verifier: &tunnel.GrantVerifier{Host: "db-01"}, RecordDir: t.TempDir(),
		Admin: DSNAdmin(func(string) string { return dsn })})
	g := tunnel.NewGrant("ana.sari@corp.example", "db-01", "ana_sari", "")
	g.Service = tunnel.PostgresService
	g.DB = &tunnel.GrantDB{ID: "db1", Name: dbname, Host: host, Port: port, Level: level}
	tok, err := tunnel.SignGrant(key, g)
	if err != nil {
		t.Fatal(err)
	}
	a, b := net.Pipe()
	defer b.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer a.Close()
		svc(t.Context(), &Call{Header: tunnel.Header{Service: tunnel.PostgresService, Grant: tok},
			Stream: pipeStream{a}, GrantKey: key.Public().(ed25519.PublicKey)})
	}()
	var ans tunnel.Answer
	if err := tunnel.ReadJSON(b, &ans); err != nil {
		t.Fatal(err)
	}
	if ans.OK {
		t.Fatal("the session opened")
	}
	<-done
	return ans.Error
}

// Once Postgres has restarted with slots kept for argus_people, a full
// server still lets a write-level session in on them, with its own
// connection: the point of keeping them. Needs a server already started
// with reserved_connections above 0 and argus_people granted
// pg_use_reserved_connections, which a test cannot restart into.
func TestReservedSlotsLetArgusIn(t *testing.T) {
	dsn, _, _, _ := pgTest(t)
	ctx := context.Background()
	conn, err := pgConnect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	c, err := pgConnCount(ctx, conn)
	_ = conn.Close(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !c.ArgusKept() {
		t.Skip("the server keeps no slots for argus_people; start it with reserved_connections set and the grant made")
	}
	superExec(t, dsn, "DROP ROLE IF EXISTS argus_filler", "CREATE ROLE argus_filler LOGIN")
	u, _ := url.Parse(dsn)
	u.User = url.User("argus_filler")
	var held []*caduceus.Conn
	t.Cleanup(func() {
		for _, c := range held {
			_ = c.Close(ctx)
		}
	})
	for range 1000 {
		c, err := pgConnect(ctx, u.String())
		if pgFull(err) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	h := openPG(t, tunnel.LevelWrite, nil)
	if h.ready.Full {
		t.Fatal("opened for Connections only, though slots are kept")
	}
	if _, _, a := h.run(1, "SELECT 1", 10); a.Type != "done" {
		t.Fatalf("%+v", a)
	}
	h.close()
}
