package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Activity & locks for MySQL and MariaDB (tunnel/mysqlactivity.go). Read and
stopped as the administrator: the person's argus- user sees its own threads
only. Lock waits come from information_schema.INNODB_LOCK_WAITS on MariaDB
and MySQL 5.7, and from performance_schema.data_lock_waits on MySQL 8, which
dropped the former; both are tied to threads through INNODB_TRX.
*/

// mysqlActivityRows bounds how many threads one reading looks at.
const mysqlActivityRows = 2000

// Lock waits, blocked thread then blocking thread, the old way and MySQL 8's.
const (
	myLockWaitsOld = `SELECT r.trx_mysql_thread_id, b.trx_mysql_thread_id
FROM information_schema.INNODB_LOCK_WAITS w
JOIN information_schema.INNODB_TRX r ON r.trx_id = w.requesting_trx_id
JOIN information_schema.INNODB_TRX b ON b.trx_id = w.blocking_trx_id`
	myLockWaits8 = `SELECT r.trx_mysql_thread_id, b.trx_mysql_thread_id
FROM performance_schema.data_lock_waits w
JOIN information_schema.INNODB_TRX r ON r.trx_id = w.REQUESTING_ENGINE_TRANSACTION_ID
JOIN information_schema.INNODB_TRX b ON b.trx_id = w.BLOCKING_ENGINE_TRANSACTION_ID`
)

// myBackgroundUsers are the server's own threads, never listed or stopped.
var myBackgroundUsers = []string{"system user", "event_scheduler", "unauthenticated user"}

// readMySQLActivity lists the threads working in schema and those blocking
// one of them. self is the session's own connection; c's own is left out.
func readMySQLActivity(ctx context.Context, c *sql.Conn, schema string, self int64) (tunnel.MySQLActivity, error) {
	out := tunnel.MySQLActivity{Threads: []tunnel.MySQLThread{}}
	var mine int64
	if err := c.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&mine); err != nil {
		return out, err
	}
	all, err := myThreads(ctx, c, mine)
	if err != nil {
		return out, err
	}
	blockedBy, err := myLockWaits(ctx, c)
	if err != nil {
		out.Missing = append(out.Missing, "lock waits: "+mysqlMessage(err))
	}
	trx, err := myTrx(ctx, c)
	if err != nil {
		out.Missing = append(out.Missing, "transactions: "+mysqlMessage(err))
	}
	var wait sql.NullInt64
	if c.QueryRowContext(ctx, "SELECT @@innodb_lock_wait_timeout").Scan(&wait) == nil && wait.Valid {
		out.LockWaitTimeout = wait.Int64
	}

	// Threads here, then whoever blocks one of them.
	here := map[int64]bool{}
	for _, t := range all {
		if t.DB == schema {
			here[t.ID] = true
		}
	}
	blockers := map[int64]bool{}
	for waiter, by := range blockedBy {
		if here[waiter] {
			for _, b := range by {
				blockers[b] = true
			}
		}
	}
	for _, t := range all {
		if !here[t.ID] && !blockers[t.ID] {
			continue
		}
		t.Elsewhere = !here[t.ID]
		t.Yours = t.ID == self
		t.BlockedBy = blockedBy[t.ID]
		if x, ok := trx[t.ID]; ok {
			t.TrxS, t.TrxRows = max(x[0], 1), x[1]
		}
		out.Threads = append(out.Threads, t)
	}
	slices.SortStableFunc(out.Threads, func(a, b tunnel.MySQLThread) int {
		return myThreadRank(a) - myThreadRank(b)
	})
	return out, nil
}

// myThreadRank orders the list: blocked first, then running, then holding a
// transaction open while idle, then the rest.
func myThreadRank(t tunnel.MySQLThread) int {
	switch {
	case len(t.BlockedBy) > 0:
		return 0
	case t.Command == "Query" || t.Command == "Execute":
		return 1
	case t.TrxS > 0:
		return 2
	}
	return 3
}

