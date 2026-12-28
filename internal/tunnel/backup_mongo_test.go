package tunnel

import (
	"strings"
	"testing"
)

// MongoDB backups used to be refused outright ("MongoDB backups are not in
// Argus"). A full backup, a restore into a new database, a test restore and
// its drop pass now; what Argus does not do for MongoDB still does not.
func TestMongoBackupGrants(t *testing.T) {
	id, sum := "0f0f0f0f-0f0f-4f0f-8f0f-0f0f0f0f0f0f", strings.Repeat("a", 64)
	priv, err := DeriveBackupKey(strings.Repeat("ab", 32), "default")
	if err != nil {
		t.Fatal(err)
	}
	pub := EncodeBackupPublicKey(priv.PublicKey())
	base := func(job string) *GrantBackup {
		return &GrantBackup{Job: job, Engine: EngineMongoDB, Name: "shop", Host: "127.0.0.1", Port: 27017, DatabaseID: "db-1",
			BackupID: id, DataKey: "k", SHA256: sum, PublicKey: pub}
	}
	ok := map[string]*GrantBackup{
		"dump":    func() *GrantBackup { b := base(BackupJobDump); b.Destination = BackupDestBoth; return b }(),
		"catalog": base(BackupJobCatalog),
		"restore": func() *GrantBackup {
			b := base(BackupJobRestore)
			b.Restore = &GrantRestore{Mode: RestoreNew, NewName: "shop_copy", Source: "local"}
			return b
		}(),
		"test": func() *GrantBackup {
			b := base(BackupJobTest)
			b.Test = &GrantTest{Scratch: "argus_test_0000abcd", Source: "local"}
			return b
		}(),
		"drop-test": func() *GrantBackup {
			b := base(BackupJobDropTest)
			b.Kept = "argus_test_0000abcd"
			return b
		}(),
	}
	for name, b := range ok {
		if err := b.Validate(); err != nil {
			t.Errorf("%s refused: %v", name, err)
		}
	}
	refused := map[string]*GrantBackup{
		"a differential": func() *GrantBackup { b := base(BackupJobDump); b.Kind = BackupKindDifferential; return b }(),
		"a whole server": func() *GrantBackup { b := base(BackupJobDump); b.Format = BackupFormatPhysical; return b }(),
		"a replace": func() *GrantBackup {
			b := base(BackupJobRestore)
			b.Restore = &GrantRestore{Mode: RestoreReplace, Source: "local"}
			return b
		}(),
		"checks of its own": func() *GrantBackup {
			b := base(BackupJobTest)
			b.Test = &GrantTest{Scratch: "argus_test_0000abcd", Source: "local"}
			b.Checks = []TestCheck{{Name: "x", SQL: "SELECT 1"}}
			return b
		}(),
		"a drop of the live database": func() *GrantBackup { b := base(BackupJobDropTest); b.Kept = "shop"; return b }(),
		"a system database":           func() *GrantBackup { b := base(BackupJobDump); b.Name = "admin"; return b }(),
		"another server":              func() *GrantBackup { b := base(BackupJobDump); b.Host = "10.0.0.9"; return b }(),
		"an undo":                     base(BackupJobUndo),
	}
	for name, b := range refused {
		if err := b.Validate(); err == nil {
			t.Errorf("%s passed", name)
		}
	}
}
