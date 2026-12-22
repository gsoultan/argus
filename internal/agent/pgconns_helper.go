package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gsoultan/caduceus"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The helper's half of the connection operations (see tunnel/pgconns.go; the
agent's half is pgconns.go). It runs as the server's postgres account, which
signs in on a superuser slot: that is why it still gets in when every other
slot is taken, and why it may end other roles' connections and change
reserved_connections.

It never reads what a connection runs. A full server is usually an
application's doing, and its statements are its own; who, from where, in
what state and for how long is enough to know which to end.
*/

// pgConnCountSQL reads how full the server is. reserved_connections and
// pg_use_reserved_connections are Postgres 16 and later, so both read as
// missing-is-none; argus_people is missing until someone has opened a
// database here through Argus.
const pgConnCountSQL = `SELECT current_setting('server_version_num')::int,
	current_setting('max_connections')::int,
	current_setting('superuser_reserved_connections')::int,
	coalesce(current_setting('reserved_connections', true), '0')::int,
	(SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'client backend'),
	coalesce((SELECT pg_has_role('` + tunnel.PGPeopleRole + `', 'pg_use_reserved_connections', 'MEMBER')
		WHERE EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '` + tunnel.PGPeopleRole + `')
		  AND EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'pg_use_reserved_connections')), false)`

// pgConnCount reads how full the server's connections are.
func pgConnCount(ctx context.Context, conn *caduceus.Conn) (tunnel.PGConnCount, error) {
	var c tunnel.PGConnCount
	v, err := row(ctx, conn, pgConnCountSQL)
	if err != nil {
		return c, err
	}
	if len(v) != 6 {
		return c, errors.New("the server did not say how many connections it has")
	}
	n := make([]int, 5)
	for i := range n {
		if n[i], err = strconv.Atoi(string(v[i])); err != nil {
			return c, fmt.Errorf("reading the connection settings: %w", err)
		}
	}
	c.VersionNum, c.Max, c.SuperuserReserved, c.Reserved, c.InUse = n[0], n[1], n[2], n[3], n[4]
	c.ArgusReserved = string(v[5]) == "t"
	return c, nil
}

// pgBackendsSQL lists the client connections but the helper's own, the ones
// most worth ending first: idle in a transaction, then idle, longest first.
var pgBackendsSQL = `SELECT a.pid, (extract(epoch FROM a.backend_start) * 1000000)::bigint,
	coalesce(a.usename::text, ''), coalesce(a.application_name, ''), coalesce(a.datname::text, ''),
	coalesce(host(a.client_addr), CASE WHEN a.client_port = -1 THEN 'socket' ELSE '' END),
	coalesce(a.state, ''),
	coalesce(extract(epoch FROM now() - a.state_change)::bigint, 0),
	coalesce(extract(epoch FROM now() - a.backend_start)::bigint, 0),
	coalesce(r.rolsuper, false)
FROM pg_stat_activity a LEFT JOIN pg_roles r ON r.oid = a.usesysid
WHERE a.backend_type = 'client backend' AND a.pid <> pg_backend_pid()
ORDER BY CASE WHEN a.state LIKE 'idle in transaction%' THEN 0 WHEN a.state = 'idle' THEN 1 ELSE 2 END,
	a.state_change NULLS LAST, a.pid
LIMIT ` + strconv.Itoa(tunnel.MaxPGBackends+1)

func pgBackends(ctx context.Context, conn *caduceus.Conn) ([]tunnel.PGBackend, bool, error) {
	res := pgRead(ctx, conn, pgBackendsSQL, nil)
	if res.Err != nil {
		return nil, false, res.Err
	}
	out := make([]tunnel.PGBackend, 0, len(res.Rows))
	for i, r := range res.Rows {
		if i == tunnel.MaxPGBackends {
			return out, true, nil
		}
		pid, _ := strconv.Atoi(string(r[0]))
		start, _ := strconv.ParseInt(string(r[1]), 10, 64)
		stateS, _ := strconv.ParseInt(string(r[7]), 10, 64)
		ageS, _ := strconv.ParseInt(string(r[8]), 10, 64)
		out = append(out, tunnel.PGBackend{Key: tunnel.PGBackendKey(pid, start), PID: pid, Role: string(r[2]),
			App: string(r[3]), Database: string(r[4]), Client: string(r[5]), State: string(r[6]),
			StateS: stateS, AgeS: ageS, Superuser: string(r[9]) == "t"})
	}
	return out, false, nil
}

