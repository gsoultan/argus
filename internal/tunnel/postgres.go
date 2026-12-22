package tunnel

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
)

/*
The postgres service's frames, after the header and answer.

The same framing as the terminal and files: type, length, payload.

	toward the agent     'q' PGRequest (JSON)
	toward the plane     'a' PGAnswer (JSON): cols, done, error, schema, ...
	                     'r' a batch of rows (binary, below), relayed to the
	                         browser untouched
	                     'l' PGRecord (JSON): one line of the statement
	                         recording, sent before the statement runs

A row batch is the request's id (uint32, big-endian), then rows one after
another, each cell an unsigned varint and its bytes:

	0          NULL
	n > 0      (n-1)>>1 bytes of text follow; (n-1)&1 says the value was cut
	           at MaxRowCell, or shorter so that its row fits one frame

The browser knows how many cells a row has from the "cols" answer. Values are
Postgres's own text format, so the agent decodes nothing and the browser shows
exactly what Postgres printed.
*/

// Postgres frame types.
const (
	FramePGRequest byte = 'q'
	FramePGAnswer  byte = 'a'
	FramePGRows    byte = 'r'
	FramePGRecord  byte = 'l'
	// FramePGAnswerPart is the front of an answer too large for one frame;
	// the FramePGAnswer that follows it carries the rest. See WriteAnswer.
	FramePGAnswerPart byte = 'p'
)

// PostgresService is the tunnel service name.
const PostgresService = "postgres"

// Limits on what one statement may move. MaxRowsCeiling is the most rows a
// person can ask to see; the database's own policy may set it lower.
const (
	// MaxCell is the longest value sent in full. A cell is for reading: a
	// larger one is cut and marked, and a person who needs it whole can
	// select a substring of it.
	MaxCell = 64 << 10
	// MaxRowCell is the longest Postgres value a row batch carries whole:
	// a jsonb document or a long text is worth reading in full, and one row
	// still fits one frame. A row whose values together would not fit has
	// its longest values cut to share what does.
	MaxRowCell = 192 << 10
	// RowBatchBytes is the size a batch is flushed at.
	RowBatchBytes = 128 << 10
	// RowBatchRows is the most rows in one batch, so the first screen of a
	// fast query paints before the rest has been read.
	RowBatchRows = 500
	// MaxRowsCeiling bounds MaxRows whatever a request asks for.
	MaxRowsCeiling = 100_000
	// DefaultMaxRows is what a request that names no limit gets.
	DefaultMaxRows = 1_000
	// MaxSQL bounds the text of one statement. A statement is recorded in
	// full or not run at all, and its recording line travels to the control
	// plane as one frame, so the bound is set by MaxFrame rather than by
	// what Postgres would take; RecordedTextFits is the exact check.
	MaxSQL = 192 << 10
	// MaxRecordLine is the longest recording line, without its newline: one
	// frame. VerifyPGRecording reads lines up to this and a little more.
	MaxRecordLine = MaxFrame
)

// recordLineOverhead is room for a recording line's fields other than its
// text: sequence, time, request, the two hashes, an error message.
const recordLineOverhead = 4 << 10

// ErrRecordTooLong is a recording line that would not fit in one frame. The
// line is not written, so the chain is unbroken and the statement it was
// about does not run.
var ErrRecordTooLong = errors.New("the statement is too long to be recorded in full, so it was not run; " +
	"split it into smaller statements")

// RecordedTextFits reports whether a statement or command's text fits in one
// recording line once JSON-encoded, which can make it up to six times longer
// (a quote is two bytes, a '<' six). Checked before anything runs, so a long
// statement gets a refusal rather than a session that ends.
func RecordedTextFits(text string) bool {
	if len(text) > MaxSQL {
		return false
	}
	b, err := json.Marshal(text)
	return err == nil && len(b)+recordLineOverhead <= MaxRecordLine
}

// MaxParams is how many values one statement may carry.
const MaxParams = 100

// PGParamArgs checks a request's values and returns them as ExecParams
// takes them, or the reason they cannot be used.
func PGParamArgs(params []*string) ([][]byte, string) {
	if len(params) == 0 {
		return nil, ""
	}
	if len(params) > MaxParams {
		return nil, fmt.Sprintf("a statement takes at most %d values", MaxParams)
	}
	args := make([][]byte, len(params))
	for i, p := range params {
		if p == nil {
			continue
		}
		if !utf8.ValidString(*p) || strings.IndexByte(*p, 0) >= 0 {
			return nil, fmt.Sprintf("value $%d is not valid text", i+1)
		}
		args[i] = []byte(*p)
	}
	return args, ""
}

