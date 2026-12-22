package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Server clocks.

	ARGUS_TEST_DATABASE_URL=postgres://argus:argus@localhost:5433/argus?sslmode=disable \
	  go test ./internal/control/ -run 'Clock'
*/

func ptrBool(b bool) *bool { return &b }

func ptrDur(d time.Duration) *time.Duration { return &d }

func TestJudgeClock(t *testing.T) {
	kept := tunnel.ClockBeat{NTP: ptrBool(true), Synced: ptrBool(true), Service: "chronyd", CanSync: true}
	ntpOff := tunnel.ClockBeat{NTP: ptrBool(false), Synced: ptrBool(false), CanSync: true}
	cases := []struct {
		name      string
		beat      tunnel.ClockBeat
		offset    *time.Duration
		vsControl bool
		state     string
		fix       bool
		words     string
	}{
		{"kept and right", kept, ptrDur(200 * time.Millisecond), false, "ok", false, "Within 30s of the right time; kept by chronyd."},
		// The control plane's own host: its agent agrees with the control
		// plane, and both are 5h38m ahead of the reference.
		{"hours ahead", kept, ptrDur(5*time.Hour + 38*time.Minute), false, "off", true, "5h38m0s ahead of the right time"},
		// Within 30s is right, whatever the time service says: these were
		// listed as wrong, with Put it right, while their time was fine.
		{"network time off but the time right", ntpOff, ptrDur(time.Second), false, "ok", false, "network time is off"},
		{"not synchronised but the time right", tunnel.ClockBeat{NTP: ptrBool(true), Synced: ptrBool(false), CanSync: true},
			ptrDur(2 * time.Second), false, "ok", false, "Within 30s of the right time; the clock is not synchronised."},
		{"network time off and the time wrong", ntpOff, ptrDur(-48 * time.Second), false, "off", true, "48s behind"},
		{"network time off, time unknown", ntpOff, nil, false, "unsynced", true, "Network time is off"},
		// Against the control plane only, the clock that is wrong is not
		// known: shown, never acted on.
		{"off against an unchecked control plane", kept, ptrDur(-10 * time.Minute), true, "off", false,
			"10m0s behind this control plane's clock, which could not be checked itself"},
		{"off but cannot sync", tunnel.ClockBeat{NTP: ptrBool(true), Synced: ptrBool(true)}, ptrDur(time.Hour), false, "off", false, ""},
		{"nothing read", tunnel.ClockBeat{Reason: "not read yet"}, nil, false, "unknown", false, "Not read yet."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			j := judgeClock(c.beat, c.offset, c.vsControl)
			if j.State != c.state || j.Fix != c.fix || !strings.Contains(j.Words, c.words) {
				t.Errorf("got %+v, want state %s fix %v words containing %q", j, c.state, c.fix, c.words)
			}
		})
	}
}

// The reference's Date says how far this control plane's clock is off.
func TestClockReferenceMeasuresTheControlPlane(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Date", time.Now().Add(-2*time.Hour).UTC().Format(http.TimeFormat))
	}))
	t.Cleanup(srv.Close)
	ref := &ClockReference{URL: srv.URL}
	if _, known := ref.Offset(); known {
		t.Fatal("an offset known before any check")
	}
	if err := ref.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	off, known := ref.Offset()
	if !known || off < 2*time.Hour-2*time.Second || off > 2*time.Hour+2*time.Second {
		t.Fatalf("offset %v known %v, want about 2h ahead", off, known)
	}
	st := ref.Status()
	if !st.Off || st.OffsetMS == nil || !strings.Contains(st.Words, "2h0m") {
		t.Errorf("status %+v", st)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header()["Date"] = nil
	}))
	t.Cleanup(bad.Close)
	ref = &ClockReference{URL: bad.URL}
	if err := ref.Check(t.Context()); err == nil {
		t.Fatal("a reference with no Date measured")
	}
	if _, known := ref.Offset(); known {
		t.Error("a failed check gave an offset")
	}
	var nilRef *ClockReference
	if _, known := nilRef.Offset(); known || nilRef.Status() != nil {
		t.Error("no reference must be no offset and no status")
	}
}

/* ── With a database ─────────────────────────────────────────────────────── */

type clockEnv struct{ pkgEnv }

func clockAPI(t *testing.T) clockEnv {
	t.Helper()
	e := clockEnv{packagesAPI(t)}
	e.a.ClockRef = &ClockReference{URL: "http://reference.invalid"}
	e.setReference(0)
	return e
}

