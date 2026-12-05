package tunnel

import (
	"strings"
	"testing"
)

// ClickHouse backups are BACKUP DATABASE fulls, restored into a new
// database; anything else is refused before the agent touches the server.
func TestClickHouseBackupGrants(t *testing.T) {
	priv, err := DeriveBackupKey(strings.Repeat("ab", 32), "default")
	if err != nil {
		t.Fatal(err)
	}
	pub := EncodeBackupPublicKey(priv.PublicKey())
	base := func(job string) *GrantBackup {
		return &GrantBackup{Job: job, Engine: EngineClickHouse, ConfigPath: ClickHouseAdminFile, Name: "Events",
			Host: "127.0.0.1", Port: 9000, DatabaseID: "db-1", BackupID: "0f0f0f0f-0f0f-4f0f-8f0f-0f0f0f0f0f0f",
			PublicKey: pub, Destination: BackupDestServer}
	}
	for _, job := range []string{BackupJobCatalog, BackupJobDump, BackupJobPrune} {
		if err := base(job).Validate(); err != nil {
			t.Fatalf("%s: %v", job, err)
		}
	}
	r := base(BackupJobRestore)
	r.BackupID, r.DataKey, r.SHA256 = "0f0f0f0f-0f0f-4f0f-8f0f-0f0f0f0f0f0f", "k", strings.Repeat("a", 64)
	r.Restore = &GrantRestore{Mode: RestoreNew, NewName: "Events copy", Source: "local"}
	if err := r.Validate(); err != nil {
		t.Fatalf("restore into a new database: %v", err)
	}
	for _, c := range []struct {
		f    func(*GrantBackup)
		want string
	}{
		{func(b *GrantBackup) { b.Kind = BackupKindIncremental }, "full backups only"},
		{func(b *GrantBackup) { b.Format = BackupFormatPhysical }, "full backups only"},
		{func(b *GrantBackup) { b.Job = BackupJobDrop }, "ClickHouse has no drop job"},
		{func(b *GrantBackup) { b.Job = BackupJobCDC }, "ClickHouse has no cdc job"},
		{func(b *GrantBackup) { b.Restore = &GrantRestore{Mode: RestoreReplace} }, "into a new database"},
		{func(b *GrantBackup) { b.ConfigPath = "/etc/shadow" }, "not an admin file"},
		{func(b *GrantBackup) { b.Name = "system" }, "not a database name"},
		{func(b *GrantBackup) { b.Name = "a.b" }, "not a database name"},
	} {
		b := base(BackupJobDump)
		c.f(b)
		if err := b.Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v, want %q", err, c.want)
		}
	}
}
