package tunnel

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

/*
MySQL and MariaDB replication, as the Replication panel shows it: this
server's binary log and the replicas reading it, and, when it is a replica
itself, each source it replicates from (a channel on MySQL, a named
connection on MariaDB) with its threads, lag and last errors.

Replication is the server's, not one database's, so the panel is DBA only.
It reads as the administrator, and starts or stops a channel's threads, which
neither changes data nor loses a position: a stopped replica keeps its place
and catches up when started. Nothing here changes a source, skips a
transaction or resets a position; those stay with the server's own tools.

MySQL 8.0.22 renamed SLAVE to REPLICA and MariaDB 10.5 took the new words
too; older servers want START SLAVE. A channel is FOR CHANNEL 'c' on MySQL
and a connection name, START REPLICA 'c', on MariaDB. The operation names
both and the agent refuses one that is not the server's.
*/

const (
	// AdminMySQLRepl reads this server's replication, both ways.
	AdminMySQLRepl = "mysql.replication"
	// AdminMySQLReplStart and AdminMySQLReplStop start and stop a
	// replica's threads for one channel.
	AdminMySQLReplStart = "mysql.repl.start"
	AdminMySQLReplStop  = "mysql.repl.stop"
)

// MySQLReplSpec is the channel a start or stop acts on.
type MySQLReplSpec struct {
	// Channel is MySQL's channel or MariaDB's connection name; "" is the
	// default one.
	Channel string `json:"channel,omitempty"`
	// Flavor is MyFlavorMySQL or MyFlavorMariaDB; Legacy says the server
	// wants SLAVE (MySQL before 8.0.22, MariaDB before 10.5).
	Flavor string `json:"flavor"`
	Legacy bool   `json:"legacy,omitempty"`
}

// MySQLReplKind says whether kind starts or stops replication.
func MySQLReplKind(kind string) bool {
	return kind == AdminMySQLReplStart || kind == AdminMySQLReplStop
}

// MySQLReplText is the statement a start or stop runs.
func MySQLReplText(op *PGAdminOp) (string, error) {
	r := op.MyRepl
	if r == nil {
		return "", errors.New("which replication channel?")
	}
	if utf8.RuneCountInString(r.Channel) > 64 || strings.ContainsAny(r.Channel, "\x00\n\r") {
		return "", fmt.Errorf("%q is not a channel name", r.Channel)
	}
	verb := "START"
	if op.Kind == AdminMySQLReplStop {
		verb = "STOP"
	}
	noun := "REPLICA"
	if r.Legacy {
		noun = "SLAVE"
	}
	switch r.Flavor {
	case MyFlavorMySQL:
		s := verb + " " + noun
		if r.Channel != "" {
			s += " FOR CHANNEL " + MySQLString(r.Channel)
		}
		return s, nil
	case MyFlavorMariaDB:
		s := verb + " " + noun
		if r.Channel != "" {
			s += " " + MySQLString(r.Channel)
		}
		return s, nil
	}
	return "", errors.New("is this MySQL or MariaDB? They name a channel differently")
}

// MySQLReplication answers mysql.replication.
type MySQLReplication struct {
	Flavor  string `json:"flavor"`
	Version string `json:"version,omitempty"`
	// Legacy says the server wants START SLAVE rather than START REPLICA.
	Legacy bool `json:"legacy,omitempty"`
	// ServerID is @@server_id; BinaryLog says the binary log is on, the
	// position replicas read. File and Position are where it writes now.
	ServerID  int64  `json:"serverId"`
	BinaryLog bool   `json:"binaryLog"`
	Format    string `json:"format,omitempty"`
	File      string `json:"file,omitempty"`
	Position  int64  `json:"position,omitempty"`
	// GTIDMode is MySQL's gtid_mode; GTIDExecuted its executed set, or
	// MariaDB's gtid_binlog_pos.
	GTIDMode     string `json:"gtidMode,omitempty"`
	GTIDExecuted string `json:"gtidExecuted,omitempty"`
	// Replicas are those reading this server's binary log now.
	Replicas []MySQLReplicaConn `json:"replicas"`
	// Sources are what this server replicates from, one per channel.
	Sources []MySQLSourceChannel `json:"sources"`
	Missing []string             `json:"missing,omitempty"`
}

// MySQLReplicaConn is a replica reading this server's binary log.
type MySQLReplicaConn struct {
	Thread int64  `json:"thread"`
	User   string `json:"user,omitempty"`
	Host   string `json:"host,omitempty"`
	// ServerID is the replica's, when it registered one.
	ServerID int64 `json:"serverId,omitempty"`
	// TimeS is how long the dump thread has been in its state.
	TimeS int64  `json:"timeS"`
	State string `json:"state,omitempty"`
	GTID  bool   `json:"gtid,omitempty"`
}

// MySQLSourceChannel is one source this server replicates from.
type MySQLSourceChannel struct {
	Channel string `json:"channel"`
	Host    string `json:"host"`
	Port    int64  `json:"port,omitempty"`
	User    string `json:"user,omitempty"`
	// IORunning and SQLRunning are the receiver and applier threads:
	// "Yes", "No" or "Connecting".
	IORunning  string `json:"ioRunning"`
	SQLRunning string `json:"sqlRunning"`
	// LagS is Seconds_Behind_Source; nil when the server does not know
	// (a thread is stopped).
	LagS     *int64 `json:"lagS,omitempty"`
	DelayS   int64  `json:"delayS,omitempty"`
	IOError  string `json:"ioError,omitempty"`
	SQLError string `json:"sqlError,omitempty"`
	// SQLErrno is the applier's last error number.
	SQLErrno int64  `json:"sqlErrno,omitempty"`
	IOState  string `json:"ioState,omitempty"`
	SQLState string `json:"sqlState,omitempty"`
	// SourceFile and ReadPos are where the receiver has read to; ExecFile
	// and ExecPos where the applier has applied to.
	SourceFile string `json:"sourceFile,omitempty"`
	ReadPos    int64  `json:"readPos,omitempty"`
	ExecFile   string `json:"execFile,omitempty"`
	ExecPos    int64  `json:"execPos,omitempty"`
	// AutoPosition says it follows GTIDs rather than file and position.
	AutoPosition bool   `json:"autoPosition,omitempty"`
	Retrieved    string `json:"retrieved,omitempty"`
	Executed     string `json:"executed,omitempty"`
}
