package tunnel

import (
	"errors"
	"fmt"
	"regexp"
)

/*
The change capture watch on a Postgres server (plans/cdc-watch/design.md).

Every replication slot keeps the WAL its reader has not confirmed yet. A
reader that goes away (a Debezium connector nobody restarted, a subscription
dropped on the other side, a replica that was switched off) leaves its slot
behind, and the slot keeps WAL until the disk is full and Postgres stops.

The control plane asks each server's agent every few minutes, through a cdc
job (BackupJobCDC), what its slots are, who reads each one, how much WAL each
keeps, and how much room is left where the WAL lives. The job reads; the one
thing it changes is a drop of a slot nobody reads (CDCDropSlot), which the
control plane asks for only when an admin has turned the disk guard on and
the disk is about to fill. A person drops a slot through the admin operation
slot.drop instead, which goes through the database's approval like any
other change.
*/

// BackupJobCDC runs one change capture step on a Postgres server.
const BackupJobCDC = "cdc"

// Change capture steps.
const (
	// CDCStatus reads the slots, their readers and the disk. It changes
	// nothing.
	CDCStatus = "status"
	// CDCDropSlot drops one slot nobody reads, for the disk guard. Postgres
	// refuses it while the slot is in use.
	CDCDropSlot = "drop-slot"
	// CDCStartJob starts a SQL Server database's change data capture job
	// (Job: capture or cleanup) that was set up and has stopped. It starts
	// what is there; it never enables, creates or changes a job.
	CDCStartJob = "start-job"
	// CDCStartAgent starts SQL Server Agent on Windows, where the capture
	// jobs run. On Linux Agent is part of the server and cannot be started
	// alone.
	CDCStartAgent = "start-agent"
)

// AdminSlotDrop drops a replication slot, as the server's postgres account,
// for a person with the DBA level: the console's "Drop slot".
const AdminSlotDrop = "slot.drop"

// AdminSlotCreate creates a replication slot, physical or logical, as the
// server's postgres account, for a person with the DBA level: the
// Replication page's "Create slot". Like a drop, it waits for approval where
// the database's changes do: a slot keeps WAL from the moment it reserves
// it until it is read or dropped.
const AdminSlotCreate = "slot.create"

// AdminSlotList reads the server's replication slots now, logical and
// physical, with whether each is in use: the Replication page's Slots tab.
// It changes nothing; the watch behind Change capture reads the same slots
// every 5 minutes.
const AdminSlotList = "slot.list"

// GrantCDC is what a cdc job acts on.
type GrantCDC struct {
	Op string `json:"op"`
	// Slot is the slot drop-slot drops.
	Slot string `json:"slot,omitempty"`
	// Job is the job start-job starts: capture or cleanup.
	Job string `json:"job,omitempty"`
}

// slotName is a replication slot name as Postgres allows it: lower-case
// letters, digits and underscores, up to 63.
var slotName = regexp.MustCompile(`^[a-z0-9_]{1,63}$`)

// ValidSlotName says whether s is a name Postgres would give a slot.
func ValidSlotName(s string) bool { return slotName.MatchString(s) }

// Validate says what is wrong with g, or nil.
func (g *GrantCDC) Validate() error {
	if g == nil {
		return errors.New("the grant does not say which change capture step")
	}
	switch g.Op {
	case CDCStatus, CDCStartAgent:
		if g.Slot != "" || g.Job != "" {
			return fmt.Errorf("a %s step names no slot or job", g.Op)
		}
	case CDCDropSlot:
		if !ValidSlotName(g.Slot) || g.Job != "" {
			return fmt.Errorf("%q is not a replication slot name", g.Slot)
		}
	case CDCStartJob:
		if g.Job != "capture" && g.Job != "cleanup" || g.Slot != "" {
			return fmt.Errorf("%q is not a change data capture job; capture or cleanup", g.Job)
		}
	default:
		return fmt.Errorf("unknown change capture step %q", g.Op)
	}
	return nil
}

// PGSlotDropSQL is the statement that drops slot name.
func PGSlotDropSQL(name string) (string, error) {
	if !ValidSlotName(name) {
		return "", fmt.Errorf("%q is not a replication slot name", name)
	}
	return "SELECT pg_drop_replication_slot('" + name + "')", nil
}

// slotPlugin is a logical decoding output plugin's name: the shared library
// Postgres loads, so letters, digits and underscores only.
var slotPlugin = regexp.MustCompile(`^[a-z0-9_]{1,63}$`)

