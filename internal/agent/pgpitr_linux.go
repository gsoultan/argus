//go:build linux

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// testPITR stands in for the pg-pitr helper in tests.
var testPITR func(context.Context, PITRRequest) PITRResult

// helperPITR runs `argus-agent pg-pitr` as the server's postgres account.
func (s *pgSession) helperPITR(ctx context.Context, req PITRRequest) PITRResult {
	if testPITR != nil {
		return testPITR(ctx, req)
	}
	user := s.cfg.AdminUser
	if user == "" {
		user = "postgres"
	}
	acct, err := lookupAccount(user)
	if err != nil {
		return PITRResult{Error: "this server has no " + user + " account to run point-in-time recovery as"}
	}
	in, _ := json.Marshal(req)
	var out bytes.Buffer
	err = runAs(ctx, helperRun{acct: acct, helper: s.cfg.Helper, spawn: s.cfg.Spawn, env: s.cfg.HelperEnv,
		args: []string{"pg-pitr"}, stdin: bytes.NewReader(in), stdout: &out, actor: s.g.Email, home: true})
	var res PITRResult
	if jerr := json.Unmarshal(out.Bytes(), &res); jerr != nil {
		if err == nil {
			err = errors.New("the helper's answer could not be read")
		}
		return PITRResult{Error: "point-in-time recovery: " + err.Error()}
	}
	return res
}

var pitrOps = map[string]string{
	tunnel.AdminPITRStatus: "status", tunnel.AdminPITREnable: "enable", tunnel.AdminPITRBase: "base",
	tunnel.AdminPITRRestore: "restore", tunnel.AdminPITRDrop: "drop",
}

// pitr answers the point-in-time operations. A change is recorded before it
// runs; the live server's data is never written by any of them.
func (s *pgSession) pitr(ctx context.Context, req tunnel.PGRequest) error {
	op := req.Admin
	fail := func(msg string) error {
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: msg})
	}
	if !s.localPG() || s.pooled {
		if op.Kind == tunnel.AdminPITRStatus {
			b, _ := json.Marshal(tunnel.PGPITR{Why: "point-in-time recovery runs on the database's own server, " +
				"and this session does not reach Postgres there directly", Bases: []tunnel.PITRBase{}, Copies: []tunnel.PITRCopy{}})
			return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b})
		}
		return fail(errNotLocalPG.Error())
	}
	if err := tunnel.ValidatePGPITR(op, time.Now()); err != nil {
		return fail(err.Error())
	}
	if op.Kind == tunnel.AdminPITRRestore && !portFree(op.PITR.Port) {
		return fail(fmt.Sprintf("port %d is in use on this server", op.PITR.Port))
	}
	hreq := PITRRequest{Op: pitrOps[op.Kind], Socket: socketDir(s.db), Port: s.db.Port, AdminUser: s.cfg.AdminUser}
	if op.PITR != nil {
		hreq.Spec = *op.PITR
	}
	// A base backup or a restore of a large server takes a while.
	actx, cancel := context.WithTimeout(ctx, 6*time.Hour)
	defer cancel()
	if op.Kind == tunnel.AdminPITRStatus {
		res := s.helperPITR(actx, hreq)
		if !res.OK && res.Error != "" {
			return fail(res.Error)
		}
		b, _ := json.Marshal(res.State)
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b})
	}
	if op.Preview {
		b, _ := json.Marshal(PGAdminDone{SQL: tunnel.PGPITRText(*op)})
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b})
	}
	if err := s.record(tunnel.PGRecord{Kind: "admin", Request: req.ID, SQL: tunnel.PGPITRText(*op)}); err != nil {
		return fmt.Errorf("the recording failed: %w", err)
	}
	start := time.Now()
	res := s.helperPITR(actx, hreq)
	ms := time.Since(start).Milliseconds()
	if !res.OK {
		if rerr := s.record(tunnel.PGRecord{Kind: "error", Request: req.ID, Error: res.Error, MS: ms}); rerr != nil {
			return rerr
		}
		return fail(res.Error)
	}
	st := res.State
	if op.Kind == tunnel.AdminPITREnable && op.PITR.Restart && st.Pending {
		unit := serviceOf(res.PID, "postgresql")
		switch {
		case unit == "":
			st.RestartError = "Argus found no systemd service for Postgres here; restart it on the server"
		default:
			if err := s.cfg.restart()(actx, unit); err != nil {
				st.RestartError = err.Error()
			} else {
				st.Restarted = true
				for range 20 {
					time.Sleep(500 * time.Millisecond)
					if again := s.helperPITR(actx, PITRRequest{Op: "status", Socket: hreq.Socket, Port: hreq.Port, AdminUser: hreq.AdminUser}); again.OK {
						again.State.Restarted = true
						st = again.State
						break
					}
				}
			}
		}
	}
	tag := strings.ToUpper("PITR " + pitrOps[op.Kind])
	if rerr := s.record(tunnel.PGRecord{Kind: "done", Request: req.ID, Tag: tag, MS: ms}); rerr != nil {
		return rerr
	}
	b, _ := json.Marshal(st)
	return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b, Tag: tag, MS: ms})
}