// myThreads reads the processlist, without the server's own threads and
// without the connection that reads it.
func myThreads(ctx context.Context, c *sql.Conn, mine int64) ([]tunnel.MySQLThread, error) {
	rows, err := c.QueryContext(ctx, `SELECT ID, COALESCE(USER, ''), COALESCE(HOST, ''), COALESCE(DB, ''),
  COALESCE(COMMAND, ''), COALESCE(STATE, ''), COALESCE(TIME, 0), COALESCE(LEFT(INFO, 400), '')
FROM information_schema.PROCESSLIST ORDER BY ID LIMIT `+fmt.Sprint(mysqlActivityRows))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []tunnel.MySQLThread
	for rows.Next() {
		var t tunnel.MySQLThread
		if err := rows.Scan(&t.ID, &t.User, &t.Host, &t.DB, &t.Command, &t.State, &t.TimeS, &t.Info); err != nil {
			return nil, err
		}
		if t.ID == mine || t.Command == "Daemon" || slices.Contains(myBackgroundUsers, t.User) {
			continue
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// myLockWaits maps each waiting thread to the threads it waits for.
func myLockWaits(ctx context.Context, c *sql.Conn) (map[int64][]int64, error) {
	rows, err := c.QueryContext(ctx, myLockWaitsOld)
	if err != nil {
		var err8 error
		if rows, err8 = c.QueryContext(ctx, myLockWaits8); err8 != nil {
			return nil, err8
		}
	}
	defer rows.Close()
	out := map[int64][]int64{}
	for rows.Next() {
		var w, b sql.NullInt64
		if err := rows.Scan(&w, &b); err != nil {
			return nil, err
		}
		if w.Valid && b.Valid && w.Int64 != b.Int64 && !slices.Contains(out[w.Int64], b.Int64) {
			out[w.Int64] = append(out[w.Int64], b.Int64)
		}
	}
	return out, rows.Err()
}

// myTrx maps each thread with an open InnoDB transaction to its age in
// seconds and the rows it has locked.
func myTrx(ctx context.Context, c *sql.Conn) (map[int64][2]int64, error) {
	rows, err := c.QueryContext(ctx, `SELECT trx_mysql_thread_id, COALESCE(TIMESTAMPDIFF(SECOND, trx_started, NOW()), 0),
  COALESCE(trx_rows_locked, 0) FROM information_schema.INNODB_TRX`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][2]int64{}
	for rows.Next() {
		var id, age, locked int64
		if err := rows.Scan(&id, &age, &locked); err != nil {
			return nil, err
		}
		out[id] = [2]int64{age, locked}
	}
	return out, rows.Err()
}

// activity answers mysql.activity and mysql.kill.
func (s *mysqlSession) activity(ctx context.Context, req tunnel.PGRequest) error {
	op := req.Admin
	fail := func(msg string) error { return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: msg}) }
	if s.db.Level != tunnel.LevelDBA {
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Code: "42501",
			Error: "other people's threads are DBA work; this session is at " + s.db.Level})
	}
	var text string
	if op.Kind == tunnel.AdminMySQLKill {
		var err error
		if text, err = tunnel.MySQLAdminText(op, s.db.Name); err != nil {
			return fail(err.Error())
		}
		if op.Preview {
			b, _ := json.Marshal(PGAdminDone{SQL: text})
			return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b})
		}
	}
	actx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	admin, err := adminConn(actx, s.f.cfg.Sockets, s.db)
	if err != nil {
		return fail(err.Error())
	}
	defer admin.close()
	c, err := admin.db.Conn(actx)
	if err != nil {
		return fail(mysqlMessage(err))
	}
	defer c.Close()
	act, err := readMySQLActivity(actx, c, s.db.Name, s.connID)
	if err != nil {
		return fail("could not read the processlist: " + mysqlMessage(err))
	}
	if op.Kind == tunnel.AdminMySQLActivity {
		b, _ := json.Marshal(act)
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b})
	}
	if why := myKillReach(act, op.MyKill.Thread); why != "" {
		return fail(why)
	}
	// Recorded before anything runs. No record, no change.
	if err := s.rec.write(tunnel.PGRecord{Kind: "admin", Request: req.ID, SQL: text, Approval: req.Approval}); err != nil {
		return fmt.Errorf("the recording failed: %w", err)
	}
	start := time.Now()
	if _, err := c.ExecContext(actx, text); err != nil {
		msg := mysqlMessage(err)
		if rerr := s.rec.write(tunnel.PGRecord{Kind: "error", Request: req.ID, Error: msg, MS: time.Since(start).Milliseconds()}); rerr != nil {
			return rerr
		}
		return fail(msg)
	}
	ms := time.Since(start).Milliseconds()
	if rerr := s.rec.write(tunnel.PGRecord{Kind: "done", Request: req.ID, Tag: "KILL", MS: ms}); rerr != nil {
		return rerr
	}
	b, _ := json.Marshal(PGAdminDone{SQL: text, Tag: "KILL"})
	return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b, Tag: "KILL", MS: ms})
}

// myKillReach refuses a thread the panel does not list: one neither working
// in this schema nor blocking one that is, the server's own, the agent's, or
// the session's own connection, whose statements Cancel already stops.
func myKillReach(act tunnel.MySQLActivity, thread int64) string {
	for _, t := range act.Threads {
		if t.ID != thread {
			continue
		}
		if t.Yours {
			return "that is this session's own connection; use Cancel to stop its statement"
		}
		return ""
	}
	return fmt.Sprintf("thread %d is not working in this database, nor blocking anyone in it", thread)
}
