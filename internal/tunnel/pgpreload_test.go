package tunnel

import (
	"slices"
	"strings"
	"testing"
)

func TestPGPreloadSplit(t *testing.T) {
	for in, want := range map[string][]string{
		"":                               nil,
		"pg_stat_statements":             {"pg_stat_statements"},
		"auto_explain, pg_cron":          {"auto_explain", "pg_cron"},
		` "odd,name" , $libdir/pgaudit `: {"odd,name", "$libdir/pgaudit"},
		`"a""b",c`:                       {`a"b`, "c"},
	} {
		if got := PGPreloadSplit(in); !slices.Equal(got, want) {
			t.Errorf("PGPreloadSplit(%q) = %q, want %q", in, got, want)
		}
	}
}

// The bug this exists for: installing pg_stat_statements from Extensions
// ran CREATE EXTENSION and stopped, so every read of it failed with "must be
// loaded via shared_preload_libraries". Adding the library must keep what
// the server already preloads, in its place.
func TestPGPreloadAddKeepsWhatIsThere(t *testing.T) {
	got := PGPreloadAdd([]string{"auto_explain", "timescaledb"}, "pg_stat_statements")
	if !slices.Equal(got, []string{"auto_explain", "timescaledb", "pg_stat_statements"}) {
		t.Fatalf("added: %q", got)
	}
	if got := PGPreloadAdd([]string{"$libdir/pg_stat_statements.so"}, "pg_stat_statements"); len(got) != 1 {
		t.Fatalf("a path to the library counts as having it: %q", got)
	}
	if got := PGPreloadAdd([]string{"pg_stat_statements"}, "citus"); got[0] != "citus" {
		t.Fatalf("citus loads first: %q", got)
	}
}

// One literal per entry: a single 'a,b' is one library called a,b.
func TestPGPreloadSQL(t *testing.T) {
	if got := PGPreloadSQL([]string{"auto_explain", "pg_stat_statements"}); got != "ALTER SYSTEM SET shared_preload_libraries = 'auto_explain', 'pg_stat_statements'" {
		t.Fatal(got)
	}
	if got := PGPreloadSQL([]string{"o'dd"}); !strings.Contains(got, "'o''dd'") {
		t.Fatal(got)
	}
}

func TestPGExtensionSetupText(t *testing.T) {
	op := &PGAdminOp{Kind: AdminExtensionSetup, Name: "pg_stat_statements", Schema: "public", Restart: true}
	got, err := PGExtensionSetupText(op)
	if err != nil {
		t.Fatal(err)
	}
	want := "ADD pg_stat_statements TO shared_preload_libraries (ALTER SYSTEM, keeping what is there);\n" +
		"SELECT pg_reload_conf();\nRESTART POSTGRES;\nCREATE EXTENSION IF NOT EXISTS \"pg_stat_statements\" SCHEMA \"public\""
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	op.Restart = false
	if got, _ := PGExtensionSetupText(op); strings.Contains(got, "RESTART") {
		t.Fatalf("no restart was asked for: %s", got)
	}
	// Only a library Argus knows an extension needs: nothing else is ever
	// written into shared_preload_libraries.
	for _, name := range []string{"pgcrypto", "../../tmp/evil", ""} {
		if _, err := PGExtensionSetupText(&PGAdminOp{Kind: AdminExtensionSetup, Name: name}); err == nil {
			t.Errorf("%q was accepted", name)
		}
	}
	if _, err := PGExtensionSetupText(&PGAdminOp{Kind: AdminExtensionSetup, Name: "pg_cron", Version: "1'; DROP"}); err == nil {
		t.Error("a version that is not one was accepted")
	}
}
