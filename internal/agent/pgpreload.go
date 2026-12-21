package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The agent's half of extension.setup (see tunnel/pgpreload.go): the helper
adds the library to shared_preload_libraries as the postgres account, the
agent restarts Postgres's service as root when the person asked for it, and
the helper then installs the extension. The whole is recorded as one admin
line before any of it runs, and answers where each step got to, so the
console can say "waiting for a restart" rather than "installed".
*/

// PGExtensionSetup answers extension.setup.
type PGExtensionSetup struct {
	SQL     string    `json:"sql"`
	Preload PGPreload `json:"preload"`
	// Service is the systemd unit a restart goes through, "" when Argus
	// found none and the restart is the server's to do.
	Service      string `json:"service,omitempty"`
	Restarted    bool   `json:"restarted,omitempty"`
	RestartError string `json:"restartError,omitempty"`
	// Installed is CREATE EXTENSION ran (or it was there already);
	// InstallError is why it did not.
	Installed    bool   `json:"installed,omitempty"`
	InstallError string `json:"installError,omitempty"`
}

func (s *pgSession) helperPreload(ctx context.Context, op tunnel.PGAdminOp) (PGPreload, error) {
	res := s.admin(ctx, PGAdminRequest{Op: "admin", Database: s.db.Name, Socket: socketDir(s.db),
		Port: s.db.Port, AdminUser: s.cfg.AdminUser, Role: s.g.Principal, Owner: s.g.Email, Admin: &op})
	if !res.OK {
		if res.Error == "" {
			res.Error = "could not read shared_preload_libraries"
		}
		return PGPreload{}, errors.New(res.Error)
	}
	var p PGPreload
	err := json.Unmarshal(res.Data, &p)
	return p, err
}

// extensionSetup answers extension.setup: a preview of the plan and where
// the library stands, or the setup itself.
func (s *pgSession) extensionSetup(ctx context.Context, req tunnel.PGRequest) error {
	op := *req.Admin
	fail := func(msg string) error {
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: msg})
	}
	text, err := tunnel.PGExtensionSetupText(&op)
	if err != nil {
		return fail(err.Error())
	}
	if !s.localPG() || s.pooled {
		return fail("shared_preload_libraries is changed and Postgres restarted on its own server, and this database is not one the agent reaches locally; add " +
			op.Name + " to shared_preload_libraries there, restart Postgres, then install it here")
	}
	actx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	read := op
	read.Preview = true
	out := PGExtensionSetup{SQL: text}
	if op.Preview {
		p, err := s.helperPreload(actx, read)
		if err != nil {
			return fail(err.Error())
		}
		out.Preload, out.Service = p, serviceOf(p.PID, "postgresql")
		b, _ := json.Marshal(out)
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b})
	}

	// Recorded before anything runs. No record, no change.
	if err := s.record(tunnel.PGRecord{Kind: "admin", Request: req.ID, SQL: text, Approval: req.Approval}); err != nil {
		return fmt.Errorf("the recording failed: %w", err)
	}
	start := time.Now()
	ms := func() int64 { return time.Since(start).Milliseconds() }
	p, err := s.helperPreload(actx, op)
	if err != nil {
		msg := "adding " + op.Name + " to shared_preload_libraries failed: " + err.Error()
		if rerr := s.record(tunnel.PGRecord{Kind: "error", Request: req.ID, Error: msg, MS: ms()}); rerr != nil {
			return rerr
		}
		return fail(msg)
	}
	out.Preload, out.Service = p, serviceOf(p.PID, "postgresql")

	if !p.Loaded && op.Restart {
		switch {
		case out.Service == "":
			out.RestartError = "Argus found no systemd service for Postgres here; restart it on the server"
		default:
			if err := s.cfg.restart()(actx, out.Service); err != nil {
				out.RestartError = err.Error()
			} else {
				out.Restarted = true
			}
		}
	}
	if out.Restarted {
		// The restart ended every connection, this session's own too; the
		// helper's next one waits until Postgres answers again.
		for i := 0; i < 60; i++ {
			if again, err := s.helperPreload(actx, read); err == nil {
				out.Preload = again
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
	}

	create := tunnel.PGAdminOp{Kind: tunnel.AdminExtensionCreate, Name: op.Name, Schema: op.Schema,
		Version: op.Version, Cascade: op.Cascade}
	res := s.admin(actx, PGAdminRequest{Op: "admin", Database: s.db.Name, Socket: socketDir(s.db),
		Port: s.db.Port, AdminUser: s.cfg.AdminUser, Role: s.g.Principal, Owner: s.g.Email, Admin: &create})
	if res.OK {
		out.Installed = true
	} else {
		out.InstallError = res.Error
		if out.InstallError == "" {
			out.InstallError = "CREATE EXTENSION failed"
		}
		if !out.Preload.Loaded {
			out.InstallError += "; it installs once Postgres has restarted with " + p.Library + " loaded: set it up again then"
		}
	}

	rec := tunnel.PGRecord{Kind: "done", Request: req.ID, Tag: "EXTENSION SETUP", MS: ms()}
	switch {
	case out.RestartError != "":
		rec = tunnel.PGRecord{Kind: "error", Request: req.ID, Error: "Postgres was not restarted: " + out.RestartError, MS: ms()}
	case out.InstallError != "" && out.Preload.Loaded:
		rec = tunnel.PGRecord{Kind: "error", Request: req.ID, Code: res.Code, Error: out.InstallError, MS: ms()}
	}
	if err := s.record(rec); err != nil {
		return err
	}
	b, _ := json.Marshal(out)
	return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b, Tag: "EXTENSION SETUP", MS: ms()})
}