// PGRequest is one thing the browser asks of a session.
type PGRequest struct {
	// ID ties answers and rows to the request. The browser numbers them.
	ID uint32 `json:"id"`
	// Op is run, check, cancel, schema or admin.
	Op string `json:"op"`
	// SQL is one statement, for run.
	SQL string `json:"sql,omitempty"`
	// Params are the values for $1, $2 … in SQL, as text, for run and
	// check; null is NULL. Postgres works out each one's type from where it
	// is used, so a value is data and never part of the statement.
	Params []*string `json:"params,omitempty"`
	// MaxRows is how many rows run sends before it stops the statement.
	MaxRows int `json:"maxRows,omitempty"`
	// Kind and Schema are what schema lists: "schemas", "objects" (in
	// Schema), "columns" (of Object in Schema) or "completion" (every
	// table, view, sequence and function the role may use, in every schema
	// it may use, plus its search_path, for the editor's autocomplete).
	Kind   string `json:"kind,omitempty"`
	Schema string `json:"schema,omitempty"`
	Object string `json:"object,omitempty"`
	// Admin is the operation, for admin. See PGAdminOp.
	Admin *PGAdminOp `json:"admin,omitempty"`
	// Confirm is the phrase the person typed to let a guarded statement run
	// (see GuardSQL), for run.
	Confirm string `json:"confirm,omitempty"`
	// Approval is the approved request a statement runs under, for run on a
	// database whose writes need one. The control plane checks it before the
	// request reaches the agent; the agent records it with the statement.
	Approval string `json:"approval,omitempty"`
	// RowCap is the most rows a statement run under Approval may change:
	// what the dry run counted when it was asked for. The control plane sets
	// it from the approval, whatever the browser sent; the agent rolls the
	// statement back when it changes more. Nil is no cap.
	RowCap *int64 `json:"rowCap,omitempty"`
	// Preview asks a check for the first rows the statement changes; see
	// PGPreview.
	Preview bool `json:"preview,omitempty"`
	// Whole asks for the rest of every value a row batch had to cut, as
	// "part" answers after the batch, up to MaxWholeValue a value, for run.
	Whole bool `json:"whole,omitempty"`
}

/*
Administrative operations: extensions and logical replication.

These do not run as the person's role. Installing most extensions, publishing
all tables and creating a subscription need more than the DBA level role
holds, and a subscription's connection string carries the publisher's
password, which must never be written into the recording. So the agent hands
each one to its pg-admin helper (the server's postgres account, a fixed list
of operations, never free SQL), records the statement with the password
already redacted, and refuses the whole thing unless the signed grant's level
is dba.
*/

// Admin operation kinds.
const (
	AdminExtensionList   = "extension.list"
	AdminExtensionCreate = "extension.create"
	AdminExtensionUpdate = "extension.update"
	AdminExtensionDrop   = "extension.drop"

	AdminPublicationList   = "publication.list"
	AdminPublicationCreate = "publication.create"
	AdminPublicationTables = "publication.tables"
	// AdminPublicationOptions changes what a publication sends (publish,
	// publish_via_partition_root); the one change an all-tables one allows.
	AdminPublicationOptions = "publication.options"
	AdminPublicationDrop    = "publication.drop"

	AdminSubscriptionList       = "subscription.list"
	AdminSubscriptionCreate     = "subscription.create"
	AdminSubscriptionConnection = "subscription.connection"
	AdminSubscriptionEnable     = "subscription.enable"
	AdminSubscriptionDisable    = "subscription.disable"
	AdminSubscriptionRefresh    = "subscription.refresh"
	// AdminSubscriptionPublications re-points a subscription at another
	// set of the publisher's publications; AdminSubscriptionOptions sets
	// its slot and how it applies (synchronous_commit, binary, streaming,
	// disable_on_error).
	AdminSubscriptionPublications = "subscription.publications"
	AdminSubscriptionOptions      = "subscription.options"
	AdminSubscriptionDrop         = "subscription.drop"
	// AdminSubscriptionWhy reads why a subscription stopped: the last apply
	// error the server logged for it, with its table and the LSN of the
	// transaction it failed in. AdminSubscriptionSkip skips that one
	// transaction (ALTER SUBSCRIPTION … SKIP) and turns the subscription
	// back on; what the transaction changed never reaches this database.
	AdminSubscriptionWhy  = "subscription.why"
	AdminSubscriptionSkip = "subscription.skip"

	// AdminNetwork reads which machines can connect: listen_addresses,
	// Argus's pg_hba.conf lines and the server's firewall. AdminNetworkSet
	// changes them (see pgnetwork.go).
	AdminNetwork    = "network"
	AdminNetworkSet = "network.set"
)

