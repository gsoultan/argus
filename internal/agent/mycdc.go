package agent

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The change capture watch's half on a MySQL or MariaDB server
(tunnel/cdclog.go).

status reads who reads the binary log now (the Binlog Dump threads), what
the server keeps of it, and the settings a binlog reader depends on. It
changes nothing, and each part is read on its own: one the account may not
read is named in Missing and the rest still answers.
*/

// myCDC reads the server's change capture.
func (j *backupJob) myCDC(ctx context.Context) tunnel.BackupResult {
	if j.b.CDC.Op != tunnel.CDCStatus {
		return j.fail(j.b.CDC.Op, fmt.Errorf("MySQL has no %s step", j.b.CDC.Op))
	}
	a, err := j.myConn(ctx)
	if err != nil {
		return j.fail("status", err)
	}
	defer a.close()
	st := myCDCStatus(ctx, a.db, a.version)
	return tunnel.BackupResult{OK: true, ServerVersion: a.version, MyCDC: &st}
}

// myCDCVars are the settings a binlog reader depends on.
const myCDCVars = `SHOW GLOBAL VARIABLES WHERE Variable_name IN ('log_bin', 'binlog_format', 'binlog_row_image', 'gtid_mode',
	'binlog_expire_logs_seconds', 'expire_logs_days', 'log_replica_updates', 'log_slave_updates', 'log_bin_basename')`

// myCDCReadersSQL finds the threads sending the binary log.
var myCDCReadersSQL = `SELECT USER, HOST, COMMAND, TIME, STATE FROM information_schema.PROCESSLIST
	WHERE COMMAND LIKE 'Binlog Dump%' ORDER BY TIME LIMIT ` + strconv.Itoa(tunnel.MaxCDCReaders)

func myCDCStatus(ctx context.Context, db *sql.DB, version string) tunnel.MyCDCStatus {
	st := tunnel.MyCDCStatus{Version: version, MariaDB: strings.Contains(strings.ToLower(version), "mariadb"), Readers: []tunnel.MyCDCReader{}}
	vars := map[string]string{}
	if rows, err := db.QueryContext(ctx, myCDCVars); err == nil {
		for rows.Next() {
			var k, v string
			if rows.Scan(&k, &v) == nil {
				vars[strings.ToLower(k)] = v
			}
		}
		rows.Close()
	} else {
		st.Missing = append(st.Missing, "the settings: "+err.Error())
	}
	on := func(k string) bool { return strings.EqualFold(vars[k], "ON") || vars[k] == "1" }
	st.LogBin = on("log_bin")
	st.Format, st.RowImage = strings.ToUpper(vars["binlog_format"]), strings.ToUpper(vars["binlog_row_image"])
	st.GTIDMode = strings.ToUpper(vars["gtid_mode"])
	st.ExpireSeconds = myExpireSeconds(vars)
	st.LogReplicaUpdates = on("log_replica_updates") || on("log_slave_updates")

	st.Replica = myIsReplica(ctx, db, st.MariaDB)

	if st.LogBin {
		if err := myBinaryLogs(ctx, db, &st); err != nil {
			st.Missing = append(st.Missing, "the binary logs: "+err.Error())
		} else if st.OldestName != "" && vars["log_bin_basename"] != "" {
			// Where the oldest log is, and so about where the binlog begins.
			// The agent is on the server; a log it cannot see is left out.
			path := filepath.Join(filepath.Dir(vars["log_bin_basename"]), filepath.Base(st.OldestName))
			if fi, err := os.Stat(path); err == nil {
				st.OldestAt = fi.ModTime().UTC().Format(time.RFC3339)
			}
		}
	}

	rows, err := db.QueryContext(ctx, myCDCReadersSQL)
	if err != nil {
		st.Missing = append(st.Missing, "the readers: "+err.Error())
		return st
	}
	defer rows.Close()
	for rows.Next() {
		var (
			user, host, cmd, state sql.NullString
			secs                   sql.NullInt64
		)
		if rows.Scan(&user, &host, &cmd, &secs, &state) != nil {
			continue
		}
		st.Readers = append(st.Readers, tunnel.MyCDCReader{User: user.String, Host: myClientHost(host.String),
			GTID: strings.Contains(cmd.String, "GTID"), Seconds: secs.Int64, State: state.String})
	}
	return st
}

// myExpireSeconds is how long binary logs are kept: binlog_expire_logs_seconds
// where it is set, else expire_logs_days; 0 is for ever.
func myExpireSeconds(vars map[string]string) int64 {
	if s, err := strconv.ParseInt(vars["binlog_expire_logs_seconds"], 10, 64); err == nil && s > 0 {
		return s
	}
	if d, err := strconv.ParseFloat(vars["expire_logs_days"], 64); err == nil && d > 0 {
		return int64(d * 86400)
	}
	return 0
}

// myIsReplica says whether the server replicates from another. MySQL 8.0.22
// renamed SHOW SLAVE STATUS; older servers and MariaDB before 10.5 know only
// the old name.
func myIsReplica(ctx context.Context, db *sql.DB, mariadb bool) bool {
	for _, q := range []string{"SHOW REPLICA STATUS", "SHOW SLAVE STATUS"} {
		if mariadb && q == "SHOW REPLICA STATUS" {
			q = "SHOW ALL SLAVES STATUS"
		}
		rows, err := db.QueryContext(ctx, q)
		if err != nil {
			continue
		}
		has := rows.Next()
		rows.Close()
		return has
	}
	return false
}

// myBinaryLogs counts the binary logs, their size, and names the oldest.
// The columns differ between versions (MySQL 8 adds Encrypted), so they are
// read by position.
func myBinaryLogs(ctx context.Context, db *sql.DB, st *tunnel.MyCDCStatus) error {
	rows, err := db.QueryContext(ctx, "SHOW BINARY LOGS")
	if err != nil {
		return err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	for rows.Next() {
		vals := make([]sql.RawBytes, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		if st.Logs == 0 {
			st.OldestName = string(vals[0])
		}
		st.Logs++
		if len(vals) > 1 {
			n, _ := strconv.ParseInt(string(vals[1]), 10, 64)
			st.LogsBytes += n
		}
	}
	return rows.Err()
}

// myClientHost is a processlist host without its port: "10.0.0.5:51234" is
// 10.0.0.5, and "localhost" stays.
func myClientHost(h string) string {
	i := strings.LastIndexByte(h, ':')
	if i < 0 {
		return h
	}
	if _, err := strconv.Atoi(h[i+1:]); err != nil {
		return h
	}
	return strings.TrimSuffix(strings.TrimPrefix(h[:i], "["), "]")
}
