package control

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// maintAgent plays a database's agent for maintenance jobs. A run either
// finishes at once or, when hold is set, waits until it is cancelled.
type maintAgent struct {
	t    *testing.T
	pub  ed25519.PublicKey
	hold bool

	mu   sync.Mutex
	ran  []string // the statement each job would run
	busy chan struct{}
	// survey is what a maint-survey job answers, or its error when nil;
	// msSurvey answers for SQL Server.
	survey   *tunnel.PGMaintSurvey
	msSurvey *tunnel.MSMaintSurvey
	mySurvey *tunnel.MyMaintSurvey
	moSurvey *tunnel.MoMaintSurvey
	chSurvey *tunnel.ChMaintSurvey
	rdSurvey *tunnel.RdMaintSurvey
	// fail is the error every run ends with, when set.
	fail string
	// options are each run's options, as the grant carried them.
	options []map[string]string
}

func (f *maintAgent) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ran...)
}

func (f *maintAgent) open(_ context.Context, host string, hd tunnel.Header) (tunnel.Stream, tunnel.Answer, error) {
	g, err := (&tunnel.GrantVerifier{Host: host}).Verify(f.pub, hd.Grant)
	if err != nil || hd.Service != tunnel.BackupService || g.Backup == nil {
		f.t.Errorf("a grant the agent would refuse: %v %+v", err, hd)
		return nil, tunnel.Answer{}, err
	}
	if err := g.Backup.Validate(); err != nil {
		f.t.Errorf("a job the agent would refuse: %v", err)
		return nil, tunnel.Answer{}, err
	}
	ctrl, ag := net.Pipe()
	go f.serve(ag, *g.Backup)
	return ctrl, tunnel.Answer{OK: true}, nil
}

func (f *maintAgent) serve(c net.Conn, b tunnel.GrantBackup) {
	defer c.Close()
	write := func(typ byte, v any) { _ = tunnel.WriteFrame(c, typ, tunnel.EncodeBackupMessage(v)) }
	if b.Job == tunnel.BackupJobMaintSurvey {
		f.mu.Lock()
		sv, ms, my, mo, ch, rd := f.survey, f.msSurvey, f.mySurvey, f.moSurvey, f.chSurvey, f.rdSurvey
		f.ran = append(f.ran, "survey")
		f.mu.Unlock()
		if b.Engine == tunnel.EngineMSSQL && ms != nil {
			write(tunnel.FrameBackupResult, tunnel.BackupResult{OK: true, Stage: "done", MSMaintSurvey: ms})
			return
		}
		if b.Engine == tunnel.EngineMySQL && my != nil {
			write(tunnel.FrameBackupResult, tunnel.BackupResult{OK: true, Stage: "done", MyMaintSurvey: my})
			return
		}
		if b.Engine == tunnel.EngineMongoDB && mo != nil {
			write(tunnel.FrameBackupResult, tunnel.BackupResult{OK: true, Stage: "done", MoMaintSurvey: mo})
			return
		}
		if b.Engine == tunnel.EngineClickHouse && ch != nil {
			write(tunnel.FrameBackupResult, tunnel.BackupResult{OK: true, Stage: "done", ChMaintSurvey: ch})
			return
		}
		if b.Engine == tunnel.EngineRedis && rd != nil {
			write(tunnel.FrameBackupResult, tunnel.BackupResult{OK: true, Stage: "done", RdMaintSurvey: rd})
			return
		}
		if sv == nil {
			write(tunnel.FrameBackupResult, tunnel.BackupResult{Stage: "survey", Error: "permission denied for table pg_class"})
			return
		}
		write(tunnel.FrameBackupResult, tunnel.BackupResult{OK: true, Stage: "done", MaintSurvey: sv})
		return
	}
	m := b.Maint
	stmt, err := tunnel.MaintText(m.Kind, m.Target, m.Options)
	if err != nil {
		f.t.Errorf("the agent could not build the statement: %v", err)
		return
	}
	f.mu.Lock()
	f.ran = append(f.ran, stmt)
	f.options = append(f.options, m.Options)
	hold, fail := f.hold, f.fail
	f.mu.Unlock()
	write(tunnel.FrameBackupProgress, tunnel.BackupProgress{Stage: "running",
		Maint: &tunnel.MaintProgress{Phase: "scanning heap", Done: 10, Total: 100, Unit: "blocks", PID: 4242}})
	if fail != "" {
		write(tunnel.FrameBackupResult, tunnel.BackupResult{Stage: "running", Error: fail, Maint: &tunnel.MaintResult{Statement: stmt}})
		return
	}
	if !hold {
		res := &tunnel.MaintResult{Statement: stmt, BytesBefore: 8 << 20, BytesAfter: 6 << 20}
		if m.Kind == tunnel.MaintPGAsOwner {
			res = &tunnel.MaintResult{Statement: stmt, RanAs: "shop_app"}
			if s, err := tunnel.ParseOwnerStatement(m.Options[tunnel.MaintOwnerSQL]); err == nil && s.HandOver() {
				res = &tunnel.MaintResult{Statement: stmt, RanAs: "postgres", HandedFrom: "shop_app"}
			}
		}
		if m.Kind == tunnel.MaintPGAutovacuum {
			// As the agent does: each setting as it was, here never set
			// but the threshold.
			res.Before = map[string]string{}
			for k := range m.Options {
				res.Before[k] = ""
			}
			if _, ok := m.Options["autovacuum_vacuum_threshold"]; ok {
				res.Before["autovacuum_vacuum_threshold"] = "50"
			}
		}
		write(tunnel.FrameBackupResult, tunnel.BackupResult{OK: true, Stage: "done", Maint: res})
		return
	}
	if f.busy != nil {
		close(f.busy)
	}
	for {
		typ, p, err := tunnel.NewFrameReader(c).Next()
		if err != nil {
			return
		}
		var req tunnel.BackupRequest
		if typ == tunnel.FrameBackupRequest && json.Unmarshal(p, &req) == nil && req.Op == "cancel" {
			res := &tunnel.MaintResult{Statement: stmt, Cancelled: true, CleanedUp: []string{"orders_pkey_ccnew"}}
			if tunnel.MaintResumable(m.Kind, m.Options) {
				// As SQL Server does: a resumable rebuild pauses.
				res.CleanedUp, res.Paused = nil, true
			}
			write(tunnel.FrameBackupResult, tunnel.BackupResult{Stage: "cancelled", Error: "cancelled", Maint: res})
			return
		}
	}
}