// PGAdminOp is one administrative operation. Only the fields its Kind uses
// are read; the rest are ignored.
type PGAdminOp struct {
	Kind string `json:"kind"`
	// Preview asks for the statement that would run, redacted, without
	// running or recording it.
	Preview bool `json:"preview,omitempty"`
	// Name is the extension, publication or subscription.
	Name string `json:"name,omitempty"`
	// Schema and Version are for extension.create; Version also for
	// extension.update (empty updates to the default version).
	Schema  string `json:"schema,omitempty"`
	Version string `json:"version,omitempty"`
	// Cascade drops what depends on an extension, or installs what one
	// depends on.
	Cascade bool `json:"cascade,omitempty"`
	// AllTables or Tables ("schema.table") say what a publication covers;
	// Publish is the subset of insert, update, delete, truncate it sends.
	AllTables bool     `json:"allTables,omitempty"`
	Tables    []string `json:"tables,omitempty"`
	Publish   []string `json:"publish,omitempty"`
	// ViaRoot is publish_via_partition_root, for publication.options; nil
	// leaves it.
	ViaRoot *bool `json:"viaRoot,omitempty"`
	// Pool is for pooling.setup and pooling.remove (pgpool.go).
	Pool *PGPoolSpec `json:"pool,omitempty"`
	// PITR is for the point-in-time operations (pgpitr.go).
	PITR *PGPITRSpec `json:"pitr,omitempty"`
	// Subscription: the publisher and its publications.
	Conn         *PGConnInfo `json:"conn,omitempty"`
	Publications []string    `json:"publications,omitempty"`
	CopyData     *bool       `json:"copyData,omitempty"`
	CreateSlot   *bool       `json:"createSlot,omitempty"`
	Enabled      *bool       `json:"enabled,omitempty"`
	Connect      *bool       `json:"connect,omitempty"`
	SlotName     string      `json:"slotName,omitempty"`
	// SlotType (physical or logical) and Plugin (a logical slot's output
	// plugin, pgoutput when empty) are for slot.create.
	SlotType string `json:"slotType,omitempty"`
	Plugin   string `json:"plugin,omitempty"`
	// Refresh is whether subscription.publications also refreshes (the
	// default, true, needs the subscription enabled); CopyData goes with it.
	Refresh *bool `json:"refresh,omitempty"`
	// For subscription.options. Each is left alone when empty or nil;
	// SlotName "NONE" forgets the slot (the subscription must be disabled).
	SyncCommit     string `json:"syncCommit,omitempty"`
	Streaming      string `json:"streaming,omitempty"`
	Binary         *bool  `json:"binary,omitempty"`
	DisableOnError *bool  `json:"disableOnError,omitempty"`
	// PublisherGone drops a subscription without contacting the publisher
	// to remove its slot: the slot is then the publisher's to clean up.
	PublisherGone bool `json:"publisherGone,omitempty"`
	// LSN is the publisher transaction subscription.skip skips: the
	// "finished at" of the error that stopped it.
	LSN string `json:"lsn,omitempty"`
	// For network.set: who may connect, the server's addresses Postgres
	// listens on, the machines let in, the server's name typed to open it
	// to anywhere, and whether Postgres may be restarted to listen anew.
	Reach     string   `json:"reach,omitempty"`
	Addresses []string `json:"addresses,omitempty"`
	Sources   []string `json:"sources,omitempty"`
	Confirm   string   `json:"confirm,omitempty"`
	Restart   bool     `json:"restart,omitempty"`
	// HBA is for hba.set (see pghba.go).
	HBA *PGHBAChange `json:"hba,omitempty"`
	// Settings are for settings.set (see pgsettings.go).
	Settings []PGSettingChange `json:"settings,omitempty"`
	// Conns is for the connection operations (see pgconns.go).
	Conns *PGConnsSpec `json:"conns,omitempty"`
	// Roles and privileges (see pgroles.go): the role to create, change,
	// drop or describe; a membership; a grant or revoke.
	RoleSpec  *PGRoleSpec   `json:"role,omitempty"`
	Member    *PGMemberSpec `json:"member,omitempty"`
	GrantSpec *PGGrantSpec  `json:"grant,omitempty"`
	// SQL Server logins and access (see mssqlaccess.go): the user or role,
	// and a grant, revoke or deny. Membership is Member.
	Principal *MSSQLPrincipalSpec `json:"principal,omitempty"`
	MSGrant   *MSSQLGrantSpec     `json:"msGrant,omitempty"`
	// SQL Server's DBA tools (see mssqldba.go).
	MSDBA  *MSSQLDBASpec  `json:"msdba,omitempty"`
	MSRepl *MSSQLReplSpec `json:"msrepl,omitempty"`
	// MyKill is the thread a MySQL kill stops (see mysqlactivity.go).
	MyKill *MySQLKillSpec `json:"myKill,omitempty"`
	// MyAccount, MyMember and MyGrant are a MySQL access change (see
	// mysqlaccess.go).
	MyAccount *MySQLAccountSpec `json:"myAccount,omitempty"`
	MyMember  *MySQLMemberSpec  `json:"myMember,omitempty"`
	MyGrant   *MySQLGrantSpec   `json:"myGrant,omitempty"`
	// MyRepl is the channel a MySQL replication start or stop acts on.
	MyRepl *MySQLReplSpec `json:"myRepl,omitempty"`
	// MyCheck is what a MySQL CHECK TABLE checks; MyEvent the event an
	// enable or disable acts on (see mysqlintegrity.go).
	MyCheck *MySQLCheckSpec `json:"myCheck,omitempty"`
	MyEvent *MySQLEventSpec `json:"myEvent,omitempty"`
}

// PGConnInfo is a publisher, as fields. The helper turns it into a libpq
// connection string; the password is the only secret and is never stored or
// echoed by Argus.
type PGConnInfo struct {
	Host     string `json:"host"`
	Port     int    `json:"port,omitempty"`
	DBName   string `json:"dbname"`
	User     string `json:"user"`
	Password string `json:"password,omitempty"`
	SSLMode  string `json:"sslmode,omitempty"`
}

// Mutates says whether the operation changes the database; a list does not,
// and is neither recorded nor audited.
func (o *PGAdminOp) Mutates() bool {
	switch o.Kind {
	case AdminConns, AdminExtensionList, AdminPublicationList, AdminSubscriptionList, AdminSubscriptionWhy, AdminSlotList, AdminNetwork, AdminHBA, AdminPoolerStats, AdminPoolingList, AdminPITRStatus, AdminMySQLPerf, AdminMySQLActivity, AdminMyAccounts, AdminMyObjects, AdminMySQLRepl, AdminMySQLIntegrity, AdminMySQLEvents, AdminClickHousePerf,
		AdminRoleList, AdminRolePrivileges, AdminGrantObjects,
		AdminMSPrincipals, AdminMSPermissions, AdminMSObjects,
		AdminMSActivity, AdminMSPerformance, AdminMSIndexes, AdminMSIntegrity, AdminMSJobs, AdminMSSettings, AdminMSHealth,
		AdminMSReplication:
		return false
	}
	return true
}

// Redacted is a copy safe to log: the same operation without the password.
func (o *PGAdminOp) Redacted() PGAdminOp {
	c := *o
	if c.Conn != nil {
		cc := *c.Conn
		if cc.Password != "" {
			cc.Password = "[redacted]"
		}
		c.Conn = &cc
	}
	if c.Pool != nil && c.Pool.Password != "" {
		p := *c.Pool
		p.Password = "[redacted]"
		c.Pool = &p
	}
	if c.RoleSpec != nil && c.RoleSpec.Password != "" {
		r := *c.RoleSpec
		r.Password = "[redacted]"
		c.RoleSpec = &r
	}
	if c.Principal != nil && c.Principal.Password != "" {
		p := *c.Principal
		p.Password = PasswordRedacted
		c.Principal = &p
	}
	if c.MyAccount != nil && c.MyAccount.Password != "" {
		a := *c.MyAccount
		a.Password = PasswordRedacted
		c.MyAccount = &a
	}
	if c.MSRepl != nil && c.MSRepl.Password != "" {
		r := *c.MSRepl
		r.Password = PasswordRedacted
		c.MSRepl = &r
	}
	return c
}

