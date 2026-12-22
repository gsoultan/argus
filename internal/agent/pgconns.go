package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gsoultan/caduceus/wire"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The agent's half of the connection operations (see tunnel/pgconns.go; the
helper's half is pgconns_helper.go). Reading needs nothing recorded; ending
connections and keeping slots are recorded as one admin line before the
helper runs them, and a restart, when the person asked for one, is the
agent's to do as root, as for extension.setup and network.set.

These are the only operations a session opened on a full server can run
(see mayOpenFull below).
*/

func (s *pgSession) helperConns(ctx context.Context, op tunnel.PGAdminOp) (tunnel.PGConns, error) {
	res := s.admin(ctx, PGAdminRequest{Op: "admin", Database: s.db.Name, Socket: socketDir(s.db),
		Port: s.db.Port, AdminUser: s.cfg.AdminUser, Role: s.g.Principal, Owner: s.g.Email, Admin: &op})
	var out tunnel.PGConns
	if !res.OK {
		if res.Error == "" {
			res.Error = "could not read the server's connections"
		}
		return out, &pgHelperError{res}
	}
	err := json.Unmarshal(res.Data, &out)
	return out, err
}

// pgHelperError keeps the helper's code and detail for the answer.
type pgHelperError struct{ r PGAdminResult }

func (e *pgHelperError) Error() string { return e.r.Error }

// connections answers the connection operations.
func (s *pgSession) connections(ctx context.Context, req tunnel.PGRequest) error {
	op := *req.Admin
	fail := func(err error) error {
		a := tunnel.PGAnswer{ID: req.ID, Type: "error", Error: err.Error()}
		var he *pgHelperError
		if errors.As(err, &he) {
			a.Code, a.Detail, a.Hint = he.r.Code, he.r.Detail, he.r.Hint
		}
		return s.send(a)
	}
	text, err := tunnel.PGConnsText(&op)
	if err != nil {
		return fail(err)
	}
	if !s.localPG() || s.pooled {
		return fail(errors.New("connections are read and ended on Postgres's own server, as its postgres account, " +
			"and this database is not one the agent there reaches directly"))
	}
	actx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	if op.Preview || !tunnel.PGConnsMutates(&op) {
		out, err := s.helperConns(actx, op)
		if err != nil {
			return fail(err)
		}
		out.Service = serviceOf(out.PID, "postgresql")
		b, _ := json.Marshal(out)
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b})
	}

	// Recorded before anything runs. No record, no change.
	if err := s.record(tunnel.PGRecord{Kind: "admin", Request: req.ID, SQL: text, Approval: req.Approval}); err != nil {
		return fmt.Errorf("the recording failed: %w", err)
	}
	start := time.Now()
	ms := func() int64 { return time.Since(start).Milliseconds() }
	out, err := s.helperConns(actx, op)
	if err != nil {
		rec := tunnel.PGRecord{Kind: "error", Request: req.ID, Error: err.Error(), MS: ms()}
		var he *pgHelperError
		if errors.As(err, &he) {
			rec.Code = he.r.Code
		}
		if rerr := s.record(rec); rerr != nil {
			return rerr
		}
		return fail(err)
	}
	out.Service, out.SQL = serviceOf(out.PID, "postgresql"), text

	tag := "END CONNECTIONS"
	if op.Kind == tunnel.AdminConnsReserve {
		tag = "KEEP CONNECTIONS"
		if op.Restart && out.PendingRestart {
			if out.Service == "" {
				out.RestartError = "Argus found no systemd service for Postgres here; restart it on the server"
			} else if err := s.cfg.restart()(actx, out.Service); err != nil {
				out.RestartError = err.Error()
			} else {
				out.Restarted = true
			}
		}
		if out.Restarted {
			// The restart ended every connection, this session's own too;
			// the helper's next one waits until Postgres answers again.
			read := tunnel.PGAdminOp{Kind: tunnel.AdminConns}
			for range 60 {
				if again, err := s.helperConns(actx, read); err == nil {
					again.SQL, again.Service, again.Restarted = out.SQL, out.Service, true
					out = again
					break
				}
				time.Sleep(500 * time.Millisecond)
			}
		}
	}
	rec := tunnel.PGRecord{Kind: "done", Request: req.ID, Tag: tag, MS: ms()}
	if out.RestartError != "" {
		rec = tunnel.PGRecord{Kind: "error", Request: req.ID, Error: "Postgres was not restarted: " + out.RestartError, MS: ms()}
	}
	if err := s.record(rec); err != nil {
		return err
	}
	b, _ := json.Marshal(out)
	return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b, Tag: tag, MS: ms()})
}

/* ── A session on a full server ─────────────────────────────────────────── */

// errPGFull is Postgres refusing the session's own connection because only
// reserved slots are left. It says so, rather than blaming pg_hba.conf as
// any other refusal does, and says what gets the person in.
type errPGFull struct {
	role string
	err  error
}

func (e *errPGFull) Error() string {
	return "Postgres on this server has no connections left for " + e.role + " (SQLSTATE " + tunnel.PGFullCode + "): " +
		"every slot it allows is taken, and the last few are kept for superusers. " +
		"Someone with DBA access to this database can still open it in Argus, for Connections only, " +
		"to see what holds the slots and end what should go; keeping slots for Argus there (Postgres 16 and later) stops this happening again"
}

func (e *errPGFull) Unwrap() error { return e.err }

// pgFull says err is Postgres refusing a connection for want of a slot.
func pgFull(err error) bool {
	var we *wire.Error
	return errors.As(err, &we) && we.Code == tunnel.PGFullCode
}

// mayOpenFull says this session may open on a full server: at DBA, the level
// the connection operations are for, on Postgres the agent's helper reaches
// on this server.
func (s *pgSession) mayOpenFull() bool {
	return s.db.Level == tunnel.LevelDBA && s.localPG() && s.poolDB == ""
}

// pgFullOnly is what a session opened on a full server answers anything but
// the connection operations with.
const pgFullOnly = "Postgres on this server has no connections left, so this session opened for Connections only: " +
	"end what holds the slots there, then open the database again"

// pgFullAllows says a session with no connection of its own may run req.
func pgFullAllows(req tunnel.PGRequest) bool {
	return req.Op == "admin" && req.Admin != nil && tunnel.PGConnsKind(req.Admin.Kind)
}
