package tunnel

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

/*
The backup service: a dump or a restore of a database, run by the agent on
the database's own server, on a grant the control plane signed for exactly
that job.

	argus-control ──"backup" stream──▶ agent ──runAs postgres──▶ pg_dump / pg_restore

The control plane opens one stream per job. After the header and the answer,
frames are:

	toward the agent     'q' BackupRequest (JSON): cancel; or, for a restore
	                         that streams from the control plane, nothing
	                         (the archive follows as 'd' frames, then 'e')
	                     'd' a piece of the archive (restore from a stream)
	                     'e' end of the archive
	toward the plane     'p' BackupProgress (JSON), every couple of seconds
	                     'd' a piece of the archive (dump to the control plane)
	                     'e' end of the archive
	                     'z' BackupResult (JSON): the job's outcome, last

A grant is for one job: a dump grant carries the public key to encrypt to
and nothing that could decrypt; a restore grant carries the one data key
that opens the one backup it names. ForService keeps a backup grant from
opening a workspace and a workspace grant from starting a job.
*/

// BackupService is the tunnel service name.
const BackupService = "backup"

// Backup frame types.
const (
	FrameBackupRequest  byte = 'q'
	FrameBackupProgress byte = 'p'
	FrameBackupData     byte = 'd'
	FrameBackupEnd      byte = 'e'
	FrameBackupResult   byte = 'z'
)

// The compression methods a Postgres backup is written with (pg_dump's
// --compress), as BackupCatalog, BackupResult and DumpHeader name them.
const (
	CompressionGzip = "gzip"
	CompressionZstd = "zstd"
)

// BackupDataChunk is the size of one 'd' frame: well under MaxFrame, and
// large enough that a gigabyte is a few thousand frames, not a million.
const BackupDataChunk = 128 << 10

// Backup jobs.
const (
	BackupJobDump    = "dump"
	BackupJobRestore = "restore"
	BackupJobCatalog = "catalog"
	// BackupJobPrune deletes backups retention no longer keeps on the server.
	BackupJobPrune = "prune"
	// BackupJobDrop drops the copy a replace kept, once its day is up;
	// BackupJobUndo puts that copy back in place of the restored database.
	BackupJobDrop = "drop"
	BackupJobUndo = "undo"
	// BackupJobTest restores a backup into a throwaway database, checks it,
	// times it and drops it. BackupJobChecks runs a test's custom checks
	// against the live database, read only, so a typo shows when an admin
	// saves it rather than at the next test. BackupJobDropTest drops a
	// throwaway database a test left behind.
	BackupJobTest     = "test"
	BackupJobChecks   = "checks"
	BackupJobDropTest = "drop-test"
	// BackupJobReplicaPrimary runs one replica operation on a primary
	// (check, prepare, allow or drop; see pgreplica.go). BackupJobReplicaClone
	// turns a fresh server's Postgres into a streaming replica of a primary.
	BackupJobReplicaPrimary = "replica-primary"
	BackupJobReplicaClone   = "replica-clone"
)

// TestDBPrefix begins the name of every throwaway database a test restore
// makes. Argus never adds, lists or restores into a database by that name,
// and the agent drops nothing as a test copy that lacks it.
const TestDBPrefix = "argus_test_"

// ValidTestDB is a throwaway database name: the prefix and eight hex digits.
var ValidTestDB = regexp.MustCompile(`^argus_test_[0-9a-f]{8}$`)

// Test check limits: a handful of single statements, each short enough to
// read in the console.
const (
	MaxTestChecks   = 20
	MaxTestCheckSQL = 2000
)

// TestCheck is one check an admin wrote: a name and one SELECT that must
// return true, or a number above zero.
type TestCheck struct {
	Name string `json:"name"`
	SQL  string `json:"sql"`
}

// GrantTest is how a test restore runs.
type GrantTest struct {
	// Scratch is the throwaway database, ValidTestDB.
	Scratch string `json:"scratch"`
	// Source is local or stream, as for a restore.
	Source string `json:"source"`
}

// TableRows is one table's exact row count in a test copy; Rows is -1 when
// the count did not finish in time.
type TableRows struct {
	Name string `json:"name"`
	Rows int64  `json:"rows"`
}

