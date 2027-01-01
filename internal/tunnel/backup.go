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

// Backup kinds: what a backup holds. A full holds everything and restores on
// its own; a differential holds what changed since the full of its chain; an
// incremental holds what changed since the backup before it, of any kind.
const (
	BackupKindFull         = "full"
	BackupKindDifferential = "differential"
	BackupKindIncremental  = "incremental"
)

// Backup formats: logical is one database as pg_dump writes it (or, on SQL
// Server, a COPY_ONLY BACKUP that leaves every chain alone); physical is the
// whole Postgres server as pg_basebackup writes it; native is SQL Server's
// own BACKUP DATABASE or BACKUP LOG as part of the database's backup chain.
// Only physical and native backups can be built on.
const (
	BackupFormatLogical  = "logical"
	BackupFormatPhysical = "physical"
	BackupFormatNative   = "native"
)

// ChainFormat is the format an engine's differentials and incrementals, and
// the fulls they build on, are written in.
func ChainFormat(engine string) string {
	if engine == EngineMSSQL || engine == EngineMySQL {
		return BackupFormatNative
	}
	return BackupFormatPhysical
}

// Chained says whether a backup of format f is part of a chain, and so is
// restored from its parts.
func Chained(f string) bool { return f == BackupFormatPhysical || f == BackupFormatNative }

// PhysicalMinMajor is the first Postgres whose pg_basebackup takes
// incremental backups (and whose pg_combinebackup puts them together).
const PhysicalMinMajor = 17

// MaxBackupParts bounds a restore's chain: a full and what builds on it.
const MaxBackupParts = 400

// ValidBackupKind and ValidBackupFormat say whether a kind or format is one
// Argus writes; empty is the default (a logical full).
func ValidBackupKind(k string) bool {
	switch k {
	case "", BackupKindFull, BackupKindDifferential, BackupKindIncremental:
		return true
	}
	return false
}

func ValidBackupFormat(f string) bool {
	return f == "" || f == BackupFormatLogical || f == BackupFormatPhysical || f == BackupFormatNative
}

// BackupDataChunk is the size of one 'd' frame: well under MaxFrame, and
// large enough that a gigabyte is a few thousand frames, not a million.
const BackupDataChunk = 128 << 10

