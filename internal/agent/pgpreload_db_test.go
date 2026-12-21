//go:build !windows

package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// The bug this exists for: installing pg_stat_statements from Extensions ran
// CREATE EXTENSION and nothing else, so the extension looked installed while
// every read of it failed with "pg_stat_statements must be loaded via
// shared_preload_libraries", and the person had to finish the job in psql.
// extension.setup must leave it readable, keeping what the server already
// preloads, and must say when it is only waiting for a restart.
//
// Needs a Postgres this test may restart: ARGUS_TEST_PG_RESTART is the
// command that restarts it (pg_ctlcluster 16 main restart).
func TestPostgresExtensionSetupMakesPgStatStatementsWork(t *testing.T) {
	dsn, host, port, dbname := pgTest(t)
	restartCmd := os.Getenv("ARGUS_TEST_PG_RESTART")
	if restartCmd == "" {
		t.Skip("ARGUS_TEST_PG_RESTART is not set")
	}
	restart := func(context.Context, string) error {
		out, err := exec.Command("sh", "-c", restartCmd).CombinedOutput()
		if err != nil {
			t.Logf("restart: %s", out)
		}
		return err
	}
	// What the server preloads already must still be preloaded after.
	superExec(t, dsn, "DROP EXTENSION IF EXISTS pg_stat_statements",
		"ALTER SYSTEM SET shared_preload_libraries = 'auto_explain'")
	if err := restart(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		superTry(t, dsn, "DROP EXTENSION IF EXISTS pg_stat_statements", "ALTER SYSTEM RESET shared_preload_libraries")
		_ = restart(context.Background(), "")
	})
	oldSvc := serviceOf
	serviceOf = func(int, ...string) string { return "postgresql@16-main.service" }
	t.Cleanup(func() { serviceOf = oldSvc })

	session := func() (*pgSession, *bufStream) {
		rec, err := os.Create(filepath.Join(t.TempDir(), "rec"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { rec.Close() })
		st := &bufStream{}
		return &pgSession{cfg: PostgresConfig{Restart: restart}, admin: DSNAdmin(func(string) string { return dsn }),
			g:   tunnel.Grant{Host: "db-01", Email: "ana@corp.example", Principal: "ana_sari"},
			db:  tunnel.GrantDB{Name: dbname, Host: host, Port: port, Level: tunnel.LevelDBA},
			rec: rec, stream: st, log: slog.New(slog.DiscardHandler)}, st
	}
	setup := func(op tunnel.PGAdminOp) (PGExtensionSetup, []tunnel.PGRecord) {
		t.Helper()
		s, st := session()
		if err := s.extensionSetup(t.Context(), tunnel.PGRequest{ID: 1, Op: "admin", Admin: &op}); err != nil {
			t.Fatal(err)
		}
		ans, recs := answers(t, st)
		if len(ans) != 1 || ans[0].Type != "admin" {
			t.Fatalf("answers: %+v", ans)
		}
		var out PGExtensionSetup
		if err := json.Unmarshal(ans[0].Admin, &out); err != nil {
			t.Fatal(err)
		}
		return out, recs
	}

	// A preview reads where it stands and changes nothing.
	op := tunnel.PGAdminOp{Kind: tunnel.AdminExtensionSetup, Name: "pg_stat_statements", Preview: true}
	pre, recs := setup(op)
	if pre.Preload.Listed || pre.Preload.Loaded || pre.Service == "" || len(recs) != 0 {
		t.Fatalf("preview: %+v, records %+v", pre, recs)
	}

	// Without the restart: listed, installed, and waiting.
	op.Preview = false
	out, recs := setup(op)
	if !out.Preload.Listed || out.Preload.Loaded || out.Restarted || !out.Installed {
		t.Fatalf("without a restart: %+v", out)
	}
	if !strings.Contains(strings.Join(out.Preload.Configured, ","), "auto_explain") {
		t.Fatalf("what was preloaded before was dropped: %q", out.Preload.Configured)
	}
	if len(recs) != 2 || recs[0].Kind != "admin" || !strings.Contains(recs[0].SQL, "shared_preload_libraries") || recs[1].Kind != "done" {
		t.Fatalf("not recorded before it ran: %+v", recs)
	}

	// Again, with the restart: loaded, and readable.
	op.Restart = true
	out, recs = setup(op)
	if !out.Restarted || !out.Preload.Loaded || !out.Installed || out.RestartError != "" {
		t.Fatalf("with a restart: %+v", out)
	}
	if got := strings.Join(out.Preload.Running, ","); got != "auto_explain,pg_stat_statements" {
		t.Fatalf("running after the restart: %q", got)
	}
	if !strings.Contains(recs[0].SQL, "RESTART POSTGRES") {
		t.Fatalf("the restart is not in the recording: %+v", recs)
	}
	// The proof: a DBA session reads it, other roles' statements included.
	h := openPG(t, tunnel.LevelDBA, nil)
	defer h.close()
	if _, rows, final := h.run(2, "SELECT count(*) FROM pg_stat_statements", 0); final.Type != "done" || len(rows) != 1 {
		t.Fatalf("pg_stat_statements is still not readable: %+v", final)
	}
	if _, _, final := h.run(3, "SHOW shared_preload_libraries", 0); final.Type != "done" {
		t.Fatalf("the DBA level cannot read the setting the Performance panel checks: %+v", final)
	}
	// And the list says it works.
	a := h.admin(4, tunnel.PGAdminOp{Kind: tunnel.AdminExtensionList})
	var exts []PGExtension
	_ = json.Unmarshal(a.Admin, &exts)
	for _, e := range exts {
		if e.Name == "pg_stat_statements" && (e.Preload != "pg_stat_statements" || !e.Loaded || e.InstalledVersion == "") {
			t.Fatalf("the list: %+v", e)
		}
	}
}