// PGColumn is one column of a result.
type PGColumn struct {
	Name string `json:"name"`
	Type string `json:"type"`
	// Table and Attnum are where a column came from when it is a plain
	// table column (pg_class oid and attribute number), as Postgres reports
	// them; both are absent for an expression. The console uses them to find
	// foreign keys and primary keys for what a query returned.
	Table  uint32 `json:"table,omitempty"`
	Attnum uint16 `json:"attnum,omitempty"`
}

// PGObject is one item in the object tree.
type PGObject struct {
	Name string `json:"name"`
	// Kind is schema, table, view, matview, function, sequence or column.
	Kind string `json:"kind"`
	// Detail is the column's type, a function's arguments, a schema's owner,
	// or a table's, materialized view's or sequence's size on disk (with its
	// indexes and TOAST; a partitioned table's is the sum of its partitions).
	Detail string `json:"detail,omitempty"`
	// Count is how many tables a schema holds, or a table's estimated rows.
	Count int64 `json:"count,omitempty"`
	// Schema is the object's schema, set only in a completion answer, which
	// spans schemas. Its "path" entries name the role's search_path in order.
	Schema string `json:"schema,omitempty"`
	// Owner is who owns a table, view, sequence or function, in an objects
	// answer. Empty where the engine has no owners (MySQL).
	Owner string `json:"owner,omitempty"`
	// OwnerViaSchema says the owner is the schema's, the object having
	// none of its own (SQL Server).
	OwnerViaSchema bool `json:"ownerViaSchema,omitempty"`
	// Created and Altered are when the object was made and its definition
	// last changed, in the server's local time as YYYY-MM-DDTHH:MM:SS.
	// Empty where the engine does not record it: Postgres never does.
	Created string `json:"created,omitempty"`
	Altered string `json:"altered,omitempty"`
}

// PGAnswer is the agent's reply to a request, or news about the session.
type PGAnswer struct {
	ID uint32 `json:"id"`
	// Type is ready, cols, done, error, schema, admin, check or part.
	Type string     `json:"type"`
	Cols []PGColumn `json:"cols,omitempty"`
	// Tag is Postgres's command tag: "SELECT 214", "UPDATE 1".
	Tag  string `json:"tag,omitempty"`
	Rows int64  `json:"rows,omitempty"`
	MS   int64  `json:"ms,omitempty"`
	// More says another part of this answer follows, with the same ID: a
	// schema answer too long for one frame is sent in parts.
	More bool `json:"more,omitempty"`
	// Truncated says the statement was stopped at MaxRows.
	Truncated bool `json:"truncated,omitempty"`
	// Error, Code (SQLSTATE) and Position (1-based, in characters) describe
	// a failure the way Postgres reported it.
	Error    string `json:"error,omitempty"`
	Code     string `json:"code,omitempty"`
	Position int    `json:"position,omitempty"`
	Detail   string `json:"detail,omitempty"`
	Hint     string `json:"hint,omitempty"`
	// Objects answers schema.
	Objects []PGObject `json:"objects,omitempty"`
	// Admin answers admin: the list, or the statement that ran (redacted).
	Admin json.RawMessage `json:"admin,omitempty"`
	// Approve is the text an approval is asked for, with a GuardNeedsApproval
	// refusal of a change that is not a statement (a network change).
	Approve string `json:"approve,omitempty"`
	// Ready carries what the session opened as.
	Role     string `json:"role,omitempty"`
	Level    string `json:"level,omitempty"`
	Version  string `json:"version,omitempty"`
	Session  string `json:"session,omitempty"`
	ReadOnly bool   `json:"readOnly,omitempty"`
	// Via says how the session reached Postgres: "pgbouncer" or "direct".
	Via string `json:"via,omitempty"`
	// Full says Postgres refused the session's own connection with 53300:
	// the session opened without one, for the connection operations only
	// (see pgconns.go).
	Full bool `json:"full,omitempty"`
	// Levels names the level roles of this database, read to dba, so the
	// console's administration panels can speak of them without guessing.
	Levels map[string]string `json:"levels,omitempty"`
	// Guard is why a run was stopped before it reached Postgres, on an error
	// whose Code is one of the Guard* codes.
	Guard *PGGuard `json:"guard,omitempty"`
	// Check answers check.
	Check *PGCheck `json:"check,omitempty"`
	// Part is a piece of a value a row batch cut, for a run that asked for
	// Whole: appended to the cell in order, the value is whole at Last.
	Part *PGPart `json:"part,omitempty"`
	// Trash is what a DELETE, DROP or TRUNCATE put in the database's trash
	// instead of losing it, on done.
	Trash []PGTrashItem `json:"trash,omitempty"`
	// Notices are the warnings and notices Postgres sent while the statement
	// ran, on done and error. A GRANT the session's role may not give ends
	// "done" with only a WARNING saying nothing was granted; without these the
	// console would call it a success.
	Notices []PGNotice `json:"notices,omitempty"`
}

