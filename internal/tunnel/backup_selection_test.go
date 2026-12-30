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

func TestExceptSelection(t *testing.T) {
	logs, cache := BackupObject{Schema: "app", Name: "logs"}, BackupObject{Schema: "app", Name: "cache"}
	s := &BackupSelection{ExcludeTables: []BackupObject{logs, logs}, ExcludeData: []BackupObject{cache, logs}}
	if s.Empty() || !s.Except() || !s.Whole("anything") {
		t.Fatalf("leaving tables out is a selection of everything else: %+v", s)
	}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	n := s.Normal()
	// A table left out has no rows to leave out, and repeats go.
	if len(n.ExcludeTables) != 1 || len(n.ExcludeData) != 1 || n.ExcludeData[0] != cache {
		t.Fatalf("normal: %+v", n)
	}
	if got := n.Describe(); got != "everything but 1 table, 1 table without rows" {
		t.Fatalf("describe: %q", got)
	}
	if got := (&BackupSelection{ExcludeData: []BackupObject{cache}}).Describe(); got != "everything, 1 table without rows" {
		t.Fatalf("describe: %q", got)
	}
}

// Picking and leaving out would each say what the backup holds, and could
// disagree; a selection is one or the other.
func TestSelectionRefusesPickingAndLeavingOut(t *testing.T) {
	s := &BackupSelection{Schemas: []string{"app"}, ExcludeTables: []BackupObject{{Schema: "app", Name: "logs"}}}
	if err := s.Validate(); err == nil {
		t.Fatal("a selection that picks and leaves out was accepted")
	}
	if s.Except() {
		t.Fatal("a selection that picks is not everything but")
	}
	bad := &BackupSelection{ExcludeTables: []BackupObject{{Schema: "app", Name: "a\nb"}}}
	if err := bad.Validate(); err == nil {
		t.Fatal("a table name with a newline was accepted")
	}
}
