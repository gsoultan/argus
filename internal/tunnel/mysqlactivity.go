package tunnel

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

/*
MySQL and MariaDB's Activity & locks panel. The person's own argus- user
sees only its own threads, and must not be given PROCESS over the server
(it shows every schema's statements) nor CONNECTION_ADMIN or SUPER (to end
other people's), so both the read and the stop run as the administrator the
agent already signs in as, against a fixed list.

mysql.activity reads; mysql.kill stops a statement (KILL QUERY) or ends a
connection (KILL CONNECTION), and only of a thread working in this schema or
blocking one that is. Both are DBA only.
*/

const (
	// AdminMySQLActivity lists the threads in this schema, and those
	// blocking one in it, with their transactions and lock waits.
	AdminMySQLActivity = "mysql.activity"
	// AdminMySQLKill stops a thread's statement, or ends its connection.
	AdminMySQLKill = "mysql.kill"
)

// MySQLKillSpec is the thread mysql.kill acts on.
type MySQLKillSpec struct {
	Thread int64 `json:"thread"`
	// Query stops only the running statement; the connection and its
	// transaction carry on. Otherwise the connection is ended and its
	// transaction rolled back.
	Query bool `json:"query,omitempty"`
}

// MySQLAdminKind says whether kind is one of MySQL's administrative
// operations that change something, gated like SQL Server's.
func MySQLAdminKind(kind string) bool {
	return kind == AdminMySQLKill || kind == AdminMySQLCheck || kind == AdminMySQLEventEnable || MySQLAccessKind(kind) || MySQLReplKind(kind)
}

// MySQLAdminRead says whether kind is one of MySQL's read-only admin
// operations, answered by the agent as the administrator at DBA only.
func MySQLAdminRead(kind string) bool {
	switch kind {
	case AdminMySQLPerf, AdminMySQLActivity, AdminMyAccounts, AdminMyObjects, AdminMySQLRepl, AdminMySQLIntegrity, AdminMySQLEvents:
		return true
	}
	return false
}

// MySQLAdminText is what an operation runs, as it is recorded and as an
// approval names it: its statements joined by ";\n", with any password
// redacted. database is the session's.
func MySQLAdminText(op *PGAdminOp, database string) (string, error) {
	if op == nil {
		return "", errors.New("no operation")
	}
	if MySQLAccessKind(op.Kind) {
		_, text, err := MySQLAccessSQL(op, database)
		return strings.Join(text, ";\n"), err
	}
	if MySQLReplKind(op.Kind) {
		return MySQLReplText(op)
	}
	switch op.Kind {
	case AdminMySQLCheck:
		return MySQLCheckText(op.MyCheck, database)
	case AdminMySQLEventEnable:
		return MySQLEventText(op.MyEvent, database)
	case AdminMySQLKill:
		k := op.MyKill
		if k == nil || k.Thread <= 0 || k.Thread > 1<<53 {
			return "", errors.New("name the thread to stop")
		}
		if k.Query {
			return "KILL QUERY " + strconv.FormatInt(k.Thread, 10), nil
		}
		return "KILL CONNECTION " + strconv.FormatInt(k.Thread, 10), nil
	}
	return "", fmt.Errorf("%s is not a MySQL change", op.Kind)
}

// MySQLThread is one thread mysql.activity lists.
type MySQLThread struct {
	ID      int64  `json:"id"`
	User    string `json:"user"`
	Host    string `json:"host,omitempty"`
	DB      string `json:"db,omitempty"`
	Command string `json:"command"`
	State   string `json:"state,omitempty"`
	// TimeS is how long the thread has been in its state, in seconds.
	TimeS int64  `json:"timeS"`
	Info  string `json:"info,omitempty"`
	// TrxS is how long its InnoDB transaction has been open; TrxRows the
	// rows it has locked. Zero with no transaction.
	TrxS    int64 `json:"trxS,omitempty"`
	TrxRows int64 `json:"trxRows,omitempty"`
	// BlockedBy are the threads holding a lock this one waits for.
	BlockedBy []int64 `json:"blockedBy,omitempty"`
	// Elsewhere: working in another schema, listed because it blocks one
	// here. Yours: the session's own connection.
	Elsewhere bool `json:"elsewhere,omitempty"`
	Yours     bool `json:"yours,omitempty"`
}

// MySQLActivity answers mysql.activity. A source the server refuses (lock
// waits on an older version) is named in Missing, and the rest still answer.
type MySQLActivity struct {
	Threads []MySQLThread `json:"threads"`
	// LockWaitTimeout is innodb_lock_wait_timeout, in seconds: how long a
	// blocked statement waits before it fails.
	LockWaitTimeout int64    `json:"lockWaitTimeout,omitempty"`
	Missing         []string `json:"missing,omitempty"`
}
