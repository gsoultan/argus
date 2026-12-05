package tunnel

import (
	"strings"
	"unicode/utf8"
)

/*
ClickHouse, one more SQL engine.

A session speaks the Postgres session's frames (PGRequest, PGAnswer, row
batches, PGRecord), as MySQL's and SQL Server's do, so the console's SQL
workspace, the recording, verification, watch live and replay are the ones
Postgres has. What the agent does behind them differs: see
internal/agent/clickhouse.go. The agent talks to ClickHouse over its native
TCP protocol on loopback (9000 by default), with caduceus's ClickHouse
driver.

One entry is one database on one ClickHouse server. Each person gets a user
per level, ClickHouseUser, with the level's grants on that database and
nothing anywhere else. Between sessions the user may sign in from nowhere
(HOST NONE) with a password nobody knows; a session gives it a one-time
password and lets it in from this server only (HOST LOCAL), and the last
session to close shuts it again and stops its queries. Users are kept, not
dropped, like MySQL's, so a person's grants are the same every time.

The agent signs in as an administrator with the credentials in a file on the
server (ClickHouseAdminFile, or the entry's), read there for each session and
never sent anywhere; without the file it tries ClickHouse's own default user
with no password, which is how a fresh install comes.
*/

// ClickHouse engine and service.
const (
	EngineClickHouse  = "clickhouse"
	ClickHouseService = "clickhouse"
)

// ClickHouseAdminFile is where the agent looks for the admin credentials
// when the entry names no file.
const ClickHouseAdminFile = "/etc/argus/clickhouse.conf"

// ClickHouseUser is the ClickHouse user a person's sessions at one level
// open as. ClickHouse takes names of any length, so it is StoreUser's.
func ClickHouseUser(role, level string) string { return StoreUser(role, level) }

// clickhouseSystemDBs are ClickHouse's own databases, never an entry.
var clickhouseSystemDBs = map[string]bool{
	"system": true, "information_schema": true,
}

// IsClickHouseSystemDB reports whether name is one of ClickHouse's own
// databases (INFORMATION_SCHEMA is there in both cases).
func IsClickHouseSystemDB(name string) bool { return clickhouseSystemDBs[strings.ToLower(name)] }

// ValidClickHouseDB reports whether name can be an entry: 1 to 63 characters
// of text (Argus's limit for every engine), no control characters, no / \ or
// . (ClickHouse keeps a database as a folder), no surrounding spaces, and not
// one of ClickHouse's own. Anything else is allowed; ClickHouseIdent quotes it.
func ValidClickHouseDB(name string) bool {
	if name == "" || utf8.RuneCountInString(name) > 63 || !utf8.ValidString(name) ||
		strings.TrimSpace(name) != name || strings.ContainsAny(name, "/\\.`") || IsClickHouseSystemDB(name) {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// ClickHouseIdent quotes an identifier with backticks.
func ClickHouseIdent(name string) string {
	return "`" + strings.NewReplacer(`\`, `\\`, "`", "\\`").Replace(name) + "`"
}

// ClickHouseString quotes a string literal. ClickHouse reads backslash
// escapes in every literal, so backslashes are doubled as well as quotes.
func ClickHouseString(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}

// ClickHousePrivileges are what each level holds on its database, least to
// most. Each includes the one below it. Nothing is granted on *.*, so the
// table functions that reach outside the database (url, file, s3, remote,
// mysql, postgresql) are refused at every level: they need grants on *.*.
var ClickHousePrivileges = map[string][]string{
	LevelRead:  {"SELECT", "SHOW", "dictGet"},
	LevelWrite: {"SELECT", "SHOW", "dictGet", "INSERT", "ALTER UPDATE", "ALTER DELETE"},
	LevelOwner: {"SELECT", "SHOW", "dictGet", "INSERT", "ALTER", "CREATE TABLE", "CREATE VIEW",
		"CREATE DICTIONARY", "DROP TABLE", "DROP VIEW", "DROP DICTIONARY", "TRUNCATE", "OPTIMIZE"},
	LevelDBA: {"ALL"},
}

// ClickHouseGrantSQL is what gives a level's user its privileges on db, and
// for dba the grant option there. Nothing is granted on any other database.
func ClickHouseGrantSQL(user, db, level string) []string {
	privs := ClickHousePrivileges[level]
	if len(privs) == 0 {
		return nil
	}
	q := "GRANT " + strings.Join(privs, ", ") + " ON " + ClickHouseIdent(db) + ".* TO " + ClickHouseIdent(user)
	if level == LevelDBA {
		q += " WITH GRANT OPTION"
	}
	return []string{q}
}

// ValidClickHouseAdminFile reports whether p may be read for the admin
// sign-in: an absolute path to a .conf file with no way out of where it says.
func ValidClickHouseAdminFile(p string) bool {
	return strings.HasPrefix(p, "/") && !strings.Contains(p, "..") && strings.HasSuffix(p, ".conf") &&
		!strings.ContainsAny(p, "\x00\n")
}

// clickhouseReadVerbs are ClickHouse statements that change nothing, beyond
// the ones every engine reads with.
var clickhouseReadVerbs = map[string]bool{"describe": true, "desc": true, "exists": true, "check": true, "use": true}

// ClickHouseWrites reports whether a statement may change anything:
// NeedsApproval's rule, with ClickHouse's own reads (DESCRIBE, EXISTS,
// CHECK TABLE) let through.
func ClickHouseWrites(sql string) bool {
	c := ClassifySQL(sql)
	if !c.Writes && clickhouseReadVerbs[c.Verb] {
		return false
	}
	return NeedsApproval(c, sql)
}

// AdminClickHousePerf reads what the Performance panel needs from a
// ClickHouse server, as its administrator: the person's own user sees no
// system.query_log, system.parts or the server's metrics, and must not, since
// they show every database. Read-only, not recorded, DBA only.
const AdminClickHousePerf = "clickhouse.perf"

// ClickHousePerf answers AdminClickHousePerf. Every table is read with its
// own statement; one the server refuses (query_log off, an older version) is
// left out and named in Missing, and the rest still answer.
type ClickHousePerf struct {
	Version string `json:"version"`
	// Uptime is the server's, in seconds.
	Uptime int64 `json:"uptime"`
	// Metrics are system.metrics and asynchronous_metrics values the
	// analysis reads, by name; Events are system.events counters; Settings
	// are server and default settings it compares against, MergeTree's as
	// merge_tree.<name>.
	Metrics  map[string]string `json:"metrics"`
	Events   map[string]string `json:"events"`
	Settings map[string]string `json:"settings"`
	// Queries are this database's statements of the last day from
	// system.query_log, grouped by normalized_query_hash.
	Queries *PoolerTable `json:"queries,omitempty"`
	// Tables are this database's tables with their parts, rows and sizes;
	// Partitions the ones holding the most active parts.
	Tables     *PoolerTable `json:"tables,omitempty"`
	Partitions *PoolerTable `json:"partitions,omitempty"`
	// Merges running now, Mutations not done, Replicas of this database's
	// replicated tables, and Processes: what runs on the server now, by user.
	Merges    *PoolerTable `json:"merges,omitempty"`
	Mutations *PoolerTable `json:"mutations,omitempty"`
	Replicas  *PoolerTable `json:"replicas,omitempty"`
	Processes *PoolerTable `json:"processes,omitempty"`
	// Disks are the server's disks with free and total bytes.
	Disks   *PoolerTable `json:"disks,omitempty"`
	Missing []string     `json:"missing,omitempty"`
}