// PGNotice is one NoticeResponse: a WARNING, NOTICE or INFO Postgres sent
// alongside a statement that otherwise succeeded.
type PGNotice struct {
	Severity string `json:"severity"`
	Code     string `json:"code,omitempty"`
	Message  string `json:"message"`
	Detail   string `json:"detail,omitempty"`
	Hint     string `json:"hint,omitempty"`
}

// Bounds on what one statement's notices may carry: a DO block can RAISE
// NOTICE in a loop, and every one would otherwise go to the browser and the
// recording.
const (
	MaxPGNotices    = 20
	MaxPGNoticeText = 1000
)

// NoGrantCode is SQLSTATE 01007, warning_privilege_not_granted: a GRANT that
// ran and granted less than it named, often nothing.
const NoGrantCode = "01007"

// PGTrashItem is one thing in a database's trash (the argus_trash schema):
// rows a DELETE removed, a dropped table or schema, or a table's rows from
// before it was emptied. It can be put back until it expires.
type PGTrashItem struct {
	ID int64 `json:"id"`
	// Kind is rows, table, schema or empty.
	Kind string `json:"kind"`
	// Source is what it was: schema.table, or the schema.
	Source string `json:"source"`
	Rows   int64  `json:"rows,omitempty"`
	// Expires is when it is removed for good, RFC 3339.
	Expires string `json:"expires"`
}

// PGCheck is what a statement would do, learned by running it and rolling
// it back. Tables counts every table it touched, cascades and triggers
// included, from Postgres's own per-transaction statistics.
type PGCheck struct {
	Class SQLClass `json:"class"`
	// Rows is what the statement itself reports: the command tag's count.
	Rows   int64          `json:"rows"`
	Tag    string         `json:"tag,omitempty"`
	Tables []PGCheckTable `json:"tables,omitempty"`
	// Guard is set when running the statement as written would be stopped.
	Guard *PGGuard `json:"guard,omitempty"`
	// Preview is the first rows it changed, when the check asked for them.
	Preview *PGPreview `json:"preview,omitempty"`
}

// PreviewRows and PreviewValue bound a check's preview: the rows an approver
// sees, not a copy of the table.
const (
	PreviewRows  = 20
	PreviewValue = 200
)

// PGPreview is the first rows a checked statement changed: as they are after
// an INSERT or UPDATE, and as they were before a DELETE.
type PGPreview struct {
	// Change is insert, update or delete.
	Change  string      `json:"change"`
	Columns []string    `json:"columns"`
	Rows    [][]*string `json:"rows"`
}

// PGCheckTable is one table a checked statement touched.
type PGCheckTable struct {
	Name     string `json:"name"`
	Inserted int64  `json:"inserted,omitempty"`
	Updated  int64  `json:"updated,omitempty"`
	Deleted  int64  `json:"deleted,omitempty"`
	// Estimate is Postgres's estimate of the table's rows (reltuples).
	Estimate int64 `json:"estimate,omitempty"`
}

// PGRecord is one line of a database session's recording. Each line carries
// the hash of the line before it, so a line removed or changed breaks every
// hash after it.
type PGRecord struct {
	Seq  int64  `json:"seq"`
	Time string `json:"t"`
	// Kind is open, stmt, check, admin, done, error, cancel or close. An
	// admin line is an administrative operation run through the agent's
	// helper as the server's postgres account, not as the person's role. A
	// check line is a statement run inside a transaction that was then rolled
	// back, so nothing it did remains; its done line says what it would do.
	Kind string `json:"kind"`
	// SQL is the statement, on stmt and admin. On admin any password in it
	// is already [redacted]; the real statement never reaches the recording.
	SQL string `json:"sql,omitempty"`
	// Params are the values the statement ran with, on stmt and check.
	Params []*string `json:"params,omitempty"`
	// Ran is what Argus ran in the statement's place, on stmt, when it did:
	// a DELETE that keeps a copy of the rows, a DROP or TRUNCATE that moves
	// what it would remove into the trash.
	Ran string `json:"ran,omitempty"`
	// Approval is the approved request the statement ran under, on stmt.
	Approval string `json:"approval,omitempty"`
	// Request ties stmt, done and error together.
	Request uint32 `json:"req,omitempty"`
	Tag     string `json:"tag,omitempty"`
	Rows    int64  `json:"rows,omitempty"`
	MS      int64  `json:"ms,omitempty"`
	// ResultSHA256 is the hash of the rows exactly as they were sent.
	ResultSHA256 string `json:"result,omitempty"`
	Code         string `json:"code,omitempty"`
	Error        string `json:"error,omitempty"`
	Truncated    bool   `json:"truncated,omitempty"`
	// Notices are what Postgres warned about, on done and error.
	Notices []PGNotice `json:"notices,omitempty"`
	// Actor, Role and Level are set on open.
	Actor string `json:"actor,omitempty"`
	Role  string `json:"role,omitempty"`
	Level string `json:"level,omitempty"`
	Grant string `json:"grant,omitempty"`
	// Prev is the previous line's hash; Hash is this line's, over the line
	// with Hash empty.
	Prev string `json:"prev"`
	Hash string `json:"hash,omitempty"`
}

