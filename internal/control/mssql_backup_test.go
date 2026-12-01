package control

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// SQL Server databases are backed up and restored through the same routes
// as Postgres's; test restores stay Postgres's.
func TestMSSQLBackupRoutes(t *testing.T) {
	_, s, h, pg, admin := dbFixture(t)
	ctx := context.Background()
	m, err := s.CreateDatabase(ctx, Database{AssetID: pg.AssetID, Engine: tunnel.EngineMSSQL, Name: "Sales",
		ConfigPath: "/etc/argus/mssql.conf"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/databases/" + m.ID
	if w := do(t, h, http.MethodGet, base+"/backups", "admin-token", ""); w.Code != http.StatusOK {
		t.Fatalf("backups: %d %s", w.Code, w.Body)
	}
	// A schedule saves with test restores off, and refuses turning them on.
	sched := `{"enabled":true,"every":"daily","atHour":2,"atMinute":0,"weekday":0,"destination":"server","keepLast":7,"keepDays":0`
	if w := do(t, h, http.MethodPut, base+"/backup-schedule", "admin-token", sched+`,"testEvery":"weekly"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("a test schedule on SQL Server: %d %s", w.Code, w.Body)
	}
	if w := do(t, h, http.MethodPut, base+"/backup-schedule", "admin-token", sched+`}`); w.Code != http.StatusOK {
		t.Fatalf("schedule: %d %s", w.Code, w.Body)
	}
	if got, _ := s.BackupSchedule(ctx, m.ID); !got.Enabled || got.TestEvery != "off" {
		t.Fatalf("saved schedule: %+v", got)
	}
	b := finishedBackup(t, s, m.ID, admin, time.Now().Add(-time.Hour), false)
	if w := do(t, h, http.MethodPost, base+"/backups/"+b.ID+"/test", "admin-token", `{}`); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "test restores are for Postgres") {
		t.Fatalf("a test restore on SQL Server: %d %s", w.Code, w.Body)
	}
	// SQL Server names: mixed case is a name, a system database is not.
	if _, err := s.CreateRestore(ctx, DatabaseRestore{BackupID: b.ID, DatabaseID: m.ID, Mode: tunnel.RestoreNew,
		NewName: "Sales_Copy", RequestedBy: admin, State: "running"}); err != nil {
		t.Fatalf("a SQL Server name: %v", err)
	}
	if _, err := s.CreateRestore(ctx, DatabaseRestore{BackupID: b.ID, DatabaseID: m.ID, Mode: tunnel.RestoreNew,
		NewName: "msdb", RequestedBy: admin, State: "running"}); err == nil {
		t.Fatal("restored into msdb")
	}
	// A Redis database has no backups.
	r, err := s.CreateDatabase(ctx, Database{AssetID: pg.AssetID, Engine: tunnel.EngineRedis, Name: "0"}, admin)
	if err == nil {
		if w := do(t, h, http.MethodGet, "/api/v1/databases/"+r.ID+"/backups", "admin-token", ""); w.Code != http.StatusBadRequest {
			t.Fatalf("redis backups: %d", w.Code)
		}
	}
}

// SQL Server has chains too: its own BACKUP DATABASE, WITH DIFFERENTIAL,
// and BACKUP LOG for incrementals, in the native format, never physical.
func TestMSSQLChainsArePlanned(t *testing.T) {
	a, s, h, pg, admin := dbFixture(t)
	ctx := context.Background()
	m, err := s.CreateDatabase(ctx, Database{AssetID: pg.AssetID, Engine: tunnel.EngineMSSQL, Name: "Orders",
		ConfigPath: "/etc/argus/mssql.conf"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/databases/" + m.ID
	// A schedule with incrementals is taken; its fulls are native.
	sched := `{"enabled":true,"every":"weekly","atHour":2,"atMinute":0,"weekday":0,"destination":"server","keepLast":2,"keepDays":0,` +
		`"incrEvery":"daily","incrHour":2,"incrMinute":0}`
	if w := do(t, h, http.MethodPut, base+"/backup-schedule", "admin-token", sched); w.Code != http.StatusOK {
		t.Fatalf("a chain schedule on SQL Server: %d %s", w.Code, w.Body)
	}
	got, _ := s.BackupSchedule(ctx, m.ID)
	if !got.Chains() || !got.TakesLog() || got.FullPlan(m.Engine).Format != tunnel.BackupFormatNative {
		t.Fatalf("saved schedule: %+v", got)
	}
	// Nothing to build on yet: a native full, saying why.
	p := a.planBackup(ctx, m, BackupPlan{Kind: tunnel.BackupKindIncremental})
	if p.Kind != tunnel.BackupKindFull || p.Format != tunnel.BackupFormatNative || !strings.Contains(p.Note, "SQL Server's backup chain") {
		t.Fatalf("first incremental: %+v", p)
	}
	// A copy-only full is not a base; a native one is.
	logical := finishedBackup(t, s, m.ID, admin, time.Now().Add(-2*time.Hour), false)
	if p = a.planBackup(ctx, m, BackupPlan{Kind: tunnel.BackupKindDifferential}); p.Kind != tunnel.BackupKindFull {
		t.Fatalf("a differential on a copy-only full %s: %+v", logical.ID, p)
	}
	nb, err := s.StartBackupPlan(ctx, m.ID, admin, "", "server", BackupPlan{Kind: tunnel.BackupKindFull, Format: tunnel.BackupFormatNative})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinishBackup(ctx, nb.ID, tunnel.BackupResult{OK: true, Bytes: 10, SHA256: "ab", LocalPath: "/x/" + nb.ID,
		WrappedKey: "w.e", KeyID: "k", Kind: tunnel.BackupKindFull, Format: tunnel.BackupFormatNative}, "", "16.0"); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{tunnel.BackupKindDifferential, tunnel.BackupKindIncremental} {
		if p = a.planBackup(ctx, m, BackupPlan{Kind: kind}); p.Kind != kind || p.Format != tunnel.BackupFormatNative || p.BaseID != nb.ID {
			t.Fatalf("%s: %+v, want on %s", kind, p, nb.ID)
		}
	}
	// A whole-server backup is Postgres's.
	if w := do(t, h, http.MethodPost, base+"/backups", "admin-token", `{"kind":"full","format":"physical"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("a physical backup of SQL Server: %d %s", w.Code, w.Body)
	}
	// And a native one is SQL Server's.
	if w := do(t, h, http.MethodPost, "/api/v1/databases/"+pg.ID+"/backups", "admin-token", `{"kind":"full","format":"native"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("a native backup of Postgres: %d %s", w.Code, w.Body)
	}
}
