package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus"
)

// PGSettingsDone answers settings.set: the statements, and the settings
// that take effect only once Postgres restarts.
type PGSettingsDone struct {
	SQL     string   `json:"sql"`
	Tag     string   `json:"tag,omitempty"`
	Restart []string `json:"restart,omitempty"`
}

// pgSettingsSet runs settings.set on conn, the postgres account's. ALTER
// SYSTEM cannot run in a transaction, so each is its own statement; when one
// is refused the ones before it are already in postgresql.auto.conf, and are
// reloaded so the server runs what its file says, and the error names them.
func pgSettingsSet(ctx context.Context, conn *caduceus.Conn, changes []tunnel.PGSettingChange, built adminSQL) PGAdminResult {
	alters := built.run[:len(built.run)-1]
	for i, s := range alters {
		if _, err := pgExec(ctx, conn, s); err != nil {
			r := pgAdminFailed(err, built)
			if i > 0 {
				_, _ = pgExec(ctx, conn, "SELECT pg_reload_conf()")
				var done []string
				for _, c := range changes[:i] {
					done = append(done, c.Name)
				}
				verb := "were"
				if i == 1 {
					verb = "was"
				}
				r.Error = fmt.Sprintf("%s (%s was refused; %s before it %s changed and reloaded)",
					r.Error, changes[i].Name, strings.Join(done, ", "), verb)
			}
			return r
		}
	}
	if _, err := pgExec(ctx, conn, "SELECT pg_reload_conf()"); err != nil {
		return pgAdminFailed(err, built)
	}
	// The reload is a signal; pending_restart is right once it is read.
	time.Sleep(300 * time.Millisecond)
	done := PGSettingsDone{SQL: built.text(), Tag: "ALTER SYSTEM"}
	names := make([]string, len(changes))
	for i, c := range changes {
		names[i] = c.Name
	}
	res := pgRead(ctx, conn, "SELECT name FROM pg_settings WHERE pending_restart AND name = ANY($1::text[]) ORDER BY name",
		[][]byte{[]byte("{" + strings.Join(names, ",") + "}")})
	if res.Err == nil {
		for _, row := range res.Rows {
			done.Restart = append(done.Restart, string(row[0]))
		}
	}
	b, err := json.Marshal(done)
	if err != nil {
		return PGAdminResult{Error: err.Error()}
	}
	return PGAdminResult{OK: true, SQL: built.text(), Data: b}
}
