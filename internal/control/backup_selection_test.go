package control

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// selAgent plays the agent for a selective dump: it keeps the grant's
// selection, and says it honoured it unless it is an old agent.
type selAgent struct {
	t      *testing.T
	pub    ed25519.PublicKey
	old    bool
	mu     sync.Mutex
	grants []tunnel.GrantBackup
}

func (f *selAgent) open(_ context.Context, host string, hd tunnel.Header) (tunnel.Stream, tunnel.Answer, error) {
	g, err := (&tunnel.GrantVerifier{Host: host}).Verify(f.pub, hd.Grant)
	if err != nil || g.Backup == nil {
		f.t.Errorf("a grant the agent would refuse: %v", err)
		return nil, tunnel.Answer{}, err
	}
	if err := g.Backup.Validate(); err != nil {
		f.t.Errorf("a job the agent would refuse: %v", err)
		return nil, tunnel.Answer{}, err
	}
	f.mu.Lock()
	f.grants = append(f.grants, *g.Backup)
	f.mu.Unlock()
	ctrl, ag := net.Pipe()
	go func() {
		defer ag.Close()
		res := tunnel.BackupResult{OK: true}
		switch g.Backup.Job {
		case tunnel.BackupJobDump:
			sum := sha256.Sum256(nil)
			res = tunnel.BackupResult{OK: true, SHA256: hex.EncodeToString(sum[:]), WrappedKey: "wrapped", KeyID: "k1",
				Verified: true, Kind: tunnel.BackupKindFull, Format: tunnel.BackupFormatLogical, LocalPath: "/var/lib/argus/b.argusdump"}
			if !f.old && !g.Backup.Selection.Empty() {
				res.Selected, res.Keep = true, []int{6, 226, 220}
				res.Note = "Left out foreign keys to tables not in this backup: orders_customer_id_fkey on app.orders."
			}
		case tunnel.BackupJobObjects:
			res.Objects = &tunnel.DatabaseObjects{Schemas: []string{"app"},
				Tables:    []tunnel.BackupObject{{Schema: "app", Name: "orders"}},
				Functions: []tunnel.BackupObject{{Schema: "app", Name: "add(integer, integer)"}}}
		}
		_ = tunnel.WriteFrame(ag, tunnel.FrameBackupResult, tunnel.EncodeBackupMessage(res))
		_, _ = io.Copy(io.Discard, ag)
	}()
	return ctrl, tunnel.Answer{OK: true}, nil
}

func (f *selAgent) last() tunnel.GrantBackup {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.grants[len(f.grants)-1]
}

