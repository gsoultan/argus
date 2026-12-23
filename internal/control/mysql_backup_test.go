package control

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// MySQL databases are backed up through the same routes: full backups with
// mysqldump and incrementals of the binary log between them, restored into
// a new database or over this one (the agent keeps a copy, since MySQL
// cannot rename a database); no test restores yet.
func TestMySQLBackupRoutes(t *testing.T) {
	_, s, h, pg, admin := dbFixture(t)
	ctx := context.Background()
	m, err := s.CreateDatabase(ctx, Database{AssetID: pg.AssetID, Engine: tunnel.EngineMySQL, Name: "Shop", Host: "127.0.0.1", Port: 3306}, admin)
	if err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/databases/" + m.ID
	if w := do(t, h, http.MethodGet, base+"/backups", "admin-token", ""); w.Code != http.StatusOK {
		t.Fatalf("backups: %d %s", w.Code, w.Body)
	}
	sched := `{"enabled":true,"every":"daily","atHour":2,"atMinute":0,"weekday":0,"destination":"server","keepLast":7,"keepDays":0`
	if w := do(t, h, http.MethodPut, base+"/backup-schedule", "admin-token", sched+`}`); w.Code != http.StatusOK {
		t.Fatalf("schedule: %d %s", w.Code, w.Body)
	}
	// Incrementals copy the binary log since the last backup; they used to
	// be refused.
	if w := do(t, h, http.MethodPut, base+"/backup-schedule", "admin-token", sched+`,"incrEvery":"daily"}`); w.Code != http.StatusOK {
		t.Fatalf("incrementals on MySQL: %d %s", w.Code, w.Body)
	}
	if w := do(t, h, http.MethodPost, base+"/backups", "admin-token", `{"kind":"full","format":"physical"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("a physical backup of MySQL: %d %s", w.Code, w.Body)
	}
	if p := (&API{store: s}).planBackup(ctx, m, BackupPlan{Kind: tunnel.BackupKindIncremental}); p.Kind != tunnel.BackupKindFull ||
		p.Format != tunnel.BackupFormatNative || !strings.Contains(p.Note, "binary log position") {
		// Nothing to build on yet: a full that keeps its position.
		t.Fatalf("the first incremental of MySQL: %+v", p)
	}
	b := finishedBackup(t, s, m.ID, admin, time.Now().Add(-time.Hour), false)
	// Test restores were Postgres only; they go to the agent now, which is
	// not connected here.
	if w := do(t, h, http.MethodPost, base+"/backups/"+b.ID+"/test", "admin-token", `{}`); !strings.Contains(w.Body.String(), "not connected") {
		t.Fatalf("a test restore of MySQL: %d %s", w.Code, w.Body)
	}
	if w := do(t, h, http.MethodPost, base+"/backups/"+b.ID+"/restore", "admin-token",
		`{"mode":"replace","confirm":"Shop","reason":"roll back the import"}`); !strings.Contains(w.Body.String(), "not connected") {
		// It used to be refused: MySQL cannot rename a database, and the
		// agent could not keep the one replaced. It copies it now, so the
		// route goes on to the agent, which is not connected here.
		t.Fatalf("a MySQL replace: %d %s", w.Code, w.Body)
	}
	// MySQL's names: mixed case is a name, a system schema is not.
	if _, err := s.CreateRestore(ctx, DatabaseRestore{BackupID: b.ID, DatabaseID: m.ID, Mode: tunnel.RestoreNew,
		NewName: "Shop_Copy", RequestedBy: admin, State: "running"}); err != nil {
		t.Fatalf("a MySQL name: %v", err)
	}
	if _, err := s.CreateRestore(ctx, DatabaseRestore{BackupID: b.ID, DatabaseID: m.ID, Mode: tunnel.RestoreNew,
		NewName: "mysql", RequestedBy: admin, State: "running"}); err == nil {
		t.Fatal("restored into mysql")
	}
}