// Backup jobs.
const (
	BackupJobDump = "dump"
	// BackupJobHash fetches a backup from its bucket, hashes it and keeps
	// nothing: how a copy that is also on the server is checked without
	// bringing it to the control plane.
	BackupJobHash = "hash"
	// BackupJobSend sends a dump the agent finished after the tunnel
	// dropped, or whose copy was on its way when it did.
	BackupJobSend = "send"
	// BackupJobRead sends a finished backup's file as it is on the server,
	// encrypted: how one kept only there is downloaded, or restored onto
	// another server. It carries no key and takes no job slot.
	BackupJobRead = "read"
	// BackupBusy is in the refusal of a job while another runs: the dump
	// that is to be sent may itself still be running.
	BackupBusy       = "still running on this server"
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
	// BackupJobVerify is the quick check of one backup: its file hashes to
	// what was recorded and the engine's own tool reads it to the end
	// (pg_restore --list, the zstd/tar/zip end, RESTORE VERIFYONLY), with
	// nothing restored. BackupJobIntegrity checks the live database for
	// corruption with the engine's own checker (pg_amcheck, CHECK TABLE,
	// DBCC CHECKDB); it reads, and changes nothing but, on Postgres, the
	// amcheck extension it needs.
	BackupJobVerify    = "verify"
	BackupJobIntegrity = "integrity"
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

// GrantVerify is how a verify job reads the backup: local (on this server)
// or stream (sent by the control plane after the answer).
type GrantVerify struct {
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
	// Checker is the engine's corruption checker run over the copy.
	Checker *IntegrityResult `json:"checker,omitempty"`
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
	// Expected is every table the archive has data for, when the engine's
	// archive says so without a restore (pg_restore --list, mysqldump's
	// "Dumping data" lines); nil when it does not.
	Expected []string `json:"expected,omitempty"`
	// Live is the live database's tables now, with the server's own
	// estimate of their rows (pg_class.reltuples, TABLE_ROWS,
	// sys.partitions, system.parts), for a sanity check of the copy
	// against the source. -1 is no estimate.
	Live      []TableRows `json:"live,omitempty"`
	RestoreMS int64       `json:"restoreMs"`
	// Warnings are pg_restore's ignored errors.
	Warnings int       `json:"warnings"`
	Data     *TestData `json:"data,omitempty"`
	// Dropped says the throwaway database is gone.
	Dropped bool `json:"dropped"`
	// Steps are how long each step took, for the report.
	Steps []TestStep `json:"steps,omitempty"`
}

// BackupVerifyResult is a verify job's outcome: each step, and what the
// engine's tool found in the archive.
type BackupVerifyResult struct {
	Steps []TestStep `json:"steps"`
	// Tables is how many tables the archive has data for, -1 when the
	// engine's archive does not say without a restore.
	Tables int `json:"tables"`
	// Tool is what read the archive, as the report names it.
	Tool string `json:"tool"`
}

// IntegrityResult is a corruption check of a live database: the tool, what
// it checked, and every problem it reported (at most MaxIntegrityProblems).
type IntegrityResult struct {
	Tool     string   `json:"tool"`
	Checked  int      `json:"checked"`
	What     string   `json:"what"`
	Problems []string `json:"problems,omitempty"`
	// Skipped is what could not be checked, and why (a table engine with
	// no checker, a table busy past the timeout).
	Skipped []string `json:"skipped,omitempty"`
	MS      int64    `json:"ms"`
}

// MaxIntegrityProblems bounds the problems a corruption check reports.
const MaxIntegrityProblems = 200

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
	// Engine is the database's engine: postgres (the default), mssql, mysql
	// or clickhouse. ConfigPath is the admin or option file it signs in with.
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
	Test *GrantTest `json:"test,omitempty"`
	// Verify is how a verify job reads the one backup it names.
	Verify *GrantVerify `json:"verify,omitempty"`
	Checks []TestCheck  `json:"checks,omitempty"`
	// MinFreeBytes refuses a dump that would leave less than this free.
	MinFreeBytes int64 `json:"minFreeBytes,omitempty"`
	// Replica is what a replica job acts on.
	Replica *GrantReplica `json:"replica,omitempty"`
	// Cluster is what a cluster job acts on (pgcluster.go).
	Cluster *GrantCluster `json:"cluster,omitempty"`
	// CDC is what a change capture job acts on (pgcdc.go).
	CDC *GrantCDC `json:"cdc,omitempty"`
	// Maint is the one statement a maintenance job runs (maint.go).
	Maint *GrantMaint `json:"maint,omitempty"`
	// Reason is why, shown in the agent's log and the archive header.
	Reason string `json:"reason,omitempty"`
	// Kind and Format are what a dump writes: empty is a logical full
	// (pg_dump of the one database). A physical full, differential or
	// incremental is the whole server (pg_basebackup, Postgres 17 or
	// later); BaseID is the backup a differential or incremental builds
	// on, whose manifest the agent kept. The agent writes a full instead,
	// and says why, when it cannot build on the base.
	Kind   string `json:"kind,omitempty"`
	Format string `json:"format,omitempty"`
	BaseID string `json:"baseId,omitempty"`
	// Summaries lets the dump change the one setting a chain needs: on
	// Postgres it turns WAL summaries on before a physical backup (a
	// reload, no restart); on SQL Server it puts the database in the FULL
	// recovery model, without which there are no log backups.
	Summaries bool `json:"summaries,omitempty"`
	// Parts is the chain a physical restore or test reads, full first and
	// ending with BackupID; each part carries its own key and hash.
	Parts []GrantPart `json:"parts,omitempty"`
	// Selection is what a selective dump holds (backup_selection.go);
	// empty is the whole database.
	Selection *BackupSelection `json:"selection,omitempty"`
	// Keep is the archive entries a restore of a selective backup applies,
	// in order, as the dump worked them out (pg_restore --use-list).
	Keep []int `json:"keep,omitempty"`
	// Direct offers a dump's copy off the server a direct upload to its
	// bucket (backup_direct.go): the control plane answers 'u' frames.
	Direct bool `json:"direct,omitempty"`
	// Ack says the control plane will tell what became of a dump's copy
	// (BackupRequest kept or dropped): until then the agent keeps the file.
	Ack bool `json:"ack,omitempty"`
}

