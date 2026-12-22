package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The agent's half of Sign-in rules (the helper's is pghba_helper.go): it
answers hba and hba.set for a DBA session on a Postgres on this server.
A change is recorded, with the approval it runs under, before the helper
touches the file; a change that lets a machine off this server in with no
password runs only under an approval, whatever the database's rules.
*/

// hba answers hba and hba.set.
func (s *pgSession) hba(ctx context.Context, req tunnel.PGRequest) error {
	op := req.Admin
	fail := func(msg string) error {
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: msg})
	}
	if !s.localPG() {
		return fail(errNotLocalHBA.Error())
	}
	call := func(ctx context.Context) PGAdminResult {
		return s.admin(ctx, PGAdminRequest{Op: "admin", Database: s.db.Name, Socket: socketDir(s.db),
			Port: s.db.Port, AdminUser: s.cfg.AdminUser, Role: s.g.Principal, Owner: s.g.Email, Admin: op})
	}
	actx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if op.Kind == tunnel.AdminHBA {
		res := call(actx)
		if !res.OK {
			return fail(orElse(res.Error, "could not read pg_hba.conf"))
		}
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: res.Data})
	}
	if err := tunnel.ValidatePGHBA(op); err != nil {
		return fail(err.Error())
	}
	text := tunnel.PGHBAText(*op)
	if op.Preview {
		b, _ := json.Marshal(PGAdminDone{SQL: text})
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b})
	}
	if !tunnel.RecordedTextFits(text) {
		return fail(tunnel.ErrRecordTooLong.Error())
	}
	if tunnel.PGHBAAlwaysApproval(op) && req.Approval == "" {
		return fail("a rule that lets machines off this server in with no password (" +
			strings.Join(tunnel.HBATrustOffServer(op.HBA.Rules), "; ") + ") runs once someone else approves it")
	}
	// Recorded before anything runs. No record, no change.
	if err := s.record(tunnel.PGRecord{Kind: "admin", Request: req.ID, SQL: text, Approval: req.Approval}); err != nil {
		return fmt.Errorf("the recording failed: %w", err)
	}
	start := time.Now()
	res := call(actx)
	elapsed := time.Since(start).Milliseconds()
	if !res.OK {
		msg := orElse(res.Error, "pg_hba.conf could not be changed")
		if rerr := s.record(tunnel.PGRecord{Kind: "error", Request: req.ID, Error: msg, MS: elapsed}); rerr != nil {
			return rerr
		}
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: msg, MS: elapsed})
	}
	if rerr := s.record(tunnel.PGRecord{Kind: "done", Request: req.ID, Tag: "PG_HBA", MS: elapsed}); rerr != nil {
		return rerr
	}
	return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: res.Data, Tag: "PG_HBA", MS: elapsed})
}

func orElse(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

var errNotLocalHBA = errors.New("this Postgres is on another server; change its pg_hba.conf there, on its own agent")