// Maintenance from the API: a light run starts at once and records its
// size before and after; a second run while one goes is refused; a cancel
// reaches the agent and what it dropped is kept; a heavy run on production
// waits for someone else to approve it, and runs only then; a denial ends
// it; a run nobody reports on is marked interrupted by the sweep.
func TestMaintenanceRuns(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	pub, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	f := &maintAgent{t: t, pub: pub}
	a.openAgent = f.open
	approver, _ := newAccount(t, s, "approver")
	a.UserTokens["approver-token"] = approver

	asset, _ := enrolledAsset(t, s, h)
	live := func() {
		t.Helper()
		if _, err := s.pool.Exec(ctx, `UPDATE agent_credentials SET tunnel_seen_at = now() WHERE lower(hostname) = lower($1)`, asset.Hostname); err != nil {
			t.Fatal(err)
		}
	}
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: "postgres", Host: "/var/run/postgresql",
		Port: 5432, Name: "orders", Label: "staging"}, admin)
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

	// Nothing runs on an agent that is not connected, and nothing that is
	// not a statement this builds.
	run(`{"kind":"pg.analyze","target":{"schema":"public","table":"orders"}}`, http.StatusConflict)
	live()
	run(`{"kind":"pg.drop_everything"}`, http.StatusBadRequest)
	run(`{"kind":"pg.reindex"}`, http.StatusBadRequest) // never the whole database
	run(`{"kind":"pg.analyze","target":{"table":"orders"}}`, http.StatusBadRequest)

	// A light run starts at once and records how it went.
	r := run(`{"kind":"pg.analyze","target":{"schema":"public","table":"orders"}}`, http.StatusAccepted)
	if r.Weight != tunnel.MaintLight || r.Statement != "ANALYZE public.orders" || r.RequestID != nil {
		t.Fatalf("light run: %+v", r)
	}
	done := wait(r.ID, "done", "failed")
	if done.State != "done" || done.BytesBefore != 8<<20 || done.BytesAfter != 6<<20 || done.StartedAt == nil || done.FinishedAt == nil {
		t.Fatalf("done: %+v", done)
	}

	// One at a time: a held run blocks the next, and its cancel reaches
	// the agent, which says what it dropped.
	f.mu.Lock()
	f.hold, f.busy = true, make(chan struct{})
	busy := f.busy
	f.mu.Unlock()
	held := run(`{"kind":"pg.reindex","target":{"schema":"public","index":"orders_pkey"}}`, http.StatusAccepted)
	<-busy
	wait(held.ID, "running")
	run(`{"kind":"pg.vacuum","target":{"schema":"public","table":"orders"}}`, http.StatusConflict)
	w := do(t, h, http.MethodPost, base+"/runs/"+held.ID+"/cancel", "admin-token", ``)
	if w.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	stopped := wait(held.ID, "cancelled", "failed")
	if stopped.State != "cancelled" || stopped.CancelledBy == nil || len(stopped.CleanedUp) != 1 || stopped.CleanedUp[0] != "orders_pkey_ccnew" {
		t.Fatalf("cancelled: %+v", stopped)
	}
	if w := do(t, h, http.MethodPost, base+"/runs/"+held.ID+"/cancel", "admin-token", ``); w.Code != http.StatusConflict {
		t.Fatalf("cancel an ended run: %d", w.Code)
	}
	f.mu.Lock()
	f.hold = false
	f.mu.Unlock()

	// The panel's read: history newest first, and what each kind would
	// need here.
	w = do(t, h, http.MethodGet, base, "admin-token", ``)
	var v maintView
	_ = json.Unmarshal(w.Body.Bytes(), &v)
	if w.Code != http.StatusOK || len(v.Runs) != 2 || v.Runs[0].ID != held.ID || !v.AgentConnected || len(v.Kinds) != pgKinds() {
		t.Fatalf("view: %d %+v", w.Code, v)
	}
	for _, k := range v.Kinds {
		// What locks a table or drops something waits for someone else
		// everywhere; the rest only where changes do.
		always := k.Weight == tunnel.MaintLocks || k.Weight == tunnel.MaintDrops
		if k.Approval != always {
			t.Fatalf("staging: approval for %s is %v", k.Kind, k.Approval)
		}
	}

	// Production: a heavy run waits for someone else.
	if _, err := s.pool.Exec(ctx, `UPDATE databases SET label = 'production' WHERE id::text = $1`, db.ID); err != nil {
		t.Fatal(err)
	}
	wr := run(`{"kind":"pg.vacuum","target":{"schema":"public","table":"orders"},"reason":"bloat after the import"}`, http.StatusAccepted)
	if wr.State != "waiting" || wr.RequestID == nil {
		t.Fatalf("waiting: %+v", wr)
	}
	run(`{"kind":"pg.analyze"}`, http.StatusAccepted) // light never waits, and a waiting run holds no slot
	req, _, err := s.Request(ctx, *wr.RequestID)
	if err != nil || req.Principal != maintPrincipal || req.State != "pending" {
		t.Fatalf("request: %+v %v", req, err)
	}
	decide := func(id, decision string) {
		t.Helper()
		w := do(t, h, http.MethodPost, "/api/v1/requests/"+id+"/decision", "approver-token", `{"decision":"`+decision+`","note":"not during the sale"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("decide: %d %s", w.Code, w.Body)
		}
	}
	// Let the light run finish so the approved one has the slot.
	waitIdle := func() {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			var n int
			_ = s.pool.QueryRow(ctx, `SELECT count(*) FROM db_maint_runs WHERE database_id::text = $1 AND state IN ('queued','running','cancelling')`, db.ID).Scan(&n)
			if n == 0 {
				return
			}
		}
		t.Fatal("a run stayed active")
	}
	waitIdle()
	decide(*wr.RequestID, "approved")
	ok := wait(wr.ID, "done", "failed")
	if ok.State != "done" || ok.DecidedBy == nil || *ok.DecidedBy != approver {
		t.Fatalf("approved: %+v", ok)
	}

	// Denied: ends, and nothing runs.
	before := len(f.seen())
	dr := run(`{"kind":"pg.freeze","target":{"schema":"public","table":"orders"}}`, http.StatusAccepted)
	decide(*dr.RequestID, "denied")
	denied := wait(dr.ID, "denied")
	if denied.Error == "" || len(f.seen()) != before {
		t.Fatalf("denied: %+v, ran %v", denied, f.seen()[before:])
	}

	// Withdrawn by the person who asked.
	cr := run(`{"kind":"pg.vacuum"}`, http.StatusAccepted)
	if w := do(t, h, http.MethodPost, base+"/runs/"+cr.ID+"/cancel", "admin-token", ``); w.Code != http.StatusOK {
		t.Fatalf("withdraw: %d %s", w.Code, w.Body)
	}
	wait(cr.ID, "cancelled")

	// A run nobody reports on is ended by the sweep.
	stale, err := s.CreateMaintRun(ctx, MaintRun{DatabaseID: db.ID, Kind: tunnel.MaintPGAnalyze, Statement: "ANALYZE",
		Weight: tunnel.MaintLight, State: "running", RequestedBy: admin})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.pool.Exec(ctx, `UPDATE db_maint_runs SET updated_at = now() - interval '10 minutes' WHERE id::text = $1`, stale.ID)
	a.MaintSweep(ctx)
	if got := wait(stale.ID, "interrupted"); got.FinishedAt == nil {
		t.Fatalf("interrupted: %+v", got)
	}
}

// pgKinds counts the kinds a Postgres database offers.
func pgKinds() int {
	n := 0
	for _, k := range tunnel.MaintKinds {
		if tunnel.MaintEngine(k) == tunnel.EnginePostgres {
			n++
		}
	}
	return n
}