func TestSelectiveBackupKeepsWhatItHoldsAndRestoresOnlyIntoANewDatabase(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	pub, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	agent := &selAgent{t: t, pub: pub}
	a.openAgent = agent.open
	asset, _ := enrolledAsset(t, s, h)
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: "postgres", Host: "/var/run/postgresql",
		Port: 5432, Name: "orders"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE agent_credentials SET tunnel_seen_at = now() WHERE lower(hostname) = lower($1)`, asset.Hostname); err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/databases/" + db.ID

	// The picker's listing comes from the agent.
	w := do(t, h, http.MethodGet, base+"/backups/objects", "admin-token", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "add(integer, integer)") {
		t.Fatalf("objects: %d %s", w.Code, w.Body)
	}

	sel := &tunnel.BackupSelection{
		Schemas:   []string{"rpt"},
		Tables:    []tunnel.BackupObject{{Schema: "app", Name: "orders"}, {Schema: "rpt", Name: "daily"}},
		Functions: []tunnel.BackupObject{{Schema: "app", Name: "add(integer, integer)"}},
	}
	b, err := a.RunBackupPlan(ctx, db, admin, "", tunnel.BackupDestServer, BackupPlan{Selection: sel})
	if err != nil || b.State != "done" {
		t.Fatalf("backup: %v %+v", err, b)
	}
	// What the agent was asked for is the selection, with rpt.daily folded
	// into the whole schema; the row keeps both it and the restore list.
	if got := agent.last().Selection; got == nil || len(got.Tables) != 1 || got.Tables[0].Name != "orders" {
		t.Fatalf("the grant's selection: %+v", got)
	}
	got, err := s.Backup(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Selection == nil || got.Selection.Describe() != "1 schema, 1 table, 1 function" || len(got.keep) != 3 ||
		!strings.Contains(got.Note, "orders_customer_id_fkey") {
		t.Fatalf("the row: %+v keep %v", got, got.keep)
	}

	// It restores into a new database only, and is not test-restored.
	w = do(t, h, http.MethodPost, base+"/backups/"+b.ID+"/restore", "admin-token",
		`{"mode":"replace","confirm":"orders","reason":"r"}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "new database") {
		t.Fatalf("replace: %d %s", w.Code, w.Body)
	}
	w = do(t, h, http.MethodPost, base+"/backups/"+b.ID+"/test", "admin-token", "")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "whole database") {
		t.Fatalf("test: %d %s", w.Code, w.Body)
	}
	if _, err := s.UntestedBackup(ctx, db.ID); err == nil {
		t.Fatal("the scheduled test would pick a selective backup")
	}

	// An agent from before selections dumps everything and does not say
	// so: the backup fails rather than claim to be what was asked for.
	agent.old = true
	b, _ = a.RunBackupPlan(ctx, db, admin, "", tunnel.BackupDestServer, BackupPlan{Selection: sel})
	if b.State != "failed" || b.Stage != "selection" || !strings.Contains(b.Error, "update it") {
		t.Fatalf("an old agent: %+v", b)
	}
	agent.old = false

	// A backup that leaves tables out is the one the scheduled test picks:
	// it used to be skipped like a pick.
	ex, err := a.RunBackupPlan(ctx, db, admin, "", tunnel.BackupDestServer, BackupPlan{Selection: &tunnel.BackupSelection{
		ExcludeData: []tunnel.BackupObject{{Schema: "app", Name: "orders"}}}})
	if err != nil || ex.State != "done" {
		t.Fatalf("backup: %v %+v", err, ex)
	}
	if got, err := s.UntestedBackup(ctx, db.ID); err != nil || got.ID != ex.ID || len(got.keep) != 3 {
		t.Fatalf("the scheduled test would not pick the backup that leaves tables out: %v %+v", err, got)
	}

	// Only a logical full can be selective.
	w = do(t, h, http.MethodPost, base+"/backups", "admin-token",
		`{"format":"physical","selection":{"schemas":["app"]}}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), errNotSelectable) {
		t.Fatalf("a physical selective backup: %d %s", w.Code, w.Body)
	}
}

func TestScheduledSelectiveBackupsAreFullsWithoutTests(t *testing.T) {
	_, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	asset, _ := enrolledAsset(t, s, h)
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: "postgres", Host: "/var/run/postgresql",
		Port: 5432, Name: "orders"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/databases/" + db.ID + "/backup-schedule"
	sched := func(extra string) string {
		return `{"enabled":true,"every":"daily","atHour":2,"destination":"server","keepLast":7,"testEvery":"off"` + extra + `}`
	}
	sel := `,"selection":{"tables":[{"schema":"app","name":"orders"}]}`
	if w := do(t, h, http.MethodPut, path, "admin-token", sched(sel+`,"incrEvery":"hourly"`)); w.Code != http.StatusBadRequest {
		t.Fatalf("a selective schedule with incrementals: %d %s", w.Code, w.Body)
	}
	if w := do(t, h, http.MethodPut, path, "admin-token", sched(sel[:1]+`"testEvery":"weekly"`+sel)); w.Code != http.StatusBadRequest {
		t.Fatalf("a selective schedule with test restores: %d %s", w.Code, w.Body)
	}
	w := do(t, h, http.MethodPut, path, "admin-token", sched(sel))
	if w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	got, _ := s.BackupSchedule(ctx, db.ID)
	if got.Selection == nil || len(got.Selection.Tables) != 1 {
		t.Fatalf("saved: %+v", got.Selection)
	}
	// Left out, it stays; null clears it.
	if w := do(t, h, http.MethodPut, path, "admin-token", sched("")); w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	if got, _ := s.BackupSchedule(ctx, db.ID); got.Selection == nil {
		t.Fatal("a save that left the selection out cleared it")
	}
	w = do(t, h, http.MethodPut, path, "admin-token", sched(`,"selection":null`))
	if w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	if got, _ := s.BackupSchedule(ctx, db.ID); got.Selection != nil {
		t.Fatalf("null did not clear it: %+v", got.Selection)
	}
	var out BackupSchedule
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if out.Selection != nil {
		t.Fatalf("answer: %s", w.Body)
	}
}

// A schedule can exclude tables: each is kept without its rows. It saves,
// reads back, and is refused with a pick alongside it, since the two would
// each say what the backup holds.
func TestScheduledBackupsCanExcludeTablesRows(t *testing.T) {
	_, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	asset, _ := enrolledAsset(t, s, h)
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: "postgres", Host: "/var/run/postgresql",
		Port: 5432, Name: "orders"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/databases/" + db.ID + "/backup-schedule"
	sched := func(sel string) string {
		return `{"enabled":true,"every":"daily","atHour":2,"destination":"server","keepLast":7,"testEvery":"off","selection":` + sel + `}`
	}
	both := `{"schemas":["app"],"excludeData":[{"schema":"app","name":"audit_log"}]}`
	if w := do(t, h, http.MethodPut, path, "admin-token", sched(both)); w.Code != http.StatusBadRequest {
		t.Fatalf("a pick and an exclusion together: %d %s", w.Code, w.Body)
	}
	w := do(t, h, http.MethodPut, path, "admin-token",
		sched(`{"excludeData":[{"schema":"app","name":"sessions"},{"schema":"app","name":"audit_log"},{"schema":"app","name":"audit_log"}]}`))
	if w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	got, _ := s.BackupSchedule(ctx, db.ID)
	if !got.Selection.Except() || len(got.Selection.ExcludeData) != 2 || got.Selection.ExcludeData[0].Name != "audit_log" {
		t.Fatalf("saved: %+v", got.Selection)
	}
	if d := got.Selection.Describe(); d != "everything, 2 tables without rows" {
		t.Fatalf("describe: %q", d)
	}
}

// Test restores used to refuse any schedule that left tables out, so
// "Exclude tables" could not be picked while they were on. A schedule that
// leaves tables out can test them now; one that picks still cannot.
func TestScheduleThatExcludesTablesCanTestRestore(t *testing.T) {
	_, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	asset, _ := enrolledAsset(t, s, h)
	db, err := s.CreateDatabase(ctx, Database{AssetID: asset.ID, Engine: "postgres", Host: "/var/run/postgresql",
		Port: 5432, Name: "orders"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/databases/" + db.ID + "/backup-schedule"
	sched := func(sel string) string {
		return `{"enabled":true,"every":"daily","atHour":2,"destination":"server","keepLast":7,"testEvery":"weekly","selection":` + sel + `}`
	}
	if w := do(t, h, http.MethodPut, path, "admin-token", sched(`{"tables":[{"schema":"app","name":"orders"}]}`)); w.Code != http.StatusBadRequest {
		t.Fatalf("a pick with test restores: %d %s", w.Code, w.Body)
	}
	w := do(t, h, http.MethodPut, path, "admin-token",
		sched(`{"excludeTables":[{"schema":"app","name":"audit"}],"excludeData":[{"schema":"app","name":"sessions"}]}`))
	if w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	got, _ := s.BackupSchedule(ctx, db.ID)
	if !got.Selection.Except() || got.TestEvery != "weekly" || got.TestNextAt == nil {
		t.Fatalf("saved: %+v", got)
	}
}