// fileSetting is a setting as the configuration files give it now, which the
// next start reads; ok is false when no file sets it. Its error column is
// not a filter: a setting read only at start, changed while running, says
// "setting could not be applied" there until the restart.
func fileSetting(ctx context.Context, conn *caduceus.Conn, name string) (string, bool, error) {
	v, err := row(ctx, conn, `SELECT setting FROM pg_file_settings WHERE name = $1
		ORDER BY seqno DESC LIMIT 1`, name)
	if err != nil || v == nil {
		return "", false, err
	}
	return string(v[0]), true, nil
}

// nextInt is an integer setting as the next start reads it: the files', or
// running when no file sets it.
func nextInt(ctx context.Context, conn *caduceus.Conn, name string, running int) (int, error) {
	s, ok, err := fileSetting(ctx, conn, name)
	if err != nil || !ok {
		return running, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return running, fmt.Errorf("%s is %q in the configuration files", name, s)
	}
	return n, nil
}

// postmasterPID is the pid in the data directory's postmaster.pid, 0 when
// it cannot be read: what a restart finds the systemd unit by.
func postmasterPID(ctx context.Context, conn *caduceus.Conn) int {
	data, err := showText(ctx, conn, "SHOW data_directory")
	if err != nil || data == "" {
		return 0
	}
	b, err := os.ReadFile(filepath.Join(data, "postmaster.pid"))
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(strings.SplitN(string(b), "\n", 2)[0]))
	return pid
}

// pgConnsNow reads the server's connections.
func pgConnsNow(ctx context.Context, conn *caduceus.Conn) (tunnel.PGConns, error) {
	var out tunnel.PGConns
	c, err := pgConnCount(ctx, conn)
	if err != nil {
		return out, err
	}
	out.PGConnCount = c
	if out.Backends, out.More, err = pgBackends(ctx, conn); err != nil {
		return out, err
	}
	out.ReservedNext = c.Reserved
	if c.VersionNum >= tunnel.PGReserveVersion {
		if out.ReservedNext, err = nextInt(ctx, conn, "reserved_connections", c.Reserved); err != nil {
			return out, err
		}
	}
	out.PendingRestart = out.ReservedNext != c.Reserved
	out.PID = postmasterPID(ctx, conn)
	return out, nil
}

// pgConnsEnd ends the connections keys name: each only while its pid still
// belongs to the connection that was listed, never the helper's own, never a
// superuser's.
func pgConnsEnd(ctx context.Context, conn *caduceus.Conn, keys []string) (int, error) {
	want := map[string]bool{}
	pids := make([]string, 0, len(keys))
	for _, k := range keys {
		pid, _, ok := tunnel.PGBackendKeySplit(k)
		if !ok {
			return 0, fmt.Errorf("%q is not a connection", k)
		}
		want[k] = true
		pids = append(pids, strconv.Itoa(pid))
	}
	res := pgRead(ctx, conn, `SELECT a.pid, (extract(epoch FROM a.backend_start) * 1000000)::bigint, coalesce(r.rolsuper, false)
		FROM pg_stat_activity a LEFT JOIN pg_roles r ON r.oid = a.usesysid
		WHERE a.backend_type = 'client backend' AND a.pid = ANY($1::int[]) AND a.pid <> pg_backend_pid()`,
		[][]byte{[]byte("{" + strings.Join(pids, ",") + "}")})
	if res.Err != nil {
		return 0, res.Err
	}
	ended := 0
	for _, r := range res.Rows {
		pid, _ := strconv.Atoi(string(r[0]))
		start, _ := strconv.ParseInt(string(r[1]), 10, 64)
		if !want[tunnel.PGBackendKey(pid, start)] || string(r[2]) == "t" {
			continue
		}
		v, err := row(ctx, conn, "SELECT pg_terminate_backend($1::int)", strconv.Itoa(pid))
		if err != nil {
			return ended, err
		}
		if v != nil && string(v[0]) == "t" {
			ended++
		}
	}
	return ended, nil
}

