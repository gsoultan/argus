//go:build linux

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strconv"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// testDBProxyHost stands in for the server in tests.
var testDBProxyHost *dbproxyHost

// poolingRefusal is why this server cannot run a pool: a tunnel.Pooling*
// code and the words for it. The zero value is no refusal.
type poolingRefusal struct {
	reason string
	why    string
}

func (s *pgSession) dbproxyHost() (dbproxyHost, poolingRefusal) {
	if testDBProxyHost != nil {
		return *testDBProxyHost, poolingRefusal{}
	}
	return defaultDBProxyHost(s.cfg.Executable)
}

// poolingElsewhere says why a pool cannot be set up for this database from
// this agent, or "" when it can. A pool reaches Postgres over 127.0.0.1 with
// a sign-in of its own, so what matters is where Postgres is, not how this
// session reaches it: a session through a PgBouncer on the same server is
// fine. Only a Postgres on another server (one a PgBouncer here sends to,
// pgremote.go) is out of reach.
func (s *pgSession) poolingElsewhere() poolingRefusal {
	if s.localPG() {
		return poolingRefusal{}
	}
	return poolingRefusal{tunnel.PoolingElsewhere,
		"argus-dbproxy runs on the database's own server, and this database's Postgres is at " + s.db.Host + ", not on this one"}
}

// pooling answers pooling.list, pooling.setup, pooling.edit and pooling.remove. A change
// is recorded, without the password, before any of it runs. No record, no
// change.
func (s *pgSession) pooling(ctx context.Context, req tunnel.PGRequest) error {
	op := req.Admin
	fail := func(msg string) error {
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: msg})
	}
	h, refused := s.dbproxyHost()
	if refused.why == "" {
		refused = s.poolingElsewhere()
	}
	why := refused.why
	answer := func(tag string, ms int64) error {
		out := tunnel.PGPooling{Supported: why == "", Why: why, Reason: refused.reason, Pools: []tunnel.PGPool{}}
		if why == "" {
			lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			out.Pools = h.list(lctx, s.db.Name)
			out.Sizing = s.poolSizing(lctx)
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
	switch op.Kind {
	case tunnel.AdminPoolingSetup:
		err = h.setup(actx, s.db, *op.Pool, s.g.Email)
	case tunnel.AdminPoolingEdit:
		tag, err = h.edit(actx, s.db, *op.Pool)
	default:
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

// poolSizingSQL reads what a pool's suggested sizes come from. Counting
// pg_stat_activity needs no privilege: a role sees every backend's row, if
// not what it runs. reserved_connections is Postgres 16 and later, so it is
// read as missing-is-zero.
const poolSizingSQL = `SELECT current_setting('max_connections'),
	current_setting('superuser_reserved_connections'),
	coalesce(current_setting('reserved_connections', true), '0'),
	(SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'client backend'),
	(SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'client backend' AND datname = current_database())`

// poolSizing is what the console suggests sizes from, or nil when Postgres
// would not say. A suggestion is a convenience, so a failure here is not one
// of the list's.
func (s *pgSession) poolSizing(ctx context.Context) *tunnel.PGPoolSizing {
	if s.conn == nil {
		return nil
	}
	v, err := row(ctx, s.conn, poolSizingSQL)
	if err != nil || len(v) != 5 {
		return nil
	}
	n := make([]int, len(v))
	for i, b := range v {
		if n[i], err = strconv.Atoi(string(b)); err != nil {
			return nil
		}
	}
	return &tunnel.PGPoolSizing{CPUs: runtime.NumCPU(), MaxConnections: n[0], Reserved: n[1] + n[2], InUse: n[3], OnDatabase: n[4]}
}