// setReference says the control plane's clock is off ahead of the right time.
func (e clockEnv) setReference(off time.Duration) {
	e.a.ClockRef.mu.Lock()
	e.a.ClockRef.offset, e.a.ClockRef.checked, e.a.ClockRef.failure = off, time.Now(), ""
	e.a.ClockRef.mu.Unlock()
}

func (e clockEnv) server(t *testing.T, tags ...string) (Asset, string) {
	asset, cred := e.pkgEnv.server(t, tags...)
	t.Cleanup(func() {
		_, _ = e.s.pool.Exec(context.Background(), `DELETE FROM clock_syncs WHERE lower(hostname) = lower($1)`, asset.Hostname)
	})
	return asset, cred
}

// beat sends a heartbeat with a clock beat; at is the agent's time header,
// zero for one replayed from the spool.
func (e clockEnv) beat(t *testing.T, cred, host string, b *tunnel.ClockBeat, at time.Time) *tunnel.ClockOrders {
	t.Helper()
	body := map[string]any{"hostname": host, "version": "1.9.6", "active_sessions": 0}
	if b != nil {
		body["clock"] = b
	}
	raw, _ := json.Marshal(body)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/report/heartbeat", strings.NewReader(string(raw)))
	r.Header.Set("Authorization", "Bearer "+cred)
	r.Header.Set("Content-Type", "application/json")
	if !at.IsZero() {
		r.Header.Set(tunnel.AgentTimeHeader, at.UTC().Format(time.RFC3339Nano))
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", w.Code, w.Body)
	}
	var out map[string]json.RawMessage
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	p, ok := out["clock"]
	if !ok {
		return nil
	}
	var o tunnel.ClockOrders
	if err := json.Unmarshal(p, &o); err != nil {
		t.Fatalf("clock: %v", err)
	}
	return &o
}

func (e clockEnv) view(t *testing.T, asset Asset) ServerClock {
	t.Helper()
	w := do(t, e.h, http.MethodGet, "/api/v1/clocks?asset="+asset.ID, "admin-token", "")
	if w.Code != http.StatusOK {
		t.Fatalf("clocks: %d %s", w.Code, w.Body)
	}
	var v ClocksView
	_ = json.Unmarshal(w.Body.Bytes(), &v)
	if len(v.Servers) != 1 {
		t.Fatalf("clocks for one server: %+v", v)
	}
	return v.Servers[0]
}

func keptClock() *tunnel.ClockBeat {
	return &tunnel.ClockBeat{Now: time.Now().UTC(), NTP: ptrBool(true), Synced: ptrBool(true),
		Service: "systemd-timesyncd", CanSync: true}
}

// A server whose network time is off, and whose clock has drifted, gets a
// sync Argus asks for itself,
// sent until the agent says how it went, and audited when it ends.
func TestClockOffIsPutRightByItself(t *testing.T) {
	e := clockAPI(t)
	asset, cred := e.server(t)
	beat := &tunnel.ClockBeat{Now: time.Now().UTC(), NTP: ptrBool(false), Synced: ptrBool(false), CanSync: true}
	behind := func() time.Time { return time.Now().Add(-2 * time.Minute) }
	o := e.beat(t, cred, asset.Hostname, beat, behind())
	if o == nil || !tunnel.ValidClockRunID(o.Sync) {
		t.Fatalf("orders %+v, want a sync", o)
	}
	v := e.view(t, asset)
	if v.State != "off" || v.Sync == nil || !v.Sync.Auto || v.Sync.State != RunQueued ||
		v.Sync.RequestedBy != clockRequester {
		t.Fatalf("view %+v sync %+v", v, v.Sync)
	}
	// Sent again until it is reported; and not asked for twice.
	if o2 := e.beat(t, cred, asset.Hostname, beat, behind()); o2 == nil || o2.Sync != o.Sync {
		t.Fatalf("second beat orders %+v, want %s again", o2, o.Sync)
	}
	done := *keptClock()
	done.Run = &tunnel.ClockRun{ID: o.Sync, State: tunnel.ClockRunDone, Message: "network time is on",
		Commands: []string{"timedatectl set-ntp true", "systemctl restart systemd-timesyncd"}, At: time.Now()}
	if o3 := e.beat(t, cred, asset.Hostname, &done, time.Now()); o3 != nil {
		t.Fatalf("orders %+v after the sync ended", o3)
	}
	v = e.view(t, asset)
	if v.State != "ok" || v.Sync == nil || v.Sync.State != RunDone || len(v.Sync.Commands) != 2 {
		t.Fatalf("after: %+v sync %+v", v, v.Sync)
	}
	if !clockAudited(t, e.s, "server.clock_synced", asset.Hostname) {
		t.Error("the sync was not audited")
	}
	// Not asked again within a day, though the clock went wrong again.
	if o4 := e.beat(t, cred, asset.Hostname, beat, behind()); o4 != nil {
		t.Fatalf("a second automatic sync within a day: %+v", o4)
	}
}