// GrantDB is what a postgres grant opens. Every field is signed, so the
// agent connects where the control plane's database says and nowhere a relay
// would prefer.
type GrantDB struct {
	// ID is the database's id in the control plane.
	ID string `json:"id"`
	// Name is the database to connect to.
	Name string `json:"name"`
	// Host is 127.0.0.1, ::1, localhost, or an absolute socket directory.
	Host string `json:"host"`
	Port int    `json:"port"`
	// PoolHost and PoolPort are a PgBouncer in front of the database, on the
	// same machine, that sessions should go through when set. Provisioning
	// always goes to Postgres itself. See the agent's pooled statement path.
	PoolHost string `json:"poolHost,omitempty"`
	PoolPort int    `json:"poolPort,omitempty"`
	// Level is read, write, owner or dba.
	Level string `json:"level"`
	// Policy is what the session must enforce.
	StatementTimeoutMS int `json:"stmtTimeoutMs,omitempty"`
	IdleTxTimeoutMS    int `json:"idleTxTimeoutMs,omitempty"`
	MaxRows            int `json:"maxRows,omitempty"`
	IdleTimeoutS       int `json:"idleTimeoutS,omitempty"`
	MaxSessionS        int `json:"maxSessionS,omitempty"`
	// Engine is postgres, redis, rabbitmq or mysql; empty is postgres, which is all
	// a grant could name before the others. A grant is spent only by the
	// service of its engine.
	Engine string `json:"engine,omitempty"`
	// ConfigPath is the server's redis.conf, read by the agent for the
	// admin password, or a MySQL option file ([client] user and password)
	// the agent signs in to MySQL with; neither leaves the server.
	ConfigPath string `json:"configPath,omitempty"`
	// KeysLimit is the largest Redis db KEYS may run on. 0 = the default.
	KeysLimit int `json:"keysLimit,omitempty"`
	// AnswerParts says the control plane joins an answer sent in parts
	// (FramePGAnswerPart). Without it an agent sends an answer that does
	// not fit one frame as an error instead, since a control plane that
	// predates parts would drop them.
	AnswerParts bool `json:"answerParts,omitempty"`
	// RedisRules are the ACL rules an admin set for this entry and level,
	// key patterns included; nil is Argus's own (RedisLevelRules).
	RedisRules []string `json:"redisRules,omitempty"`
	// ChangesNeedApproval says a Redis bulk, configuration or ACL change,
	// or a MongoDB, RabbitMQ or Kafka network change, runs only with an approval the control
	// plane checked.
	ChangesNeedApproval bool `json:"changesNeedApproval,omitempty"`
}

// EngineOf is the grant's engine, with the old empty value read as postgres.
func (d GrantDB) EngineOf() string {
	if d.Engine == "" {
		return EnginePostgres
	}
	return d.Engine
}

// Postgres access levels, least to most.
const (
	LevelRead  = "read"
	LevelWrite = "write"
	LevelOwner = "owner"
	LevelDBA   = "dba"
)

// LevelRank orders levels; zero is not a level.
func LevelRank(level string) int {
	switch level {
	case LevelRead:
		return 1
	case LevelWrite:
		return 2
	case LevelOwner:
		return 3
	case LevelDBA:
		return 4
	}
	return 0
}

var roleName = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// ValidPersonalRole reports whether name may be a person's role: a plain,
// unquoted identifier that is not one of Postgres's or Argus's own.
func ValidPersonalRole(name string) bool {
	if !roleName.MatchString(name) {
		return false
	}
	for _, p := range []string{"pg_", "argus_"} {
		if strings.HasPrefix(name, p) {
			return false
		}
	}
	switch name {
	case "postgres", "public", "current_user", "session_user", "current_role", "none", "all":
		return false
	}
	return true
}

// PersonalRole turns a login name into a role name: lowercased, anything
// outside [a-z0-9_] replaced by an underscore. Empty when nothing usable is
// left.
func PersonalRole(login string) string {
	login = strings.ToLower(login)
	if i := strings.IndexByte(login, '@'); i >= 0 {
		login = login[:i]
	}
	b := make([]byte, 0, len(login))
	for i := 0; i < len(login) && len(b) < 63; i++ {
		c := login[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' {
			b = append(b, c)
		} else {
			b = append(b, '_')
		}
	}
	name := string(b)
	if strings.Trim(name, "_") == "" {
		return ""
	}
	if name[0] >= '0' && name[0] <= '9' {
		name = "u" + name
		if len(name) > 63 {
			name = name[:63]
		}
	}
	if !ValidPersonalRole(name) {
		name = "u_" + name
		if len(name) > 63 {
			name = name[:63]
		}
	}
	if !ValidPersonalRole(name) {
		return ""
	}
	return name
}

// PgBouncer in front of a database authenticates Argus roles with auth_query.
// The lookup is a SECURITY DEFINER function that answers only for roles Argus
// made for people, and for the application roles an admin made or named as a
// database's owner in Argus (members of PoolerAppsRole, never a superuser),
// so PgBouncer's auth_user learns nothing about anyone else's password.
// The agent creates it before every pooled session; the console shows the
// same statements for the one-time setup, and these are the only copy.
const (
	// PoolerAuthRole is what PgBouncer's auth_user must be a member of.
	PoolerAuthRole = "argus_pgbouncer"
	// PoolerAuthQuery is the auth_query line for pgbouncer.ini.
	PoolerAuthQuery = "SELECT usename, passwd FROM argus_auth.pgbouncer_lookup($1)"
	// PoolerAuthMarker is the role comment Argus leaves on PoolerAuthRole.
	PoolerAuthMarker = "argus-managed pgbouncer auth"
)

// PoolerAppsSetupSQL makes PoolerAppsRole: no login, no privileges, only a
// list of application roles Argus's PgBouncer lookup also answers for.
func PoolerAppsSetupSQL() []string {
	return []string{`DO $argus$ BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '` + PoolerAppsRole + `') THEN
    CREATE ROLE ` + PoolerAppsRole + ` NOLOGIN;
    COMMENT ON ROLE ` + PoolerAppsRole + ` IS '` + PoolerAuthMarker + `: application roles';
  END IF;
END $argus$`}
}