// GrantPart is one backup of a physical chain a restore reads.
type GrantPart struct {
	BackupID string `json:"backupId"`
	// DataKey opens it (base64); SHA256 is what the file must hash to.
	DataKey string `json:"dataKey"`
	SHA256  string `json:"sha256"`
	// Source is local (on this server) or stream (sent by the control
	// plane after the answer, in the order of the parts).
	Source string `json:"source"`
}

// StreamedParts is how many archives the control plane sends down for a
// restore or test: one per streamed part of a chain, or the one archive.
func (b *GrantBackup) StreamedParts() int {
	if len(b.Parts) == 0 {
		src := ""
		switch {
		case b.Restore != nil:
			src = b.Restore.Source
		case b.Test != nil:
			src = b.Test.Source
		case b.Verify != nil:
			src = b.Verify.Source
		}
		if src == "stream" {
			return 1
		}
		return 0
	}
	n := 0
	for _, p := range b.Parts {
		if p.Source == "stream" {
			n++
		}
	}
	return n
}

// Physical says whether a restore or test reads a physical chain.
func (b *GrantBackup) Physical() bool { return len(b.Parts) > 0 }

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
	// StopAt, RFC 3339, stops a restore at that moment inside the chain's
	// last backup, which is a log backup: RESTORE LOG ... STOPAT on SQL
	// Server, mysqlbinlog --stop-datetime on MySQL. Empty restores all of
	// it.
	StopAt string `json:"stopAt,omitempty"`
	// NoPrivileges leaves out the archive's GRANTs (pg_restore
	// --no-privileges): they name roles of the server it was dumped on,
	// which a restore onto another server has no reason to have.
	NoPrivileges bool `json:"noPrivileges,omitempty"`
}

// validateStopAt checks a restore's StopAt: SQL Server, a chain that ends
// in a log backup, and a moment that has been.
func (b *GrantBackup) validateStopAt() error {
	if b.Restore == nil || b.Restore.StopAt == "" {
		return nil
	}
	if b.Engine != EngineMSSQL && b.Engine != EngineMySQL {
		return errors.New("only SQL Server and MySQL restore to a moment between backups")
	}
	t, err := time.Parse(time.RFC3339, b.Restore.StopAt)
	if err != nil {
		return fmt.Errorf("%q is not a moment", b.Restore.StopAt)
	}
	if t.After(time.Now().Add(time.Minute)) {
		return errors.New("that moment has not happened yet")
	}
	// The agent checks the last is a log backup, from its header or its
	// archive's format.
	if len(b.Parts) < 2 {
		return errors.New("a restore to a moment needs the log backup after it")
	}
	return nil
}