// PGSlotCreateSQL is the statement that creates slot name: physical, or
// logical decoding this database through plugin (pgoutput when empty). A
// physical slot reserves WAL only from its first reader on; one that
// reserved at once would keep WAL for a reader that may never come.
func PGSlotCreateSQL(name, kind, plugin string) (string, error) {
	if !ValidSlotName(name) {
		return "", fmt.Errorf("%q is not a replication slot name: lower-case letters, digits and underscores, up to 63", name)
	}
	switch kind {
	case "physical":
		return "SELECT pg_create_physical_replication_slot('" + name + "')", nil
	case "logical":
		if plugin == "" {
			plugin = "pgoutput"
		}
		if !slotPlugin.MatchString(plugin) {
			return "", fmt.Errorf("%q is not an output plugin name", plugin)
		}
		return "SELECT pg_create_logical_replication_slot('" + name + "', '" + plugin + "')", nil
	}
	return "", fmt.Errorf("a slot is physical or logical, not %q", kind)
}

// PGSlotText is the text an approval of slot.create or slot.drop is asked
// for, and what the agent records.
func PGSlotText(op *PGAdminOp) (string, error) {
	switch {
	case op != nil && op.Kind == AdminSlotCreate:
		return PGSlotCreateSQL(op.Name, op.SlotType, op.Plugin)
	case op != nil && op.Kind == AdminSlotDrop:
		return PGSlotDropSQL(op.Name)
	}
	return "", errors.New("not a slot change")
}

// PGSlotDropText is the text an approval of slot.drop is asked for, and what
// the agent records.
func PGSlotDropText(op *PGAdminOp) (string, error) {
	if op == nil || op.Kind != AdminSlotDrop {
		return "", errors.New("not a slot drop")
	}
	return PGSlotDropSQL(op.Name)
}

// PGCDCSlot is one replication slot, with whoever reads it now.
type PGCDCSlot struct {
	Name string `json:"name"`
	// Type is logical or physical; Plugin the output plugin of a logical
	// slot (pgoutput, wal2json…); Database the database a logical slot
	// decodes.
	Type     string `json:"type"`
	Plugin   string `json:"plugin,omitempty"`
	Database string `json:"database,omitempty"`
	Active   bool   `json:"active"`
	// WalStatus is Postgres's own word (13+): reserved, extended,
	// unreserved or lost. Lost means the WAL the reader needs is gone and
	// it can never resume.
	WalStatus string `json:"walStatus,omitempty"`
	// RetainedBytes is the WAL kept for the slot: from its restart_lsn to
	// the current position.
	RetainedBytes int64 `json:"retainedBytes"`
	// LagBytes is how far its reader's confirmed position is behind, for a
	// logical slot; -1 when unknown.
	LagBytes int64 `json:"lagBytes"`
	// Failover is set for a logical slot that a standby keeps in step
	// (Postgres 17+); nil before 17.
	Failover *bool `json:"failover,omitempty"`
	// SpillBytes is what decoding had to write to disk because a
	// transaction did not fit in logical_decoding_work_mem (14+).
	SpillBytes int64 `json:"spillBytes,omitempty"`
	// The reader now, from pg_stat_replication: its application_name, its
	// address (empty over the local socket) and the role it signed in as.
	ReaderApp  string `json:"readerApp,omitempty"`
	ReaderAddr string `json:"readerAddr,omitempty"`
	ReaderUser string `json:"readerUser,omitempty"`
	// ReaderState is the WAL sender's state: streaming, catchup, startup.
	ReaderState string `json:"readerState,omitempty"`
	// SentBehindBytes is how far the WAL sender's read position (sent_lsn)
	// is behind the server's: the WAL its reader has yet to be sent. A
	// reader catching up is far behind here and moving; -1 with no reader.
	SentBehindBytes int64 `json:"sentBehindBytes,omitempty"`
	// ReadBytes is how much WAL this connection has read: from the slot's
	// restart_lsn, where decoding starts on every connect, to sent_lsn.
	ReadBytes int64 `json:"readBytes,omitempty"`
	// ReaderAgeS is how long ago this connection began, in seconds, by the
	// server's clock.
	ReaderAgeS int64 `json:"readerAgeS,omitempty"`
	// ReaderStart names the connection: its backend_start, as Postgres
	// wrote it. Another value at the next reading is a reconnect.
	ReaderStart string `json:"readerStart,omitempty"`
	// ConfirmedPos is the slot's confirmed_flush_lsn as a byte position,
	// for telling whether the reader confirmed anything between two
	// readings; -1 when there is none (a physical slot).
	ConfirmedPos int64 `json:"confirmedPos,omitempty"`
}