// CheckResult is how one check came out: OK, the value it returned (true,
// false, or a number; never rows), or why it could not run.
type CheckResult struct {
	Name  string `json:"name"`
	OK    bool   `json:"ok"`
	Value string `json:"value,omitempty"`
	Error string `json:"error,omitempty"`
}

// TestData is what the agent read from a restored copy.
type TestData struct {
	Tables         []TableRows   `json:"tables"`
	TablesTotal    int           `json:"tablesTotal"`
	InvalidIndexes int           `json:"invalidIndexes"`
	Indexes        int           `json:"indexes"`
	Bytes          int64         `json:"bytes"`
	Checks         []CheckResult `json:"checks,omitempty"`
}

// BackupTestResult is a test restore's outcome, in numbers; the control
// plane decides pass, warn or fail from it and the previous pass.
type BackupTestResult struct {
	Scratch string `json:"scratch"`
	// NeedBytes and FreeBytes are the room check: free space where
	// Postgres keeps its data, and what the copy needs.
	NeedBytes int64 `json:"needBytes"`
	FreeBytes int64 `json:"freeBytes"`
	// SourceBytes is the live database's size.
	SourceBytes int64 `json:"sourceBytes"`
	// Expected is every table the archive has data for.
	Expected  []string `json:"expected,omitempty"`
	RestoreMS int64    `json:"restoreMs"`
	// Warnings are pg_restore's ignored errors.
	Warnings int       `json:"warnings"`
	Data     *TestData `json:"data,omitempty"`
	// Dropped says the throwaway database is gone.
	Dropped bool `json:"dropped"`
	// Steps are how long each step took, for the report.
	Steps []TestStep `json:"steps,omitempty"`
}

// TestStep is one step of a test restore.
type TestStep struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
	MS     int64  `json:"ms"`
}

// KeptMarker is in every name a replaced database is renamed to, so a drop
// or an undo can refuse anything else.
const KeptMarker = "_before_restore_"

// Backup destinations.
const (
	BackupDestServer  = "server"
	BackupDestControl = "control"
	BackupDestBoth    = "both"
)

// Restore modes.
const (
	RestoreNew     = "new"
	RestoreReplace = "replace"
)

