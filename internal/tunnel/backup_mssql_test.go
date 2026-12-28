package tunnel

import (
	"fmt"
	"strings"
	"testing"
)

func TestSQLServerBackupGrants(t *testing.T) {
	base := func(job string) *GrantBackup {
		return &GrantBackup{Job: job, Engine: EngineMSSQL, ConfigPath: MSSQLAdminFile, Name: "Sales DB",
			Host: "127.0.0.1", Port: 1433, DatabaseID: "db-1"}
	}
	if err := base(BackupJobCatalog).Validate(); err != nil {
		t.Fatalf("catalog: %v", err)
	}
	r := base(BackupJobRestore)
	r.BackupID, r.DataKey, r.SHA256 = "0f0f0f0f-0f0f-4f0f-8f0f-0f0f0f0f0f0f", "k", strings.Repeat("a", 64)
	r.Restore = &GrantRestore{Mode: RestoreNew, NewName: "Sales Copy", Source: "local"}
	if err := r.Validate(); err != nil {
		t.Fatalf("a mixed-case SQL Server name: %v", err)
	}
	for _, c := range []struct {
		f    func(*GrantBackup)
		want string
	}{
		// SQL Server test-restores now, but never runs an admin's checks:
		// there is no read-only transaction to hold them to.
		{func(b *GrantBackup) { b.Job = BackupJobChecks }, "SQL Server has no checks job"},
		{func(b *GrantBackup) {
			b.Job, b.BackupID, b.DataKey, b.SHA256 = BackupJobTest, "0f0f0f0f-0f0f-4f0f-8f0f-0f0f0f0f0f0f", "k", strings.Repeat("a", 64)
			b.Test = &GrantTest{Scratch: "argus_test_0000abcd", Source: "local"}
			b.Checks = []TestCheck{{Name: "x", SQL: "SELECT 1"}}
		}, "checks"},
		{func(b *GrantBackup) { b.ConfigPath = "/etc/shadow" }, "not an admin file"},
		{func(b *GrantBackup) { b.Name = "master" }, "not a database name"},
		{func(b *GrantBackup) { b.Engine = EngineRabbitMQ }, "backups are not for rabbitmq"},
		// Redis has maintenance jobs, and only those.
		{func(b *GrantBackup) { b.Engine = EngineRedis }, "Redis has no drop job"},
		{func(b *GrantBackup) { b.Engine = ""; b.ConfigPath = "/etc/argus/mssql.conf" }, "reads no admin file"},
	} {
		b := base(BackupJobDrop)
		b.Kept = "Sales DB" + KeptMarker + "x"
		c.f(b)
		if err := b.Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v, want %q", err, c.want)
		}
	}
	if !ValidBackupDBName(EnginePostgres, "sales") || ValidBackupDBName(EnginePostgres, "Sales") || !ValidBackupDBName(EngineMSSQL, "Sales") {
		t.Fatal("names")
	}
}

