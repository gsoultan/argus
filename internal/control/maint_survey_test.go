package control

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// The survey from the API and the loop: asking for one starts it and a
// second ask within 15 minutes is refused; a failed survey keeps the last
// good one and says why; the panel's read carries the Due list; the loop
// surveys only what is due; wraparound and a sequence running out ring an
// alert once, a warning that turns critical rings again, and both close
// when a survey no longer finds them. An autovacuum run keeps the settings
// that undo it.
func TestMaintenanceSurvey(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	pub, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	f := &maintAgent{t: t, pub: pub}
	a.openAgent = f.open

	asset, _ := enrolledAsset(t, s, h)
	if _, err := s.pool.Exec(ctx, `UPDATE agent_credentials SET tunnel_seen_at = now() WHERE lower(hostname) = lower($1)`, asset.Hostname); err != nil {
		t.Fatal(err)
	}
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: "postgres", Host: "/var/run/postgresql",
		Port: 5432, Name: "ledger", Label: "staging"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/databases/" + db.ID + "/maintenance"
	view := func() maintView {
		t.Helper()
		w := do(t, h, http.MethodGet, base, "admin-token", ``)
		var v maintView
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &v) != nil {
			t.Fatalf("view: %d %s", w.Code, w.Body)
		}
		return v
	}
	settled := func() maintView {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if v := view(); !v.Surveying {
				return v
			}
			if time.Now().After(deadline) {
				t.Fatal("the survey never ended")
			}
		}
	}
	open := func(subject string) []string {
		t.Helper()
		rows, err := s.pool.Query(ctx, `SELECT severity FROM console_alerts WHERE subject = $1 AND closed = '' ORDER BY seq`, subject)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var sv string
			_ = rows.Scan(&sv)
			out = append(out, sv)
		}
		return out
	}
	// Each survey here is asked again: the gap is moved back by hand.
	rewind := func() {
		t.Helper()
		if _, err := s.pool.Exec(ctx, `UPDATE db_maint_survey SET tried_at = now() - interval '7 hours' WHERE database_id::text = $1`, db.ID); err != nil {
			t.Fatal(err)
		}
	}

	if v := view(); len(v.Due) != 0 || v.SurveyedAt != nil || v.Surveying {
		t.Fatalf("before any survey: %+v", v)
	}

	// A survey that fails says why, and may be asked again at once.
	if w := do(t, h, http.MethodPost, base+"/survey", "admin-token", ``); w.Code != http.StatusAccepted {
		t.Fatalf("survey: %d %s", w.Code, w.Body)
	}
	if v := settled(); v.SurveyError == "" || v.SurveyedAt != nil {
		t.Fatalf("failed survey: %+v", v)
	}

	sv := &tunnel.PGMaintSurvey{VersionNum: 160000, BlockSize: 8192, FreezeMaxAge: 200_000_000, AutovacuumOn: true,
		DatabaseXIDAge: 1_300_000_000,
		Tables: []tunnel.PGMaintTable{{Schema: "public", Name: "entries", Live: 1_000_000, XIDAge: 1_300_000_000,
			LastAutoanalyze: new(time.Now())}},
		Sequences: []tunnel.PGMaintSequence{{Schema: "public", Name: "entries_id_seq", Last: 1_900_000_000, Max: 2_147_483_647}}}
	f.mu.Lock()
	f.survey = sv
	f.mu.Unlock()
	if w := do(t, h, http.MethodPost, base+"/survey", "admin-token", ``); w.Code != http.StatusAccepted {
		t.Fatalf("survey after a failure: %d %s", w.Code, w.Body)
	}
	v := settled()
	if v.SurveyError != "" || v.SurveyedAt == nil || len(v.Due) != 2 || v.Due[0].Rule != "wraparound" || v.Due[1].Rule != "sequence" {
		t.Fatalf("survey: %+v", v)
	}
	if w := do(t, h, http.MethodPost, base+"/survey", "admin-token", ``); w.Code != http.StatusTooManyRequests {
		t.Fatalf("a second survey within 15 minutes: %d", w.Code)
	}
	wrap, seq := "maint-wrap:"+db.ID, "maint-seq:"+db.ID+":public.entries_id_seq"
	if got := open(wrap); len(got) != 1 || got[0] != "warning" {
		t.Fatalf("wraparound alert: %v", got)
	}
	if got := open(seq); len(got) != 1 {
		t.Fatalf("sequence alert: %v", got)
	}

	// The loop: nothing is due yet, so nothing is read.
	runs := len(f.seen())
	a.SurveyDueMaint(ctx)
	if len(f.seen()) != runs {
		t.Fatal("the loop surveyed a database surveyed minutes ago")
	}

	// Older and worse: the warning gives way to a critical alert, once.
	sv.DatabaseXIDAge = 1_700_000_000
	rewind()
	a.SurveyDueMaint(ctx)
	if len(f.seen()) != runs+1 {
		t.Fatal("the loop did not survey a database that was due")
	}
	if got := open(wrap); len(got) != 1 || got[0] != "critical" {
		t.Fatalf("critical: %v", got)
	}
	rewind()
	a.SurveyDueMaint(ctx)
	if got := open(wrap); len(got) != 1 {
		t.Fatalf("rang twice for the same reading: %v", got)
	}

	// Frozen, and the sequence moved to bigint: both close.
	sv.DatabaseXIDAge = 50_000_000
	sv.Tables[0].XIDAge = 50_000_000
	sv.Sequences = nil
	rewind()
	a.SurveyDueMaint(ctx)
	if len(open(wrap)) != 0 || len(open(seq)) != 0 {
		t.Fatalf("still open: %v %v", open(wrap), open(seq))
	}
	if v := view(); len(v.Due) != 0 {
		t.Fatalf("due after the fix: %+v", v.Due)
	}

	// A setting keeps its undo: each option as it was before.
	w := do(t, h, http.MethodPost, base+"/runs", "admin-token",
		`{"kind":"pg.autovacuum","target":{"schema":"public","table":"entries"},"options":{"autovacuum_vacuum_scale_factor":"0.02","autovacuum_vacuum_threshold":"500"}}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("autovacuum: %d %s", w.Code, w.Body)
	}
	var r MaintRun
	_ = json.Unmarshal(w.Body.Bytes(), &r)
	for deadline := time.Now().Add(5 * time.Second); r.State != "done"; time.Sleep(20 * time.Millisecond) {
		if r, _ = s.MaintRun(ctx, r.ID); time.Now().After(deadline) {
			t.Fatalf("run: %+v", r)
		}
	}
	if r.Options["autovacuum_vacuum_threshold"] != "500" || len(r.Undo) != 2 || r.Undo["autovacuum_vacuum_scale_factor"] != "" ||
		r.Undo["autovacuum_vacuum_threshold"] != "50" {
		t.Fatalf("options %v, undo %v", r.Options, r.Undo)
	}
	if r.Statement != "ALTER TABLE public.entries SET (autovacuum_vacuum_scale_factor = 0.02, autovacuum_vacuum_threshold = 500);" {
		t.Fatalf("statement: %s", r.Statement)
	}
}