// BackupRequest is what the control plane may ask of a running job.
type BackupRequest struct {
	// Op is cancel; or go, which lets a replica clone go on once the
	// primary has its role (see ReplicaStageVerifier); or kept or dropped,
	// which says what became of a dump's copy (GrantBackup.Ack).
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
	// Maint is where a maintenance statement is (maint.go).
	Maint *MaintProgress `json:"maint,omitempty"`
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
	// Verify is a verify job's answer; Integrity a corruption check's.
	Verify    *BackupVerifyResult `json:"verify,omitempty"`
	Integrity *IntegrityResult    `json:"integrity,omitempty"`
	// Replica is a replica job's answer: a PGReplicaCheck, or what was
	// prepared, allowed, dropped or cloned.
	Replica json.RawMessage `json:"replica,omitempty"`
	// Cluster is a cluster job's answer: the server after the step.
	Cluster *PGClusterProbe `json:"cluster,omitempty"`
	// CDC is a change capture job's answer (pgcdc.go).
	CDC *PGCDCStatus `json:"cdc,omitempty"`
	// Maint is a maintenance job's answer (maint.go).
	Maint *MaintResult `json:"maint,omitempty"`
	// MaintSurvey is a maintenance survey's answer (maint_survey.go).
	MaintSurvey *PGMaintSurvey `json:"maintSurvey,omitempty"`
	// MSMaintSurvey is a SQL Server maintenance survey's answer.
	MSMaintSurvey *MSMaintSurvey `json:"msMaintSurvey,omitempty"`
	// MyMaintSurvey is a MySQL or MariaDB maintenance survey's answer.
	MyMaintSurvey *MyMaintSurvey `json:"myMaintSurvey,omitempty"`
	// MoMaintSurvey is a MongoDB maintenance survey's answer.
	MoMaintSurvey *MoMaintSurvey `json:"moMaintSurvey,omitempty"`
	// ChMaintSurvey is a ClickHouse maintenance survey's answer.
	ChMaintSurvey *ChMaintSurvey `json:"chMaintSurvey,omitempty"`
	// RdMaintSurvey is a Redis or Valkey maintenance survey's answer.
	RdMaintSurvey *RdMaintSurvey `json:"rdMaintSurvey,omitempty"`
	// MSCDC is a SQL Server change capture job's answer.
	MSCDC *MSCDCStatus `json:"msCdc,omitempty"`
	// MyCDC and MongoCDC are MySQL's and MongoDB's (cdclog.go).
	MyCDC    *MyCDCStatus    `json:"myCdc,omitempty"`
	MongoCDC *MongoCDCStatus `json:"mongoCdc,omitempty"`
	// For a dump: what was written, which can differ from what was asked
	// (a full when an incremental could not build on its base), and why.
	Kind   string `json:"kind,omitempty"`
	Format string `json:"format,omitempty"`
	Note   string `json:"note,omitempty"`
	// SummariesOn says the dump turned WAL summaries on (Postgres) or put
	// the database in the FULL recovery model (SQL Server).
	SummariesOn bool `json:"summariesOn,omitempty"`
	// Selected says a dump honoured the grant's selection, and Keep is
	// what a restore of it applies. An agent that did not know about
	// selections says neither, and the control plane fails the backup.
	Selected bool  `json:"selected,omitempty"`
	Keep     []int `json:"keep,omitempty"`
	// Objects is what an objects job found.
	Objects *DatabaseObjects `json:"objects,omitempty"`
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
	// Physical says the server can take physical backups, and so
	// differentials and incrementals: Postgres 17 or later, with its
	// pg_basebackup and pg_combinebackup, and no tablespaces of its own.
	// PhysicalWhy says why not; SummarizeWAL is summarize_wal now.
	ServerMajor  int    `json:"serverMajor,omitempty"`
	Physical     bool   `json:"physical"`
	PhysicalWhy  string `json:"physicalWhy,omitempty"`
	SummarizeWAL bool   `json:"summarizeWal"`
	// RecoveryModel is a SQL Server database's: SIMPLE, FULL or
	// BULK_LOGGED. LogWhy says why Argus will not back its log up, such as
	// another tool doing so already, which would split the log chain.
	RecoveryModel string `json:"recoveryModel,omitempty"`
	LogWhy        string `json:"logWhy,omitempty"`
}

// ValidDBName is a Postgres database name Argus will create: lower-case,
// digits and underscores, up to 63 bytes, not starting with a digit. Narrower
// than Postgres allows, so it is never quoted and never surprising.
var ValidDBName = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// ValidBackupDBName is a database name Argus backs up, restores into or
// keeps a copy under, on engine: ValidDBName for Postgres, ValidMSSQLDB for
// SQL Server, ValidMySQLDB for MySQL, ValidClickHouseDB for ClickHouse, and
// for Redis a db number, which maintenance runs on.
func ValidBackupDBName(engine, name string) bool {
	switch engine {
	case EngineMSSQL:
		return ValidMSSQLDB(name)
	case EngineMySQL:
		return ValidMySQLDB(name)
	case EngineMongoDB:
		return ValidMongoDB(name)
	case EngineClickHouse:
		return ValidClickHouseDB(name)
	case EngineRedis:
		return ValidRedisDB(name)
	}
	return ValidDBName.MatchString(name)
}

