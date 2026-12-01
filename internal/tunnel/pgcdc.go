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
)

// AdminSlotDrop drops a replication slot, as the server's postgres account,
// for a person with the DBA level: the console's "Drop slot".
const AdminSlotDrop = "slot.drop"

// GrantCDC is what a cdc job acts on.
type GrantCDC struct {
	Op string `json:"op"`
	// Slot is the slot drop-slot drops.
	Slot string `json:"slot,omitempty"`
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
	case CDCStatus:
		if g.Slot != "" {
			return errors.New("a status names no slot")
		}
	case CDCDropSlot:
		if !ValidSlotName(g.Slot) {
			return fmt.Errorf("%q is not a replication slot name", g.Slot)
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
}

// MaxCDCSlots bounds the slots one status reports; a server with more is
// not one anyone runs on purpose.
const MaxCDCSlots = 500

// MaxCDCUnkeyed bounds the unkeyed tables one status reports.
const MaxCDCUnkeyed = 50