// GrantBackup is the job a backup grant allows; nil on every other grant.
type GrantBackup struct {
	Job string `json:"job"`
	// BackupID names the backup being written or read. For a restore it is
	// bound into the archive header, so a grant for backup A cannot be spent
	// on backup B.
	BackupID string `json:"backupId,omitempty"`
	// Organization is bound into the archive header too.
	Organization string `json:"org,omitempty"`
	// Engine is the database's engine: postgres (the default) or mssql.
	// ConfigPath is SQL Server's admin file.
	Engine     string `json:"engine,omitempty"`
	ConfigPath string `json:"configPath,omitempty"`
	// The database on this server, as a postgres grant names it.
	DatabaseID string `json:"databaseId"`
	Name       string `json:"name"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	AdminUser  string `json:"adminUser,omitempty"`
	// Destination is where a dump goes: server, control or both.
	Destination string `json:"destination,omitempty"`
	// PublicKey is the organization's backup key, for a dump. The agent can
	// encrypt to it and nothing else.
	PublicKey string `json:"publicKey,omitempty"`
	// DataKey opens the one backup a restore grant names; base64. SHA256 is
	// what the archive must hash to before it is opened.
	DataKey string `json:"dataKey,omitempty"`
	SHA256  string `json:"sha256,omitempty"`
	// Restore is how the archive is applied.
	Restore *GrantRestore `json:"restore,omitempty"`
	// Prune lists the backup ids whose local files should go.
	Prune []string `json:"prune,omitempty"`
	// Kept is the renamed copy a drop or undo job acts on, or the
	// throwaway database a drop-test job removes.
	Kept string `json:"kept,omitempty"`
	// Test is how a test restore runs; Checks are its custom checks, also
	// what a checks job runs against the live database.
	Test   *GrantTest  `json:"test,omitempty"`
	Checks []TestCheck `json:"checks,omitempty"`
	// MinFreeBytes refuses a dump that would leave less than this free.
	MinFreeBytes int64 `json:"minFreeBytes,omitempty"`
	// Replica is what a replica job acts on.
	Replica *GrantReplica `json:"replica,omitempty"`
	// Cluster is what a cluster job acts on (pgcluster.go).
	Cluster *GrantCluster `json:"cluster,omitempty"`
	// Reason is why, shown in the agent's log and the archive header.
	Reason string `json:"reason,omitempty"`
}

// GrantRestore is how a restore applies the archive.
type GrantRestore struct {
	// Mode is new (into NewName) or replace (over the grant's database).
	Mode    string `json:"mode"`
	NewName string `json:"newName,omitempty"`
	// ApprovalID is the approved request a replace rests on. The agent
	// refuses a replace without one.
	ApprovalID string `json:"approvalId,omitempty"`
	// Source is local (the file is on this server) or stream (the control
	// plane sends it after the answer).
	Source string `json:"source"`
	// RenameTo is where the replaced database goes; the agent uses it as
	// given so the control plane knows the name without a round trip.
	RenameTo string `json:"renameTo,omitempty"`
}

// BackupRequest is what the control plane may ask of a running job.
type BackupRequest struct {
	// Op is cancel; or go, which lets a replica clone go on once the
	// primary has its role (see ReplicaStageVerifier).
	Op string `json:"op"`
}

// BackupProgress is where a job is.
type BackupProgress struct {
	// Stage is a short word for the console: starting, schema, data,
	// verifying, uploading, restoring, finishing.
	Stage string `json:"stage"`
	// Detail is the table being dumped, or the step of a restore.
	Detail string `json:"detail,omitempty"`
	// Bytes is the archive written so far (ciphertext), or read for a restore.
	Bytes int64 `json:"bytes"`
	// ElapsedMS is since the job started.
	ElapsedMS int64 `json:"elapsedMs"`
}

// BackupResult is how a job ended.
type BackupResult struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	// Stage is where it failed.
	Stage string `json:"stage,omitempty"`
	// For a dump: what was written.
	Bytes      int64  `json:"bytes,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
	WrappedKey string `json:"wrappedKey,omitempty"`
	KeyID      string `json:"keyId,omitempty"`
	LocalPath  string `json:"localPath,omitempty"`
	Verified   bool   `json:"verified,omitempty"`
	// Versions as the tools reported them.
	ServerVersion string `json:"serverVersion,omitempty"`
	DumpVersion   string `json:"dumpVersion,omitempty"`
	Compression   string `json:"compression,omitempty"`
	// For a restore: pg_restore's non-fatal errors, and where the replaced
	// database went.
	Warnings  int    `json:"warnings,omitempty"`
	RenamedTo string `json:"renamedTo,omitempty"`
	// For a catalog: what the server has.
	Catalog *BackupCatalog `json:"catalog,omitempty"`
	// For a prune: what was removed.
	Pruned []string `json:"pruned,omitempty"`
	// For a test restore, or a checks job (Checks only).
	Test   *BackupTestResult `json:"test,omitempty"`
	Checks []CheckResult     `json:"checks,omitempty"`
	// Replica is a replica job's answer: a PGReplicaCheck, or what was
	// prepared, allowed, dropped or cloned.
	Replica json.RawMessage `json:"replica,omitempty"`
	// Cluster is a cluster job's answer: the server after the step.
	Cluster *PGClusterProbe `json:"cluster,omitempty"`
}

// BackupCatalog is what a server can do.
type BackupCatalog struct {
	DumpVersion    string `json:"dumpVersion"`
	RestoreVersion string `json:"restoreVersion"`
	ServerVersion  string `json:"serverVersion"`
	// FreeBytes under the backup directory.
	FreeBytes int64  `json:"freeBytes"`
	Dir       string `json:"dir"`
	// Compression is what pg_dump will use: zstd on 16+, gzip before.
	Compression string `json:"compression"`
	// Local lists the backups on the server's disk by id, with sizes.
	Local map[string]int64 `json:"local,omitempty"`
}

// ValidDBName is a Postgres database name Argus will create: lower-case,
// digits and underscores, up to 63 bytes, not starting with a digit. Narrower
// than Postgres allows, so it is never quoted and never surprising.
var ValidDBName = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// ValidBackupDBName is a database name Argus backs up, restores into or
// keeps a copy under, on engine: ValidDBName for Postgres, ValidMSSQLDB for
// SQL Server.
func ValidBackupDBName(engine, name string) bool {
	if engine == EngineMSSQL {
		return ValidMSSQLDB(name)
	}
	return ValidDBName.MatchString(name)
}