// A restore to a moment (STOPAT) is SQL Server's, from a chain that ends in
// a log backup, to a moment that has been.
// Verify and the corruption check are for every engine Argus backs up; a
// verify reads one backup and restores nothing, a corruption check reads the
// live database and nothing else.
func TestVerifyAndIntegrityGrants(t *testing.T) {
	id, sum := "0f0f0f0f-0f0f-4f0f-8f0f-0f0f0f0f0f0f", strings.Repeat("a", 64)
	for _, engine := range []string{EnginePostgres, EngineMySQL, EngineMSSQL, EngineClickHouse, EngineMongoDB} {
		base := func(job string) *GrantBackup {
			b := &GrantBackup{Job: job, Engine: engine, Name: "sales", Host: "127.0.0.1", Port: 5432, DatabaseID: "db-1"}
			switch engine {
			case EnginePostgres:
				b.Host, b.AdminUser = "/var/run/postgresql", "postgres"
			case EngineMSSQL:
				b.ConfigPath = MSSQLAdminFile
			}
			return b
		}
		v := base(BackupJobVerify)
		v.BackupID, v.DataKey, v.SHA256, v.Verify = id, "k", sum, &GrantVerify{Source: "stream"}
		if err := v.Validate(); err != nil {
			t.Fatalf("%s verify: %v", engine, err)
		}
		if err := base(BackupJobIntegrity).Validate(); err != nil {
			t.Fatalf("%s integrity: %v", engine, err)
		}
		for name, f := range map[string]func(*GrantBackup){
			"no source": func(b *GrantBackup) { b.Verify = nil },
			"a path":    func(b *GrantBackup) { b.Verify = &GrantVerify{Source: "/etc/shadow"} },
			"no hash":   func(b *GrantBackup) { b.SHA256 = "" },
			"a restore": func(b *GrantBackup) { b.Restore = &GrantRestore{Mode: RestoreNew, NewName: "x", Source: "local"} },
			"a test":    func(b *GrantBackup) { b.Test = &GrantTest{Scratch: "argus_test_0000abcd", Source: "local"} },
			"checks":    func(b *GrantBackup) { b.Checks = []TestCheck{{Name: "x", SQL: "SELECT 1"}} },
			"two backups": func(b *GrantBackup) {
				b.Parts = []GrantPart{{BackupID: id, DataKey: "k", SHA256: sum, Source: "local"}}
			},
		} {
			b := *v
			f(&b)
			if err := b.Validate(); err == nil {
				t.Errorf("%s verify with %s validated", engine, name)
			}
		}
		i := base(BackupJobIntegrity)
		i.Restore = &GrantRestore{Mode: RestoreNew, NewName: "x", Source: "local"}
		if err := i.Validate(); err == nil {
			t.Errorf("%s integrity with a restore validated", engine)
		}
	}
}

func TestRestoreStopAt(t *testing.T) {
	part := GrantPart{BackupID: "0f0f0f0f-0f0f-4f0f-8f0f-0f0f0f0f0f0f", DataKey: "k", SHA256: strings.Repeat("a", 64), Source: "local"}
	grant := func(engine, at string, parts int) *GrantBackup {
		b := &GrantBackup{Job: BackupJobRestore, Engine: engine, Name: "Sales", Host: "127.0.0.1", Port: 1433, DatabaseID: "db-1",
			BackupID: part.BackupID, DataKey: "k", SHA256: strings.Repeat("a", 64), Restore: &GrantRestore{Mode: RestoreNew, NewName: "Sales_at", Source: "local", StopAt: at}}
		if engine == EngineMSSQL {
			b.ConfigPath = MSSQLAdminFile
		}
		for i := range parts {
			p := part
			p.BackupID = strings.Replace(p.BackupID, "0f0f0f0f", fmt.Sprintf("0f0f0f%02d", i), 1)
			b.Parts = append(b.Parts, p)
			b.BackupID = p.BackupID
		}
		if parts > 0 {
			b.DataKey, b.SHA256 = "", ""
		}
		return b
	}
	if err := grant(EngineMSSQL, "2026-11-06T14:30:05Z", 2).Validate(); err != nil {
		t.Fatalf("a moment: %v", err)
	}
	for _, c := range []struct {
		b    *GrantBackup
		want string
	}{
		{grant(EngineMySQL, "2026-11-06T14:30:05Z", 0), "log backup after it"},
		{func() *GrantBackup {
			b := grant(EnginePostgres, "2026-11-06T14:30:05Z", 2)
			b.Name, b.Restore.NewName = "sales", "sales_at"
			return b
		}(), "only SQL Server and MySQL"},
		{grant(EngineMSSQL, "yesterday", 2), "not a moment"},
		{grant(EngineMSSQL, "2999-01-01T00:00:00Z", 2), "not happened yet"},
		{grant(EngineMSSQL, "2026-11-06T14:30:05Z", 1), "log backup after it"},
	} {
		if err := c.b.Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.b.Restore, err, c.want)
		}
	}
}