// PoolerAuthSetupSQL is the setup, as statements. Every one is safe to run
// again. The role comment starts with "argus-managed", which is how the
// agent tells its roles from everyone else's.
func PoolerAuthSetupSQL() []string {
	return []string{
		`DO $argus$ BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '` + PoolerAuthRole + `') THEN
    CREATE ROLE ` + PoolerAuthRole + ` NOLOGIN;
    COMMENT ON ROLE ` + PoolerAuthRole + ` IS '` + PoolerAuthMarker + `';
  END IF;
END $argus$`,
		`CREATE SCHEMA IF NOT EXISTS argus_auth`,
		`REVOKE ALL ON SCHEMA argus_auth FROM PUBLIC`,
		`CREATE OR REPLACE FUNCTION argus_auth.pgbouncer_lookup(p_user text)
  RETURNS TABLE(usename name, passwd text)
  LANGUAGE sql SECURITY DEFINER STABLE STRICT
  SET search_path = pg_catalog
AS $f$
  SELECT s.usename, s.passwd FROM pg_shadow s
  WHERE s.usename = p_user
    AND ((pg_has_role(s.usename, 'argus_people', 'MEMBER')
          AND coalesce(shobj_description(s.usesysid, 'pg_authid'), '') LIKE 'argus-managed%')
      OR (NOT s.usesuper AND EXISTS (SELECT 1 FROM pg_auth_members m JOIN pg_roles g ON g.oid = m.roleid
            WHERE g.rolname = '` + PoolerAppsRole + `' AND m.member = s.usesysid)))
$f$`,
		`REVOKE ALL ON FUNCTION argus_auth.pgbouncer_lookup(text) FROM PUBLIC`,
		`GRANT USAGE ON SCHEMA argus_auth TO ` + PoolerAuthRole,
		`GRANT EXECUTE ON FUNCTION argus_auth.pgbouncer_lookup(text) TO ` + PoolerAuthRole,
	}
}

// LocalPGHost reports whether host is somewhere on this machine. An agent
// only ever connects to its own server's Postgres, so a grant cannot turn it
// into a way to reach the rest of the network.
func LocalPGHost(host string) bool {
	switch host {
	case "127.0.0.1", "::1", "localhost":
		return true
	}
	return strings.HasPrefix(host, "/") && !strings.Contains(host, "..")
}

// RemotePGHost reports whether host is a plain hostname or IP address, the
// way a pgbouncer.ini names a Postgres on another server. A grant may name
// one, but the agent signs in there only when a PgBouncer on its own server
// sends to that host and port (agent/pgremote.go).
func RemotePGHost(host string) bool {
	if host == "" || len(host) > 253 || LocalPGHost(host) || strings.HasPrefix(host, "-") {
		return false
	}
	for _, c := range host {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '-', c == ':', c == '_':
		default:
			return false
		}
	}
	return true
}

// PGPart is the next piece of one cut value: Row counts the statement's
// rows from 0, Col its columns from 0.
type PGPart struct {
	Row  int64  `json:"row"`
	Col  int    `json:"col"`
	Text string `json:"text"`
	Last bool   `json:"last,omitempty"`
}

const (
	// MaxWholeValue is the longest value a run asking for Whole receives in
	// full. A longer one stays cut.
	MaxWholeValue = 16 << 20
	// MaxWholeResult bounds what one statement sends in parts, all values
	// together, so a result of many long documents cannot fill the browser.
	MaxWholeResult = 64 << 20
	// PartChunk is the most text one part carries: escaped as JSON it still
	// fits a frame (PartAnswers halves a piece that would not).
	PartChunk = 96 << 10
)

// PartAnswers splits the rest of a value, from the byte at kept, into part
// answers for request id, each fitting one frame. Pieces end on a UTF-8
// boundary.
func PartAnswers(id uint32, row int64, col int, value []byte, kept int) [][]byte {
	var out [][]byte
	for at := kept; at < len(value); {
		n := min(PartChunk, len(value)-at)
		for {
			piece := value[at : at+n]
			if at+n < len(value) {
				piece = trimUTF8(piece)
			}
			if len(piece) == 0 { // a lone rune longer than the chunk: never with n >= 4
				piece = value[at : at+min(4, len(value)-at)]
			}
			b, _ := json.Marshal(PGAnswer{ID: id, Type: "part", Part: &PGPart{Row: row, Col: col, Text: string(piece), Last: at+len(piece) == len(value)}})
			if len(b) <= MaxFrame || n <= 1024 {
				out = append(out, b)
				at += len(piece)
				break
			}
			n /= 2
		}
	}
	return out
}

// RowEncoder builds row batches. The zero value is not ready; use
// NewRowEncoder. It reuses its buffer between batches.
type RowEncoder struct {
	buf  []byte
	rows int
	tmp  [binary.MaxVarintLen64]byte
}

// NewRowEncoder starts batches for request id.
func NewRowEncoder(id uint32) *RowEncoder {
	e := &RowEncoder{buf: make([]byte, 4, MaxFrame)}
	binary.BigEndian.PutUint32(e.buf, id)
	return e
}

// rowBudget is what one row's values may take: a frame, less the id and a
// varint for every cell.
func rowBudget(n int) int { return MaxFrame - 4 - n*binary.MaxVarintLen64 }

