package tunnel

import (
	"strings"
	"testing"
)

func TestSelectionIsForPostgresLogicalFullsAndNewDatabases(t *testing.T) {
	sel := &BackupSelection{Schemas: []string{"app"}}
	dump := func(mut func(b *GrantBackup)) error {
		b := &GrantBackup{Job: BackupJobDump, BackupID: "0f0f0f0f-0f0f-4f0f-8f0f-0f0f0f0f0f0f", Name: "orders",
			Host: "/var/run/postgresql", Port: 5432, Destination: BackupDestServer, Selection: sel}
		mut(b)
		return b.validateSelection()
	}
	if err := dump(func(*GrantBackup) {}); err != nil {
		t.Fatalf("a logical full: %v", err)
	}
	for what, mut := range map[string]func(b *GrantBackup){
		"physical": func(b *GrantBackup) { b.Format = BackupFormatPhysical },
		"incr":     func(b *GrantBackup) { b.Kind = BackupKindIncremental },
		"mysql":    func(b *GrantBackup) { b.Engine = EngineMySQL },
		"restore":  func(b *GrantBackup) { b.Job = BackupJobRestore },
		"a bad name": func(b *GrantBackup) {
			b.Selection = &BackupSelection{Tables: []BackupObject{{Schema: "app", Name: ""}}}
		},
		"no args": func(b *GrantBackup) {
			b.Selection = &BackupSelection{Functions: []BackupObject{{Schema: "app", Name: "add"}}}
		},
	} {
		if err := dump(mut); err == nil {
			t.Errorf("%s: allowed", what)
		}
	}
	r := &GrantBackup{Job: BackupJobRestore, Keep: []int{1, 2}, Restore: &GrantRestore{Mode: RestoreReplace}}
	if err := r.validateSelection(); err == nil || !strings.Contains(err.Error(), "new database") {
		t.Fatalf("a replace of a selective backup: %v", err)
	}
	r.Restore.Mode = RestoreNew
	if err := r.validateSelection(); err != nil {
		t.Fatal(err)
	}
}

func TestSelectionNormalFoldsTablesIntoWholeSchemas(t *testing.T) {
	s := (&BackupSelection{
		Schemas: []string{"rpt", "rpt"},
		Tables:  []BackupObject{{"rpt", "daily"}, {"app", "orders"}, {"app", "orders"}},
	}).Normal()
	if len(s.Schemas) != 1 || len(s.Tables) != 1 || s.Tables[0].Name != "orders" {
		t.Fatalf("%+v", s)
	}
	if got := s.Describe(); got != "1 schema, 1 table" {
		t.Fatal(got)
	}
	if !slicesEq(s.Touched(), []string{"app", "rpt"}) {
		t.Fatal(s.Touched())
	}
}

func slicesEq(a, b []string) bool { return strings.Join(a, ",") == strings.Join(b, ",") }