// pgConnsReserve keeps n slots for argus_people, or none at 0. It refuses
// before Postgres 16, and a number that would leave the applications too
// few: superuser_reserved_connections plus reserved_connections must stay
// under max_connections or Postgres does not start.
func pgConnsReserve(ctx context.Context, conn *caduceus.Conn, op *tunnel.PGAdminOp) error {
	c, err := pgConnCount(ctx, conn)
	if err != nil {
		return err
	}
	if c.VersionNum < tunnel.PGReserveVersion {
		return fmt.Errorf("Postgres %s keeps connections for superusers only: reserved_connections and "+
			"pg_use_reserved_connections came in Postgres 16. On this server a DBA still gets in when it is full: "+
			"Argus opens the session through the server's postgres account, for Connections only",
			pgVersionWords(c.VersionNum))
	}
	n := op.Conns.Reserve
	if n > 0 {
		maxNext, err := nextInt(ctx, conn, "max_connections", c.Max)
		if err != nil {
			return err
		}
		suNext, err := nextInt(ctx, conn, "superuser_reserved_connections", c.SuperuserReserved)
		if err != nil {
			return err
		}
		if left := min(maxNext, c.Max) - max(suNext, c.SuperuserReserved) - n; left < 10 {
			return fmt.Errorf("keeping %d would leave applications %d of max_connections' %d; keep fewer, or raise max_connections first",
				n, max(left, 0), min(maxNext, c.Max))
		}
		have, err := showText(ctx, conn, "SELECT count(*) FROM pg_roles WHERE rolname = '"+tunnel.PGPeopleRole+"'")
		if err != nil {
			return err
		}
		if have != "1" {
			return errors.New("there is no " + tunnel.PGPeopleRole + " role on this server yet; it is made the first time someone opens a database here through Argus")
		}
	}
	text, err := tunnel.PGConnsText(&tunnel.PGAdminOp{Kind: tunnel.AdminConnsReserve, Conns: op.Conns})
	if err != nil {
		return err
	}
	for stmt := range strings.SplitSeq(text, ";\n") {
		if strings.HasPrefix(stmt, "REVOKE") {
			have, err := showText(ctx, conn, "SELECT count(*) FROM pg_roles WHERE rolname = '"+tunnel.PGPeopleRole+"'")
			if err != nil {
				return err
			}
			if have != "1" {
				continue
			}
		}
		if _, err := pgExec(ctx, conn, stmt); err != nil {
			return err
		}
	}
	return nil
}

// pgConnsHelper answers a connection operation in the helper. A reserve
// changes the setting and reloads; the restart is the agent's.
func pgConnsHelper(ctx context.Context, conn *caduceus.Conn, op *tunnel.PGAdminOp) PGAdminResult {
	text, err := tunnel.PGConnsText(op)
	if err != nil {
		return PGAdminResult{Error: err.Error()}
	}
	ended := 0
	if !op.Preview {
		switch op.Kind {
		case tunnel.AdminConnsEnd:
			ended, err = pgConnsEnd(ctx, conn, op.Conns.Keys)
		case tunnel.AdminConnsReserve:
			err = pgConnsReserve(ctx, conn, op)
		}
		if err != nil {
			return pgAdminFailed(err, adminSQL{})
		}
	}
	out, err := pgConnsNow(ctx, conn)
	if err != nil {
		return pgAdminFailed(err, adminSQL{})
	}
	out.SQL, out.Ended = text, ended
	b, _ := json.Marshal(out)
	return PGAdminResult{OK: true, SQL: text, Data: b}
}
