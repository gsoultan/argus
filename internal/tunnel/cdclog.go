package tunnel

/*
The change capture watch on MySQL / MariaDB and MongoDB
(plans/cdc-watch/design.md, picture 04).

Neither keeps a slot for its readers. A binlog reader (Debezium, Maxwell, a
replica) or a change stream asks the server for what follows its own saved
position, and the server keeps only what its retention says: the binary
logs until binlog_expire_logs_seconds, the oplog until it is full. A reader
that stays away longer than that has lost its place and must take a new
snapshot, and nothing on the server says so: the reader is simply not
there.

So the agent reports who reads now, what the server keeps, and the
settings change capture depends on; the control plane remembers every
reader it has seen for 30 days and works out how long each one that went
away has left. The status step reads and changes nothing; there is no other
step for these engines.
*/

// MaxCDCReaders bounds the readers one status reports.
const MaxCDCReaders = 200

// MyCDCReader is a thread sending the binary log to a reader: a replica,
// or a tool that reads the binlog as one.
type MyCDCReader struct {
	// User is the account it signed in as; Host its address, without the
	// port.
	User string `json:"user"`
	Host string `json:"host,omitempty"`
	// GTID says it asked by GTID (Binlog Dump GTID) rather than by file
	// and position.
	GTID bool `json:"gtid"`
	// Seconds is how long the thread has been in its state; State what it
	// does ("Source has sent all binlog to replica; waiting for more
	// updates").
	Seconds int64  `json:"seconds"`
	State   string `json:"state,omitempty"`
}

// MyCDCStatus is what a status step found on a MySQL or MariaDB server.
type MyCDCStatus struct {
	Version string `json:"version"`
	// MariaDB says the server is MariaDB, whose settings are named apart.
	MariaDB bool `json:"mariadb"`
	// LogBin says binary logging is on: without it nothing can be read.
	LogBin bool `json:"logBin"`
	// Format is binlog_format (ROW, MIXED, STATEMENT); RowImage is
	// binlog_row_image (FULL, MINIMAL, NOBLOB).
	Format   string `json:"format"`
	RowImage string `json:"rowImage"`
	// GTIDMode is gtid_mode (ON, OFF…); empty on MariaDB, whose GTIDs are
	// always on.
	GTIDMode string `json:"gtidMode,omitempty"`
	// ExpireSeconds is how long binary logs are kept; 0 is for ever.
	ExpireSeconds int64 `json:"expireSeconds"`
	// Replica says this server replicates from another; LogReplicaUpdates
	// whether it writes what it applies to its own binary log, which a
	// reader of this server needs.
	Replica           bool `json:"replica"`
	LogReplicaUpdates bool `json:"logReplicaUpdates"`
	// Logs is how many binary logs the server keeps and their size;
	// OldestAt when the oldest was last written, which is about where the
	// binlog now begins. Empty when it could not be read.
	Logs       int    `json:"logs"`
	LogsBytes  int64  `json:"logsBytes"`
	OldestAt   string `json:"oldestAt,omitempty"`
	OldestName string `json:"oldestName,omitempty"`
	// Readers are the binlog dump threads now.
	Readers []MyCDCReader `json:"readers"`
	// Missing names what could not be read, and why.
	Missing []string `json:"missing,omitempty"`
}

// MongoCDCReader is a change stream open now.
type MongoCDCReader struct {
	App    string `json:"app,omitempty"`
	Client string `json:"client,omitempty"`
	User   string `json:"user,omitempty"`
	// NS is what it watches: a collection, a database ("orders.*"), or the
	// whole deployment ("*").
	NS string `json:"ns,omitempty"`
	// LastAt is when its cursor was last read from.
	LastAt string `json:"lastAt,omitempty"`
}

// MongoCDCStatus is what a status step found on a MongoDB deployment.
type MongoCDCStatus struct {
	Version string `json:"version"`
	// ReplicaSet is the replica set's name; empty for a standalone server,
	// which has no oplog and so no change streams.
	ReplicaSet string `json:"replicaSet,omitempty"`
	// State is this member's: PRIMARY, SECONDARY…
	State   string `json:"state,omitempty"`
	Members int    `json:"members"`
	// The oplog: its size limit, its size, and the time from its first
	// entry to its last, which is how long a reader may be away.
	OplogMaxBytes int64  `json:"oplogMaxBytes"`
	OplogBytes    int64  `json:"oplogBytes"`
	OplogFirstAt  string `json:"oplogFirstAt,omitempty"`
	OplogLastAt   string `json:"oplogLastAt,omitempty"`
	WindowSeconds int64  `json:"windowSeconds"`
	// PreImages counts the collections, on every database, that keep pre-
	// and post-images; PreImageExpire is the deployment's
	// expireAfterSeconds for them ("off" keeps them as long as the
	// oplog); PreImageBytes is what they take.
	PreImages      int    `json:"preImages"`
	PreImageExpire string `json:"preImageExpire,omitempty"`
	PreImageBytes  int64  `json:"preImageBytes"`
	// Readers are the change streams open now, on any database.
	Readers []MongoCDCReader `json:"readers"`
	Missing []string         `json:"missing,omitempty"`
}
