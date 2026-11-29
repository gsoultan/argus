//go:build linux

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// testDBProxyHost stands in for the server in tests.
var testDBProxyHost *dbproxyHost

func (s *pgSession) dbproxyHost() (dbproxyHost, string) {
	if testDBProxyHost != nil {
		return *testDBProxyHost, ""
	}
	return defaultDBProxyHost(s.cfg.Executable)
}

// pooling answers pooling.list, pooling.setup and pooling.remove. A change
// is recorded, without the password, before any of it runs. No record, no
// change.
func (s *pgSession) pooling(ctx context.Context, req tunnel.PGRequest) error {
	op := req.Admin
	fail := func(msg string) error {
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: msg})
	}
	h, why := s.dbproxyHost()
	if why == "" && (!s.localPG() || s.pooled) {
		why = "argus-dbproxy runs on the database's own server, and this session does not reach Postgres there directly"
	}
	answer := func(tag string, ms int64) error {
		out := tunnel.PGPooling{Supported: why == "", Why: why, Pools: []tunnel.PGPool{}}
		if why == "" {
			lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			out.Pools = h.list(lctx, s.db.Name)
			cancel()
		}
		b, _ := json.Marshal(out)
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b, Tag: tag, MS: ms})
	}
	if op.Kind == tunnel.AdminPoolingList {
		return answer("", 0)
	}
	if why != "" {
		return fail(why)
	}
	if err := tunnel.ValidatePGPool(op); err != nil {
		return fail(err.Error())
	}
	text := tunnel.PGPoolText(*op, s.db.Name)
	if op.Preview {
		b, _ := json.Marshal(PGAdminDone{SQL: text})
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b})
	}
	if err := s.record(tunnel.PGRecord{Kind: "admin", Request: req.ID, SQL: text}); err != nil {
		return fmt.Errorf("the recording failed: %w", err)
	}
	start := time.Now()
	actx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var err error
	tag := "POOL"
	if op.Kind == tunnel.AdminPoolingSetup {
		err = h.setup(actx, s.db, *op.Pool, s.g.Email)
	} else {
		tag = "POOL REMOVE"
		err = h.remove(actx, op.Pool.Port)
	}
	ms := time.Since(start).Milliseconds()
	if err != nil {
		if rerr := s.record(tunnel.PGRecord{Kind: "error", Request: req.ID, Error: err.Error(), MS: ms}); rerr != nil {
			return rerr
		}
		return fail(err.Error())
	}
	if rerr := s.record(tunnel.PGRecord{Kind: "done", Request: req.ID, Tag: tag, MS: ms}); rerr != nil {
		return rerr
	}
	return answer(tag, ms)
}
