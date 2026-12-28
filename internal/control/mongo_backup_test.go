package control

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// MongoDB databases had no backups: the routes answered that backups were
// not for them. They are backed up through the same routes now: full
// backups with mongodump, restored into a new database, verified, test
// restored and checked with validate; never replaced in place, never a
// chain, never checks of one's own.
func TestMongoBackupRoutes(t *testing.T) {
	_, s, h, pg, admin := dbFixture(t)
	ctx := context.Background()
	m, err := s.CreateDatabase(ctx, Database{AssetID: pg.AssetID, Engine: tunnel.EngineMongoDB, Name: "shop", Host: "127.0.0.1", Port: 27017}, admin)
	if err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/databases/" + m.ID
	if w := do(t, h, http.MethodGet, base+"/backups", "admin-token", ""); w.Code != http.StatusOK {
		t.Fatalf("backups of MongoDB: %d %s", w.Code, w.Body)
	}
	sched := `{"enabled":true,"every":"daily","atHour":2,"atMinute":0,"weekday":0,"destination":"server","keepLast":7,"keepDays":0`
	if w := do(t, h, http.MethodPut, base+"/backup-schedule", "admin-token", sched+`,"testEvery":"weekly","integrity":true}`); w.Code != http.StatusOK {
		t.Fatalf("a schedule with test restores: %d %s", w.Code, w.Body)
	}
	if got, _ := s.BackupSchedule(ctx, m.ID); !got.Enabled || got.TestEvery != "weekly" || !got.Integrity {
		t.Fatalf("saved schedule: %+v", got)
	}
	for name, body := range map[string]string{
		"incrementals":      sched + `,"incrEvery":"daily"}`,
		"checks of its own": sched + `,"testEvery":"weekly","testChecks":[{"name":"x","sql":"SELECT 1"}]}`,
	} {
		if w := do(t, h, http.MethodPut, base+"/backup-schedule", "admin-token", body); w.Code != http.StatusBadRequest {
			t.Fatalf("%s on MongoDB: %d %s", name, w.Code, w.Body)
		}
	}
	if p := (&API{store: s}).planBackup(ctx, m, BackupPlan{Kind: tunnel.BackupKindIncremental}); p.Kind != tunnel.BackupKindFull ||
		p.Format != tunnel.BackupFormatLogical {
		t.Fatalf("an incremental of MongoDB is planned as %+v", p)
	}
	b := finishedBackup(t, s, m.ID, admin, time.Now().Add(-time.Hour), false)
	if w := do(t, h, http.MethodPost, base+"/backups/"+b.ID+"/restore", "admin-token",
		`{"mode":"replace","confirm":"shop","reason":"roll back"}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "new database") {
		t.Fatalf("a MongoDB replace: %d %s", w.Code, w.Body)
	}
	// MongoDB's names: no dot, and not one of its own databases.
	for _, name := range []string{"shop.copy", "admin", "local"} {
		if _, err := s.CreateRestore(ctx, DatabaseRestore{BackupID: b.ID, DatabaseID: m.ID, Mode: tunnel.RestoreNew,
			NewName: name, RequestedBy: admin, State: "running"}); err == nil {
			t.Fatalf("a restore into %s was recorded", name)
		}
	}
	// A backup, a restore, a verify, a test restore and a corruption check
	// all go to the agent, which is not connected here.
	for path, body := range map[string]string{
		"/backups":                      `{}`,
		"/backups/" + b.ID + "/restore": `{"mode":"new","newName":"shop_copy","reason":"look"}`,
		"/backups/" + b.ID + "/verify":  `{}`,
		"/backups/" + b.ID + "/test":    `{}`,
		"/integrity-checks":             `{}`,
	} {
		if w := do(t, h, http.MethodPost, base+path, "admin-token", body); !strings.Contains(w.Body.String(), "not connected") {
			t.Fatalf("%s on MongoDB: %d %s", path, w.Code, w.Body)
		}
	}
	if integrityTool(tunnel.EngineMongoDB) != "validate" {
		t.Fatal("MongoDB's corruption check is validate")
	}
}