// ValidBackupID is a UUID as the control plane prints it, which is the only
// thing a backup id is ever used as on the server: a file name.
var ValidBackupID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Validate says whether a backup grant payload is one the agent may act on.
func (b *GrantBackup) Validate() error {
	if b == nil {
		return errors.New("it is not for a backup")
	}
	switch b.Job {
	case BackupJobDump, BackupJobRestore, BackupJobCatalog, BackupJobPrune, BackupJobDrop, BackupJobUndo,
		BackupJobTest, BackupJobChecks, BackupJobDropTest, BackupJobReplicaPrimary, BackupJobReplicaClone, BackupJobCluster:
	default:
		return fmt.Errorf("unknown backup job %q", b.Job)
	}
	switch b.Engine {
	case "", EnginePostgres:
		if b.ConfigPath != "" {
			return errors.New("a Postgres backup reads no admin file")
		}
	case EngineMSSQL:
		switch b.Job {
		case BackupJobDump, BackupJobRestore, BackupJobCatalog, BackupJobPrune, BackupJobDrop, BackupJobUndo:
		default:
			return fmt.Errorf("SQL Server has no %s job", b.Job)
		}
		if b.ConfigPath != "" && !ValidMSSQLAdminFile(b.ConfigPath) {
			return fmt.Errorf("%s is not an admin file the agent will read", b.ConfigPath)
		}
	default:
		return fmt.Errorf("backups are not for %s", b.Engine)
	}
	valid := func(n string) bool { return ValidBackupDBName(b.Engine, n) }
	if !LocalPGHost(b.Host) {
		return fmt.Errorf("the database must be on this server; %s is not", b.Host)
	}
	if b.Port <= 0 || b.Port > 65535 {
		return errors.New("the grant does not say which port")
	}
	if b.Job != BackupJobCatalog && b.Job != BackupJobPrune && !valid(b.Name) {
		return fmt.Errorf("not a database name Argus will act on: %q", b.Name)
	}
	if b.AdminUser != "" && !safeAccount.MatchString(b.AdminUser) {
		return fmt.Errorf("not an account name: %q", b.AdminUser)
	}
	switch b.Job {
	case BackupJobReplicaPrimary, BackupJobReplicaClone:
		if err := b.Replica.Validate(b.Job); err != nil {
			return err
		}
	case BackupJobCluster:
		if err := b.Cluster.Validate(time.Now()); err != nil {
			return err
		}
	case BackupJobDump:
		if !ValidBackupID.MatchString(b.BackupID) {
			return errors.New("the grant does not name the backup it writes")
		}
		switch b.Destination {
		case BackupDestServer, BackupDestControl, BackupDestBoth:
		default:
			return fmt.Errorf("unknown destination %q", b.Destination)
		}
		if _, err := DecodeBackupPublicKey(b.PublicKey); err != nil {
			return err
		}
	case BackupJobRestore:
		if !ValidBackupID.MatchString(b.BackupID) {
			return errors.New("the grant does not name the backup it restores")
		}
		if b.Restore == nil {
			return errors.New("the grant does not say how to restore")
		}
		switch b.Restore.Mode {
		case RestoreNew:
			if !valid(b.Restore.NewName) {
				return fmt.Errorf("not a database name Argus will create: %q", b.Restore.NewName)
			}
			if strings.HasPrefix(b.Restore.NewName, TestDBPrefix) {
				return errors.New(TestDBPrefix + " names are kept for test restores")
			}
			if b.Restore.NewName == b.Name {
				return errors.New("a restore into a new database cannot use the existing name")
			}
		case RestoreReplace:
			if b.Restore.ApprovalID == "" {
				return errors.New("replacing a database needs an approval, and the grant names none")
			}
			if !valid(b.Restore.RenameTo) || b.Restore.RenameTo == b.Name {
				return errors.New("the grant does not say where the replaced database goes")
			}
		default:
			return fmt.Errorf("unknown restore mode %q", b.Restore.Mode)
		}
		if b.Restore.Source != "local" && b.Restore.Source != "stream" {
			return fmt.Errorf("unknown restore source %q", b.Restore.Source)
		}
		if len(b.DataKey) == 0 || len(b.SHA256) != 64 {
			return errors.New("the grant does not carry the key and hash of the backup")
		}
	case BackupJobTest:
		if !ValidBackupID.MatchString(b.BackupID) {
			return errors.New("the grant does not name the backup it tests")
		}
		if b.Test == nil || !ValidTestDB.MatchString(b.Test.Scratch) {
			return errors.New("a test restore goes into a throwaway database named " + TestDBPrefix + "<8 hex digits>")
		}
		if b.Test.Source != "local" && b.Test.Source != "stream" {
			return fmt.Errorf("unknown restore source %q", b.Test.Source)
		}
		if len(b.DataKey) == 0 || len(b.SHA256) != 64 {
			return errors.New("the grant does not carry the key and hash of the backup")
		}
		if err := ValidateTestChecks(b.Checks); err != nil {
			return err
		}
	case BackupJobChecks:
		if len(b.Checks) == 0 {
			return errors.New("there are no checks to run")
		}
		if err := ValidateTestChecks(b.Checks); err != nil {
			return err
		}
	case BackupJobDropTest:
		if !ValidTestDB.MatchString(b.Kept) {
			return errors.New("not a test copy Argus made: " + b.Kept)
		}
	case BackupJobDrop, BackupJobUndo:
		if !valid(b.Kept) || !strings.Contains(b.Kept, KeptMarker) {
			return errors.New("not a copy Argus kept: " + b.Kept)
		}
	case BackupJobPrune:
		for _, id := range b.Prune {
			if !ValidBackupID.MatchString(id) {
				return fmt.Errorf("not a backup id: %q", id)
			}
		}
	}
	return nil
}