// PGCDCStatus is what a status step found on a server.
type PGCDCStatus struct {
	Version    string `json:"version"`
	VersionNum int    `json:"versionNum"`
	WalLevel   string `json:"walLevel"`
	// MaxSlots and MaxSenders are the server's limits; the slots in use are
	// len(Slots).
	MaxSlots   int `json:"maxSlots"`
	MaxSenders int `json:"maxSenders"`
	// KeepLimitBytes is max_slot_wal_keep_size; -1 is unlimited.
	KeepLimitBytes int64 `json:"keepLimitBytes"`
	// Standbys counts physical standbys streaming from this server now.
	Standbys int `json:"standbys"`
	// InRecovery says this server is itself a standby.
	InRecovery bool        `json:"inRecovery"`
	Slots      []PGCDCSlot `json:"slots"`
	// Unkeyed are tables of the job's database that a publication covers
	// for updates or deletes and that have neither a primary key nor a
	// REPLICA IDENTITY: UPDATE and DELETE on them fail.
	Unkeyed []string `json:"unkeyed,omitempty"`
	// WalFreeBytes and WalDiskBytes are the room left on, and the size of,
	// the disk pg_wal is on; zero when the agent could not measure it.
	WalFreeBytes int64 `json:"walFreeBytes"`
	WalDiskBytes int64 `json:"walDiskBytes"`
	// Dropped says a drop-slot step dropped its slot.
	Dropped string `json:"dropped,omitempty"`
	// Conns is how full the server's connections are, for the watch's
	// "nearly full" alert (pgconns.go); nil from an older agent, or when
	// Postgres would not say.
	Conns *PGConnCount `json:"conns,omitempty"`
}

// MaxCDCSlots bounds the slots one status reports; a server with more is
// not one anyone runs on purpose.
const MaxCDCSlots = 500

// MaxCDCUnkeyed bounds the unkeyed tables one status reports.
const MaxCDCUnkeyed = 50

// MSCDCJob is one of a SQL Server database's two change data capture jobs.
type MSCDCJob struct {
	// Type is capture or cleanup; Name the SQL Agent job's name.
	Type    string `json:"type"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Running bool   `json:"running"`
	// LastOutcome is the last finished run: succeeded, failed, cancelled,
	// or empty when it never finished one (a capture job runs for ever).
	LastOutcome string `json:"lastOutcome,omitempty"`
	LastRunAt   string `json:"lastRunAt,omitempty"`
	// RetentionMin is how long the cleanup job keeps changes, in minutes.
	RetentionMin int `json:"retentionMin,omitempty"`
}

// MSCDCInstance is one capture instance: the change table of one source
// table.
type MSCDCInstance struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	// Missing counts the source table's columns the instance does not
	// capture: added after it was made, so no reader ever sees them.
	Missing    int    `json:"missing"`
	MissingCol string `json:"missingCol,omitempty"`
	CreatedAt  string `json:"createdAt,omitempty"`
}

// MSCDCReader is a session reading change data now: signed in to the
// database, and whose last statement read the cdc schema.
type MSCDCReader struct {
	App   string `json:"app,omitempty"`
	Host  string `json:"host,omitempty"`
	Login string `json:"login,omitempty"`
	// LastAt is when its last statement ended.
	LastAt string `json:"lastAt,omitempty"`
}

// MSCDCStatus is what a status step found on a SQL Server database.
type MSCDCStatus struct {
	Version  string `json:"version"`
	Platform string `json:"platform"`
	Enabled  bool   `json:"enabled"`
	// AgentState is SQL Server Agent's: Running, Stopped, or empty when it
	// could not be read.
	AgentState string `json:"agentState"`
	// LogReuseWait is sys.databases.log_reuse_wait_desc: REPLICATION means
	// the log waits for the capture job.
	LogReuseWait string          `json:"logReuseWait"`
	Recovery     string          `json:"recovery"`
	Jobs         []MSCDCJob      `json:"jobs"`
	Instances    []MSCDCInstance `json:"instances"`
	Readers      []MSCDCReader   `json:"readers"`
	// LatencyS is the last log scan's latency; -1 when none ran.
	LatencyS     int    `json:"latencyS"`
	LastScanAt   string `json:"lastScanAt,omitempty"`
	ScanErrors   int    `json:"scanErrors"`
	LastChangeAt string `json:"lastChangeAt,omitempty"`
	// LogUsedPct is how full the database's log is.
	LogUsedPct float64 `json:"logUsedPct"`
	// Started names what a start step started.
	Started string `json:"started,omitempty"`
}