// ValidBackupID is a UUID as the control plane prints it, which is the only
// thing a backup id is ever used as on the server: a file name.
var ValidBackupID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Validate says whether a backup grant payload is one the agent may act on.
// reachedThroughPooler says the job may name a Postgres on another server:
// maintenance and its survey, which the agent runs there only when its own
// server's PgBouncer sends to it (agent pgremote.go), as it opens a session
// there. Backups and the rest stay on the agent's own server.
func (b *GrantBackup) reachedThroughPooler() bool {
	return (b.Engine == "" || b.Engine == EnginePostgres) && (b.Job == BackupJobMaint || b.Job == BackupJobMaintSurvey) &&
		RemotePGHost(b.Host)
}

func (b *GrantBackup) Validate() error {
	if b == nil {
		return errors.New("it is not for a backup")
	}
	if b.Job == BackupJobHash || b.Job == BackupJobSend || b.Job == BackupJobRead {
		// It touches no database, and no file but one this agent's own dump
		// wrote.
		if !ValidBackupID.MatchString(b.BackupID) {
			return errors.New("the grant does not name the backup it is for")
		}
		return nil
	}
	switch b.Job {
	case BackupJobDump, BackupJobRestore, BackupJobCatalog, BackupJobPrune, BackupJobDrop, BackupJobUndo,
		BackupJobTest, BackupJobChecks, BackupJobDropTest, BackupJobVerify, BackupJobIntegrity, BackupJobReplicaPrimary, BackupJobReplicaClone, BackupJobCluster,
		BackupJobCDC, BackupJobMaint, BackupJobMaintSurvey, BackupJobObjects:
	default:
		return fmt.Errorf("unknown backup job %q", b.Job)
	}
	switch b.Engine {
	case "", EnginePostgres:
		if b.ConfigPath != "" {
			return errors.New("a Postgres backup reads no admin file")
		}
	case EngineMSSQL:
		if b.Format == BackupFormatPhysical {
			return errors.New("SQL Server backups are not whole-server backups")
		}
		switch b.Job {
		case BackupJobDump, BackupJobRestore, BackupJobCatalog, BackupJobPrune, BackupJobDrop, BackupJobUndo, BackupJobCDC, BackupJobCluster,
			BackupJobMaint, BackupJobMaintSurvey, BackupJobTest, BackupJobDropTest, BackupJobVerify, BackupJobIntegrity:
		default:
			return fmt.Errorf("SQL Server has no %s job", b.Job)
		}
		if len(b.Checks) > 0 {
			return errors.New("checks of your own are for Postgres, MySQL and ClickHouse test restores")
		}
		if b.Job == BackupJobCDC && b.CDC != nil && b.CDC.Op == CDCDropSlot {
			return errors.New("SQL Server has no replication slots")
		}
		if b.ConfigPath != "" && !ValidMSSQLAdminFile(b.ConfigPath) {
			return fmt.Errorf("%s is not an admin file the agent will read", b.ConfigPath)
		}
	case EngineMySQL:
		// A native MySQL chain is a mysqldump that records its binary log
		// position, and the binary log after it (backup_mysql_chain.go).
		if b.Format == BackupFormatPhysical {
			return errors.New("MySQL backups are not whole-server backups")
		}
		switch b.Job {
		case BackupJobDump, BackupJobRestore, BackupJobCatalog, BackupJobPrune, BackupJobDrop, BackupJobUndo, BackupJobCDC, BackupJobCluster,
			BackupJobMaint, BackupJobMaintSurvey, BackupJobTest, BackupJobChecks, BackupJobDropTest, BackupJobVerify, BackupJobIntegrity:
		default:
			return fmt.Errorf("MySQL has no %s job", b.Job)
		}
		if b.ConfigPath != "" && !ValidMySQLOptionFile(b.ConfigPath) {
			return fmt.Errorf("%s is not an option file the agent will read", b.ConfigPath)
		}
	case EngineClickHouse:
		if (b.Kind != "" && b.Kind != BackupKindFull) || (b.Format != "" && b.Format != BackupFormatLogical) || len(b.Parts) > 0 {
			return errors.New("ClickHouse backups are full backups only, for now")
		}
		switch b.Job {
		case BackupJobDump, BackupJobRestore, BackupJobCatalog, BackupJobPrune, BackupJobMaint, BackupJobMaintSurvey,
			BackupJobTest, BackupJobChecks, BackupJobDropTest, BackupJobVerify, BackupJobIntegrity:
		default:
			return fmt.Errorf("ClickHouse has no %s job", b.Job)
		}
		if b.Restore != nil && b.Restore.Mode != RestoreNew {
			return errors.New("a ClickHouse restore goes into a new database, for now")
		}
		if b.ConfigPath != "" && !ValidClickHouseAdminFile(b.ConfigPath) {
			return fmt.Errorf("%s is not an admin file the agent will read", b.ConfigPath)
		}
	case EngineMongoDB:
		// mongodump of one database, full backups only; a restore goes into
		// a new database (agent backup_mongo.go).
		if (b.Kind != "" && b.Kind != BackupKindFull) || (b.Format != "" && b.Format != BackupFormatLogical) || len(b.Parts) > 0 {
			return errors.New("MongoDB backups are full backups only, for now")
		}
		switch b.Job {
		case BackupJobDump, BackupJobRestore, BackupJobCatalog, BackupJobPrune, BackupJobCDC, BackupJobMaint, BackupJobMaintSurvey,
			BackupJobTest, BackupJobDropTest, BackupJobVerify, BackupJobIntegrity:
		default:
			return fmt.Errorf("MongoDB has no %s job", b.Job)
		}
		if len(b.Checks) > 0 {
			return errors.New("checks of your own are for Postgres, MySQL and ClickHouse test restores")
		}
		if b.Restore != nil && b.Restore.Mode != RestoreNew {
			return errors.New("a MongoDB restore goes into a new database, for now")
		}
		if b.ConfigPath != "" && !ValidMongoAdminFile(b.ConfigPath) {
			return fmt.Errorf("%s is not an admin file the agent will read", b.ConfigPath)
		}
	case EngineRedis:
		// Maintenance only: Redis backups are not in Argus.
		switch b.Job {
		case BackupJobMaint, BackupJobMaintSurvey:
		default:
			return fmt.Errorf("Redis has no %s job", b.Job)
		}
		if b.Kind != "" || b.Format != "" || len(b.Parts) > 0 || b.Restore != nil {
			return errors.New("Redis backups are not in Argus")
		}
		if b.ConfigPath != "" && !ValidRedisConfPath(b.ConfigPath) {
			return fmt.Errorf("%s is not a redis.conf the agent will read", b.ConfigPath)
		}
	default:
		return fmt.Errorf("backups are not for %s", b.Engine)
	}
	valid := func(n string) bool { return ValidBackupDBName(b.Engine, n) }
	if !LocalPGHost(b.Host) && !b.reachedThroughPooler() {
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
	if b.Job == BackupJobObjects && b.Engine != "" && b.Engine != EnginePostgres {
		return errors.New("picking what to back up is for Postgres, for now")
	}
	if err := b.validateSelection(); err != nil {
		return err
	}
	switch b.Job {
	case BackupJobReplicaPrimary, BackupJobReplicaClone:
		if err := b.Replica.Validate(b.Job); err != nil {
			return err
		}
	case BackupJobCluster:
		if err := b.Cluster.validate(b.Engine, time.Now()); err != nil {
			return err
		}
	case BackupJobMaint:
		if err := b.Maint.Validate(b.Engine); err != nil {
			return err
		}
	case BackupJobMaintSurvey:
		if err := ValidateMaintSurvey(b.Engine); err != nil {
			return err
		}
	case BackupJobCDC:
		if err := b.CDC.Validate(); err != nil {
			return err
		}
		if b.Engine != EngineMSSQL && (b.CDC.Op == CDCStartJob || b.CDC.Op == CDCStartAgent) {
			return errors.New("starting a capture job is for SQL Server")
		}
		if (b.Engine == EngineMySQL || b.Engine == EngineMongoDB) && b.CDC.Op != CDCStatus {
			return fmt.Errorf("%s change capture is read only", b.Engine)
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
		if err := b.validateKind(); err != nil {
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
		if err := b.validateParts(); err != nil {
			return err
		}
		if err := b.validateStopAt(); err != nil {
			return err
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
		if err := b.validateParts(); err != nil {
			return err
		}
		if err := ValidateTestChecks(b.Checks); err != nil {
			return err
		}
	case BackupJobVerify:
		if !ValidBackupID.MatchString(b.BackupID) {
			return errors.New("the grant does not name the backup it verifies")
		}
		if b.Verify == nil || (b.Verify.Source != "local" && b.Verify.Source != "stream") {
			return errors.New("the grant does not say where the backup to verify is")
		}
		if len(b.Parts) > 0 {
			return errors.New("a verify job reads one backup")
		}
		if b.Restore != nil || b.Test != nil || len(b.Checks) > 0 {
			return errors.New("a verify job reads the backup and restores nothing")
		}
		if err := b.validateParts(); err != nil {
			return err
		}
	case BackupJobIntegrity:
		if b.Restore != nil || b.Test != nil || len(b.Parts) > 0 {
			return errors.New("a corruption check reads the live database and nothing else")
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

// validateKind checks what a dump is asked to write.
func (b *GrantBackup) validateKind() error {
	if !ValidBackupKind(b.Kind) {
		return fmt.Errorf("unknown backup kind %q", b.Kind)
	}
	if !ValidBackupFormat(b.Format) {
		return fmt.Errorf("unknown backup format %q", b.Format)
	}
	switch b.Kind {
	case BackupKindDifferential, BackupKindIncremental:
		if b.Format != ChainFormat(b.Engine) {
			return fmt.Errorf("a differential or an incremental is a %s backup", ChainFormat(b.Engine))
		}
		if !ValidBackupID.MatchString(b.BaseID) || b.BaseID == b.BackupID {
			return errors.New("the grant does not name the backup this one builds on")
		}
	default:
		if b.BaseID != "" {
			return errors.New("a full backup builds on nothing")
		}
	}
	return nil
}

// validateParts checks the archive, or the chain, a restore or test reads.
func (b *GrantBackup) validateParts() error {
	if len(b.Parts) == 0 {
		if len(b.DataKey) == 0 || len(b.SHA256) != 64 {
			return errors.New("the grant does not carry the key and hash of the backup")
		}
		return nil
	}
	if len(b.Parts) > MaxBackupParts {
		return fmt.Errorf("a chain of at most %d backups", MaxBackupParts)
	}
	if b.DataKey != "" || b.SHA256 != "" {
		return errors.New("a chain's keys travel with its parts")
	}
	seen := map[string]bool{}
	for _, p := range b.Parts {
		if !ValidBackupID.MatchString(p.BackupID) || seen[p.BackupID] {
			return fmt.Errorf("not a chain of backups: %q", p.BackupID)
		}
		seen[p.BackupID] = true
		if len(p.DataKey) == 0 || len(p.SHA256) != 64 {
			return errors.New("each backup of the chain needs its key and hash")
		}
		if p.Source != "local" && p.Source != "stream" {
			return fmt.Errorf("unknown restore source %q", p.Source)
		}
	}
	if b.Parts[len(b.Parts)-1].BackupID != b.BackupID {
		return errors.New("the chain does not end with the backup it restores")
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