// What happened: the control plane's own clock ran hours fast. Its host's
// agent agrees with it, so only the reference shows the clock is wrong; and
// it is put right.
func TestClockOfAFastControlPlaneHostIsFound(t *testing.T) {
	e := clockAPI(t)
	e.setReference(5*time.Hour + 38*time.Minute)
	asset, cred := e.server(t)
	o := e.beat(t, cred, asset.Hostname, keptClock(), time.Now())
	if o == nil {
		t.Fatal("no sync for a clock 5h38m ahead of the right time")
	}
	v := e.view(t, asset)
	if v.State != "off" || v.VsControl || v.OffsetMS == nil || *v.OffsetMS < (5*3600+37*60)*1000 {
		t.Fatalf("view %+v", v)
	}
}

// Without a reference, a server that differs from the control plane is
// shown, and never synced on that alone: the clock that is wrong may be the
// control plane's.
func TestClockAgainstAnUncheckedControlPlaneIsNotActedOn(t *testing.T) {
	e := clockAPI(t)
	e.a.ClockRef = nil
	asset, cred := e.server(t)
	if o := e.beat(t, cred, asset.Hostname, keptClock(), time.Now().Add(-10*time.Minute)); o != nil {
		t.Fatalf("synced on a difference from an unchecked control plane: %+v", o)
	}
	v := e.view(t, asset)
	if v.State != "off" || !v.VsControl || !strings.Contains(v.Words, "could not be checked") {
		t.Fatalf("view %+v", v)
	}
}

// A heartbeat replayed from the agent's spool carries no time header: its
// old body says nothing about the clock now, so it is not read as one.
func TestClockFromASpooledHeartbeatIsIgnored(t *testing.T) {
	e := clockAPI(t)
	asset, cred := e.server(t)
	old := &tunnel.ClockBeat{Now: time.Now().Add(-3 * time.Hour).UTC(), NTP: ptrBool(false), Synced: ptrBool(false), CanSync: true}
	if o := e.beat(t, cred, asset.Hostname, old, time.Time{}); o != nil {
		t.Fatalf("a replayed beat asked for a sync: %+v", o)
	}
	if v := e.view(t, asset); v.Beat != nil {
		t.Fatalf("a replayed beat was kept: %+v", v.Beat)
	}
}