// cellLimit is the longest any one value of the row may be: MaxRowCell, or
// less when the row's values together would not fit a frame. Then the
// longest are cut to the same length, and the short ones stay whole.
func cellLimit(cells [][]byte) int {
	budget := rowBudget(len(cells))
	total := func(limit int) int {
		t := 0
		for _, c := range cells {
			t += min(len(c), limit)
		}
		return t
	}
	if total(MaxRowCell) <= budget {
		return MaxRowCell
	}
	lo, hi := 0, MaxRowCell
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if total(mid) <= budget {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo
}

// Fits reports whether a row can join the batch without the batch growing
// past one frame. A batch with no rows takes any row: Add cuts it to fit.
func (e *RowEncoder) Fits(cells [][]byte) bool {
	if e.rows == 0 {
		return true
	}
	limit := cellLimit(cells)
	n := len(e.buf)
	for _, c := range cells {
		n += binary.MaxVarintLen64 + min(len(c), limit)
	}
	return n <= MaxFrame
}

// Add appends one row. A nil cell is NULL. It returns, for each cell it
// cut, how many bytes it kept (indexed by column), or nil when it cut none.
func (e *RowEncoder) Add(cells [][]byte) (kept map[int]int) {
	limit := cellLimit(cells)
	for i, c := range cells {
		if c == nil {
			e.buf = append(e.buf, 0)
			continue
		}
		cut := uint64(0)
		if len(c) > limit {
			c = trimUTF8(c[:limit])
			cut = 1
			if kept == nil {
				kept = map[int]int{}
			}
			kept[i] = len(c)
		}
		n := binary.PutUvarint(e.tmp[:], (uint64(len(c))<<1|cut)+1)
		e.buf = append(e.buf, e.tmp[:n]...)
		e.buf = append(e.buf, c...)
	}
	e.rows++
	return kept
}

// Full reports whether the batch should be sent now.
func (e *RowEncoder) Full() bool { return e.rows >= RowBatchRows || len(e.buf) >= RowBatchBytes }

// Rows is how many rows the batch holds.
func (e *RowEncoder) Rows() int { return e.rows }

// Batch is the frame payload. Valid until Reset.
func (e *RowEncoder) Batch() []byte { return e.buf }

// Reset empties the batch, keeping the id and the buffer.
func (e *RowEncoder) Reset() { e.buf = e.buf[:4]; e.rows = 0 }

// trimUTF8 drops a partial UTF-8 sequence at the end of b, so a cut value is
// still text.
func trimUTF8(b []byte) []byte {
	for i := 0; i < 4 && len(b) > 0; i++ {
		c := b[len(b)-1-i]
		if c < 0x80 {
			return b
		}
		if c >= 0xC0 {
			// The start of a sequence: keep it only if it is complete.
			need := 2
			switch {
			case c >= 0xF0:
				need = 4
			case c >= 0xE0:
				need = 3
			}
			if i+1 >= need {
				return b
			}
			return b[:len(b)-1-i]
		}
	}
	return b
}

// DecodeRows reads a batch back: the request id and its rows. For tests and
// for the control plane's checks; the browser has its own decoder.
func DecodeRows(p []byte, cols int) (uint32, [][]*string, error) {
	if len(p) < 4 || cols <= 0 {
		return 0, nil, errors.New("tunnel: short row batch")
	}
	id := binary.BigEndian.Uint32(p)
	p = p[4:]
	var out [][]*string
	for len(p) > 0 {
		row := make([]*string, cols)
		for i := 0; i < cols; i++ {
			v, n := binary.Uvarint(p)
			if n <= 0 {
				return id, out, errors.New("tunnel: bad cell length")
			}
			p = p[n:]
			if v == 0 {
				continue
			}
			l := (v - 1) >> 1
			if l > uint64(len(p)) {
				return id, out, errors.New("tunnel: cell runs past the batch")
			}
			s := string(p[:l])
			row[i] = &s
			p = p[l:]
		}
		out = append(out, row)
	}
	return id, out, nil
}

// PGVerification is what checking a database recording's chain found.
type PGVerification struct {
	// OK is true when every line's hash is right and the last one is Head.
	OK bool
	// Lines is how many records were read.
	Lines int
	// Head is the last line's hash as computed, which an intact recording
	// shares with what the agent sealed.
	Head string
	// Broken is the sequence number of the first line whose hash or prev
	// link did not hold, or 0 when all held.
	Broken int64
}

// VerifyPGRecording recomputes a database recording's hash chain. A line is
// verified by hashing it with its hash field cleared and comparing; each
// line must also name the previous line's hash. expectedHead empty means
// compute only.
//
// Memory is one line at a time, whatever the recording's size.
func VerifyPGRecording(r io.Reader, expectedHead string) (PGVerification, error) {
	sc := bufio.NewScanner(r)
	// Any line an agent can send fits. This was 2*MaxCell+64KB, below
	// MaxFrame, so a long statement the agent recorded and sent whole
	// failed verification here as "token too long".
	sc.Buffer(make([]byte, 0, 64*1024), MaxRecordLine+64*1024)
	var v PGVerification
	prev := ""
	for sc.Scan() {
		line := sc.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var rec PGRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			return v, fmt.Errorf("line %d: %w", v.Lines+1, err)
		}
		v.Lines++
		want := rec.Hash
		rec.Hash = ""
		body, err := json.Marshal(rec)
		if err != nil {
			return v, err
		}
		sum := sha256.Sum256(body)
		got := hex.EncodeToString(sum[:])
		if rec.Prev != prev || got != want {
			if v.Broken == 0 {
				v.Broken = rec.Seq
			}
		}
		prev = got
	}
	if err := sc.Err(); err != nil {
		return v, err
	}
	v.Head = prev
	v.OK = v.Broken == 0 && v.Lines > 0 && (expectedHead == "" || expectedHead == v.Head)
	return v, nil
}

// IsPGRecording reports whether a recording's first bytes look like a
// database recording rather than an asciicast: a JSON line with a seq field.
func IsPGRecording(head []byte) bool {
	head = bytes.TrimLeft(head, " \t\r\n")
	return bytes.HasPrefix(head, []byte(`{"seq":`))
}
