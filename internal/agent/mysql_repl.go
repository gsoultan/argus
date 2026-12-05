package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
MySQL and MariaDB replication for a DBA session (tunnel/mysqlrepl.go), read
and started or stopped as the administrator. The replica side is SHOW
REPLICA STATUS on MySQL 8.0.22 and later, SHOW SLAVE STATUS before it, and
SHOW ALL SLAVES STATUS on MariaDB, which lists every named connection;
their columns say Source or Master, Replica or Slave, and are read either
way. Replicas reading this server are its binlog dump threads.
*/

// myShow runs a SHOW and returns its rows by column name.
func myShow(ctx context.Context, c *sql.Conn, q string) ([]map[string]string, error) {
	rows, err := c.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []map[string]string
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		m := make(map[string]string, len(cols))
		for i, col := range cols {
			m[col] = vals[i].String
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// pick is the first of names a row has, as MySQL's new and old column names.
func pick(m map[string]string, names ...string) string {
	for _, n := range names {
		if v, ok := m[n]; ok {
			return v
		}
	}
	return ""
}

func pickInt(m map[string]string, names ...string) int64 {
	n, _ := strconv.ParseInt(pick(m, names...), 10, 64)
	return n
}

// myLegacy says the server wants SLAVE: MySQL before 8.0.22, MariaDB before
// 10.5.1.
func myLegacy(version string, mariadb bool) bool {
	parts := strings.SplitN(strings.SplitN(version, "-", 2)[0], ".", 3)
	n := func(i int) int {
		if i >= len(parts) {
			return 0
		}
		v, _ := strconv.Atoi(parts[i])
		return v
	}
	if mariadb {
		return n(0) < 10 || (n(0) == 10 && (n(1) < 5 || (n(1) == 5 && n(2) < 1)))
	}
	return n(0) < 8 || (n(0) == 8 && n(1) == 0 && n(2) < 22)
}

// readMySQLRepl reads this server's replication, both ways.
func readMySQLRepl(ctx context.Context, c *sql.Conn, admin *mysqlAdmin) tunnel.MySQLReplication {
	mariadb := admin.mariaDB()
	out := tunnel.MySQLReplication{Version: admin.version, Flavor: tunnel.MyFlavorMySQL, Legacy: myLegacy(admin.version, mariadb),
		Replicas: []tunnel.MySQLReplicaConn{}, Sources: []tunnel.MySQLSourceChannel{}}
	if mariadb {
		out.Flavor = tunnel.MyFlavorMariaDB
	}
	missing := func(what string, err error) { out.Missing = append(out.Missing, what+": "+mysqlMessage(err)) }

	var logBin sql.NullInt64
	var format sql.NullString
	if err := c.QueryRowContext(ctx, "SELECT @@server_id, @@log_bin, @@binlog_format").Scan(&out.ServerID, &logBin, &format); err != nil {
		missing("the server's settings", err)
	}
	out.BinaryLog, out.Format = logBin.Int64 == 1, format.String
	gtid := "SELECT @@gtid_mode, @@gtid_executed"
	if mariadb {
		gtid = "SELECT '', @@gtid_binlog_pos"
	}
	var mode, executed sql.NullString
	if c.QueryRowContext(ctx, gtid).Scan(&mode, &executed) == nil {
		out.GTIDMode, out.GTIDExecuted = mode.String, executed.String
	}
	if out.BinaryLog {
		st, err := myShow(ctx, c, "SHOW BINARY LOG STATUS")
		if err != nil {
			st, err = myShow(ctx, c, "SHOW MASTER STATUS")
		}
		if err != nil {
			missing("the binary log's position", err)
		} else if len(st) > 0 {
			out.File, out.Position = st[0]["File"], pickInt(st[0], "Position")
		}
	}

	rows, err := c.QueryContext(ctx, `SELECT ID, COALESCE(USER, ''), COALESCE(HOST, ''), COALESCE(TIME, 0), COALESCE(STATE, ''), COMMAND
FROM information_schema.PROCESSLIST WHERE COMMAND IN ('Binlog Dump', 'Binlog Dump GTID') ORDER BY ID`)
	if err != nil {
		missing("replicas", err)
	} else {
		for rows.Next() {
			var r tunnel.MySQLReplicaConn
			var cmd string
			if rows.Scan(&r.Thread, &r.User, &r.Host, &r.TimeS, &r.State, &cmd) == nil {
				r.GTID = cmd == "Binlog Dump GTID"
				out.Replicas = append(out.Replicas, r)
			}
		}
		rows.Close()
	}

	q := "SHOW REPLICA STATUS"
	switch {
	case mariadb:
		q = "SHOW ALL SLAVES STATUS"
	case out.Legacy:
		q = "SHOW SLAVE STATUS"
	}
	st, err := myShow(ctx, c, q)
	if err != nil {
		missing("what this server replicates from", err)
	}
	for _, m := range st {
		ch := tunnel.MySQLSourceChannel{
			Channel:    pick(m, "Channel_Name", "Connection_name"),
			Host:       pick(m, "Source_Host", "Master_Host"),
			Port:       pickInt(m, "Source_Port", "Master_Port"),
			User:       pick(m, "Source_User", "Master_User"),
			IORunning:  pick(m, "Replica_IO_Running", "Slave_IO_Running"),
			SQLRunning: pick(m, "Replica_SQL_Running", "Slave_SQL_Running"),
			DelayS:     pickInt(m, "SQL_Delay"),
			IOError:    pick(m, "Last_IO_Error"),
			SQLError:   pick(m, "Last_SQL_Error"),
			SQLErrno:   pickInt(m, "Last_SQL_Errno"),
			IOState:    pick(m, "Replica_IO_State", "Slave_IO_State"),
			SQLState:   pick(m, "Replica_SQL_Running_State", "Slave_SQL_Running_State"),
			SourceFile: pick(m, "Source_Log_File", "Master_Log_File"),
			ReadPos:    pickInt(m, "Read_Source_Log_Pos", "Read_Master_Log_Pos"),
			ExecFile:   pick(m, "Relay_Source_Log_File", "Relay_Master_Log_File"),
			ExecPos:    pickInt(m, "Exec_Source_Log_Pos", "Exec_Master_Log_Pos"),
			Retrieved:  pick(m, "Retrieved_Gtid_Set", "Gtid_IO_Pos"),
			Executed:   pick(m, "Executed_Gtid_Set", "Gtid_Slave_Pos"),
		}
		ch.AutoPosition = pick(m, "Auto_Position") == "1" || (mariadb && pick(m, "Using_Gtid") != "" && pick(m, "Using_Gtid") != "No")
		if lag := pick(m, "Seconds_Behind_Source", "Seconds_Behind_Master"); lag != "" {
			if n, err := strconv.ParseInt(lag, 10, 64); err == nil {
				ch.LagS = &n
			}
		}
		out.Sources = append(out.Sources, ch)
	}
	return out
}

// replication answers mysql.replication, and starts or stops a channel.
func (s *mysqlSession) replication(ctx context.Context, req tunnel.PGRequest) error {
	op := req.Admin
	fail := func(msg string) error { return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: msg}) }
	if s.db.Level != tunnel.LevelDBA {
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Code: "42501",
			Error: "the server's replication is DBA work; this session is at " + s.db.Level})
	}
	change := tunnel.MySQLReplKind(op.Kind)
	var text string
	if change {
		var err error
		if text, err = tunnel.MySQLReplText(op); err != nil {
			return fail(err.Error())
		}
		if op.Preview {
			b, _ := json.Marshal(PGAdminDone{SQL: text})
			return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b})
		}
	}
	actx, cancel := context.WithTimeout(ctx, 60*time.Second)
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
	repl := readMySQLRepl(actx, c, admin)
	if !change {
		b, _ := json.Marshal(repl)
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b})
	}
	if why := myReplReach(repl, op.MyRepl); why != "" {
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
	tag := myTag(text)
	if rerr := s.rec.write(tunnel.PGRecord{Kind: "done", Request: req.ID, Tag: tag, MS: ms}); rerr != nil {
		return rerr
	}
	b, _ := json.Marshal(PGAdminDone{SQL: text, Tag: tag})
	return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b, Tag: tag, MS: ms})
}

// myReplReach refuses a start or stop of a channel the server does not
// have, or written for another flavour or version.
func myReplReach(r tunnel.MySQLReplication, spec *tunnel.MySQLReplSpec) string {
	if spec.Flavor != r.Flavor || spec.Legacy != r.Legacy {
		return "this server is " + r.Flavor + " " + r.Version + ", which names replication its own way; read it again"
	}
	for _, ch := range r.Sources {
		if ch.Channel == spec.Channel {
			return ""
		}
	}
	if spec.Channel == "" {
		return "this server does not replicate from anywhere"
	}
	return fmt.Sprintf("this server has no replication channel %q", spec.Channel)
}