// A Production server's sync waits for an admin, whether Argus or a person
// asked; the person who asked does not approve their own.
func TestClockSyncOfProductionWaitsForApproval(t *testing.T) {
	e := clockAPI(t)
	asset, cred := e.server(t, "env:production")
	beat := &tunnel.ClockBeat{Now: time.Now().UTC(), NTP: ptrBool(false), Synced: ptrBool(false), CanSync: true}
	behind := func() time.Time { return time.Now().Add(-2 * time.Minute) }
	if o := e.beat(t, cred, asset.Hostname, beat, behind()); o != nil {
		t.Fatalf("a Production server's sync went before approval: %+v", o)
	}
	v := e.view(t, asset)
	if v.Sync == nil || v.Sync.State != RunAwaitingApproval || !v.Sync.Auto {
		t.Fatalf("sync %+v, want one awaiting approval", v.Sync)
	}
	w := do(t, e.h, http.MethodPost, "/api/v1/clock-syncs/"+v.Sync.ID+"/approve", "operator-token", "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("an operator approved: %d %s", w.Code, w.Body)
	}
	w = do(t, e.h, http.MethodPost, "/api/v1/clock-syncs/"+v.Sync.ID+"/approve", "admin-token", "")
	if w.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	if o := e.beat(t, cred, asset.Hostname, beat, behind()); o == nil || o.Sync != v.Sync.ID {
		t.Fatalf("orders %+v after approval, want %s", o, v.Sync.ID)
	}
	fail := *beat
	fail.Run = &tunnel.ClockRun{ID: v.Sync.ID, State: tunnel.ClockRunFailed, Message: "no network time service is installed"}
	e.beat(t, cred, asset.Hostname, &fail, time.Now())
	if !clockAudited(t, e.s, "server.clock_sync_failed", asset.Hostname) {
		t.Error("the failed sync was not audited")
	}

	// A person asks: it waits, and they cannot approve it themselves while
	// another admin can.
	w = do(t, e.h, http.MethodPost, "/api/v1/assets/"+asset.ID+"/clock/sync", "admin-token", "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("ask: %d %s", w.Code, w.Body)
	}
	var cs ClockSync
	_ = json.Unmarshal(w.Body.Bytes(), &cs)
	if cs.State != RunAwaitingApproval || cs.Auto {
		t.Fatalf("asked sync %+v", cs)
	}
	if w := do(t, e.h, http.MethodPost, "/api/v1/clock-syncs/"+cs.ID+"/approve", "admin-token", ""); w.Code == http.StatusOK {
		t.Fatalf("approved their own: %s", w.Body)
	}
	if w := do(t, e.h, http.MethodPost, "/api/v1/assets/"+asset.ID+"/clock/sync", "second-token", ""); w.Code != http.StatusConflict {
		t.Fatalf("a second sync while one waits: %d %s", w.Code, w.Body)
	}
	if w := do(t, e.h, http.MethodPost, "/api/v1/clock-syncs/"+cs.ID+"/deny", "second-token", ""); w.Code != http.StatusOK {
		t.Fatalf("deny: %d %s", w.Code, w.Body)
	}
	if o := e.beat(t, cred, asset.Hostname, keptClock(), time.Now()); o != nil {
		t.Fatalf("a denied sync was sent: %+v", o)
	}
}

// Elsewhere a person's sync goes straight to the server; operators cannot
// ask, and an agent that cannot sync says why.
func TestClockSyncAskedByAPerson(t *testing.T) {
	e := clockAPI(t)
	asset, cred := e.server(t)
	if w := do(t, e.h, http.MethodPost, "/api/v1/assets/"+asset.ID+"/clock/sync", "admin-token", ""); w.Code != http.StatusConflict {
		t.Fatalf("a sync before the agent reported its clock: %d %s", w.Code, w.Body)
	}
	cannot := keptClock()
	cannot.CanSync, cannot.Reason = false, "the clock is read on Linux, Windows and macOS servers only"
	e.beat(t, cred, asset.Hostname, cannot, time.Now())
	if w := do(t, e.h, http.MethodPost, "/api/v1/assets/"+asset.ID+"/clock/sync", "admin-token", ""); w.Code != http.StatusConflict ||
		!strings.Contains(w.Body.String(), "Linux, Windows and macOS") {
		t.Fatalf("a sync where the agent cannot: %d %s", w.Code, w.Body)
	}
	e.beat(t, cred, asset.Hostname, keptClock(), time.Now())
	if w := do(t, e.h, http.MethodPost, "/api/v1/assets/"+asset.ID+"/clock/sync", "operator-token", ""); w.Code != http.StatusForbidden {
		t.Fatalf("an operator asked: %d %s", w.Code, w.Body)
	}
	w := do(t, e.h, http.MethodPost, "/api/v1/assets/"+asset.ID+"/clock/sync", "admin-token", "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("ask: %d %s", w.Code, w.Body)
	}
	var cs ClockSync
	_ = json.Unmarshal(w.Body.Bytes(), &cs)
	if cs.State != RunQueued {
		t.Fatalf("sync %+v, want queued", cs)
	}
	if o := e.beat(t, cred, asset.Hostname, keptClock(), time.Now()); o == nil || o.Sync != cs.ID {
		t.Fatalf("orders %+v, want %s", o, cs.ID)
	}
	if !clockAudited(t, e.s, "server.clock_sync_requested", asset.Hostname) {
		t.Error("the ask was not audited")
	}
}

// clockAudited is whether an audit entry of action names target.
func clockAudited(t *testing.T, s *Store, action, target string) bool {
	t.Helper()
	var n int
	if err := s.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM audit_events WHERE action = $1 AND lower(target) = lower($2)`, action, target).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}