// ValidateTestChecks says whether checks are ones Argus will run: a few,
// named, each one statement that reads. The transaction they run in is read
// only as well; this is so a mistake is refused with a reason, not so the
// read-only transaction is the only guard.
func ValidateTestChecks(checks []TestCheck) error {
	if len(checks) > MaxTestChecks {
		return fmt.Errorf("at most %d checks", MaxTestChecks)
	}
	seen := map[string]bool{}
	for _, c := range checks {
		name := strings.TrimSpace(c.Name)
		if name == "" || len(name) > 80 {
			return errors.New("each check needs a name of up to 80 characters")
		}
		if seen[strings.ToLower(name)] {
			return fmt.Errorf("two checks are named %q", name)
		}
		seen[strings.ToLower(name)] = true
		if err := ReadOnlyCheckSQL(c.SQL); err != nil {
			return fmt.Errorf("check %q: %w", name, err)
		}
	}
	return nil
}

// ReadOnlyCheckSQL accepts one SELECT or WITH statement, with at most a
// trailing semicolon, and no data-changing keyword at the top of a WITH.
func ReadOnlyCheckSQL(sql string) error {
	s := strings.TrimSpace(sql)
	s = strings.TrimSpace(strings.TrimSuffix(s, ";"))
	if s == "" {
		return errors.New("the query is empty")
	}
	if len(s) > MaxTestCheckSQL {
		return fmt.Errorf("keep the query under %d characters", MaxTestCheckSQL)
	}
	// The query builder's classifier, so a check and a session statement
	// are read the same way: comments, quoted names and dollar-quoted bodies
	// are not mistaken for SQL.
	toks := lexSQL(s)
	for i, t := range toks {
		if t.punct == ';' && t.depth == 0 && i < len(toks)-1 {
			return errors.New("one statement only")
		}
	}
	c := ClassifySQL(s)
	if c.Writes {
		return errors.New("a check only reads; it cannot change data")
	}
	if c.Verb != "select" {
		return errors.New("a check is one SELECT (or WITH … SELECT) that returns true, or a number above zero")
	}
	return nil
}

var safeAccount = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

// MaskConnInfo hides the password in a libpq connection string, for anything
// that is shown, recorded or stored. Everything else is left as it is.
func MaskConnInfo(s string) string {
	parts := strings.Fields(s)
	for i, p := range parts {
		if strings.HasPrefix(strings.ToLower(p), "password=") {
			parts[i] = "password=***"
		}
	}
	return strings.Join(parts, " ")
}

// EncodeBackupMessage and DecodeBackupMessage are the JSON frames.
func EncodeBackupMessage(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
