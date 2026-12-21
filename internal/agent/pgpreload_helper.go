package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus"
)

/*
The helper's half of extension.setup (the agent's is pgpreload.go): reading
shared_preload_libraries as it runs now and as the next start will read it,
and adding a library to it. Both are a superuser's: the running value is
hidden from roles without pg_read_all_settings, and pg_file_settings and
ALTER SYSTEM need a superuser.
*/

// PGPreload is where an extension's library stands.
type PGPreload struct {
	Library string `json:"library"`
	// Running is shared_preload_libraries as Postgres loaded it at start;
	// Configured is what the configuration files say now, which the next
	// start loads.
	Running    []string `json:"running"`
	Configured []string `json:"configured"`
	// Loaded is the library is in Running: the extension works. Listed is
	// it is in Configured: it will after a restart.
	Loaded bool `json:"loaded"`
	Listed bool `json:"listed"`
	// Changed is this setup added it.
	Changed bool `json:"changed,omitempty"`
	// Clients are the connections a restart would end.
	Clients int `json:"clients"`
	PID     int `json:"pid,omitempty"`
}

// preloadNow reads shared_preload_libraries for lib.
func preloadNow(ctx context.Context, conn *caduceus.Conn, lib string) (PGPreload, error) {
	p := PGPreload{Library: lib}
	running, err := showText(ctx, conn, "SHOW shared_preload_libraries")
	if err != nil {
		return p, err
	}
	// The last line the files set it on wins; none means the running value
	// came from the default, and so will the next.
	configured, err := showText(ctx, conn, "SELECT setting FROM pg_file_settings "+
		"WHERE name = 'shared_preload_libraries' ORDER BY seqno DESC LIMIT 1")
	if err != nil {
		return p, err
	}
	r := pgRead(ctx, conn, "SELECT count(*) FROM pg_file_settings WHERE name = 'shared_preload_libraries'", nil)
	if r.Err != nil {
		return p, r.Err
	}
	if len(r.Rows) == 1 && string(r.Rows[0][0]) == "0" {
		configured = running
	}
	p.Running, p.Configured = tunnel.PGPreloadSplit(running), tunnel.PGPreloadSplit(configured)
	p.Loaded, p.Listed = tunnel.PGPreloadHas(p.Running, lib), tunnel.PGPreloadHas(p.Configured, lib)
	clients, err := showText(ctx, conn, "SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'client backend'")
	if err != nil {
		return p, err
	}
	p.Clients, _ = strconv.Atoi(clients)
	if data, err := showText(ctx, conn, "SHOW data_directory"); err == nil {
		if b, err := os.ReadFile(filepath.Join(data, "postmaster.pid")); err == nil {
			p.PID, _ = strconv.Atoi(strings.TrimSpace(strings.SplitN(string(b), "\n", 2)[0]))
		}
	}
	return p, nil
}

// preloadAdd adds lib to shared_preload_libraries, keeping every entry the
// files already give it, and reloads so pg_settings says a restart waits.
func preloadAdd(ctx context.Context, conn *caduceus.Conn, lib string) (PGPreload, error) {
	p, err := preloadNow(ctx, conn, lib)
	if err != nil || p.Listed {
		return p, err
	}
	if _, err := pgExec(ctx, conn, tunnel.PGPreloadSQL(tunnel.PGPreloadAdd(p.Configured, lib))); err != nil {
		return p, err
	}
	if _, err := pgExec(ctx, conn, "SELECT pg_reload_conf()"); err != nil {
		return p, err
	}
	after, err := preloadNow(ctx, conn, lib)
	after.Changed = true
	return after, err
}

// pgPreloadHelper answers extension.setup in the helper: the library added
// (or only read, for a preview), never the restart or the install, which are
// the agent's to sequence.
func pgPreloadHelper(ctx context.Context, conn *caduceus.Conn, op *tunnel.PGAdminOp) PGAdminResult {
	lib := tunnel.PGPreloadLibrary(op.Name)
	if lib == "" {
		return PGAdminResult{Error: op.Name + " does not need shared_preload_libraries"}
	}
	// Only a library the server has, named for an extension it can install.
	res := pgRead(ctx, conn, `SELECT 1 FROM pg_available_extensions WHERE name = $1`, [][]byte{[]byte(op.Name)})
	if res.Err != nil {
		return pgAdminFailed(res.Err, adminSQL{})
	}
	if len(res.Rows) == 0 {
		return PGAdminResult{Error: "no extension named " + op.Name + " is available on this server"}
	}
	read := preloadNow
	if !op.Preview {
		read = preloadAdd
	}
	p, err := read(ctx, conn, lib)
	if err != nil {
		return pgAdminFailed(err, adminSQL{})
	}
	b, _ := json.Marshal(p)
	return PGAdminResult{OK: true, Data: b}
}
