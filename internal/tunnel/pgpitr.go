package tunnel

import (
	"errors"
	"fmt"
	"time"
)

/*
Point-in-time recovery for a Postgres server. It works on the whole server
(the cluster), because that is what write-ahead log replay restores; one
database is then copied out of a restored copy with the ordinary restore.

	enable   archive_mode on, archive_command copying each finished WAL
	         segment into the archive, archive_timeout so at most a minute
	         is ever unarchived; Postgres must restart once to take it
	base     a base backup (pg_basebackup, compressed tar), the start of
	         every restore; old ones beyond Keep are pruned with the WAL
	         only they needed
	restore  a copy of the server as it was at a moment, started on its own
	         port beside the live one, listening on 127.0.0.1 only; the live
	         server is never touched
	drop     stops a copy and deletes it

The archive is on the database's server, in the postgres account's home
(argus-pitr/<port>), readable by that account alone. archive_command is a
plain `test ! -f ... && cp ...`, so archiving keeps working whatever
happens to the agent. All of it is DBA work, recorded before it runs.
*/

const (
	AdminPITRStatus  = "pitr.status"
	AdminPITREnable  = "pitr.enable"
	AdminPITRBase    = "pitr.base"
	AdminPITRRestore = "pitr.restore"
	AdminPITRDrop    = "pitr.drop"
)

// PITRKind says whether kind is one of the point-in-time operations.
func PITRKind(kind string) bool {
	switch kind {
	case AdminPITRStatus, AdminPITREnable, AdminPITRBase, AdminPITRRestore, AdminPITRDrop:
		return true
	}
	return false
}

// PITRKeepDefault is how many base backups are kept when Keep is unset.
const PITRKeepDefault = 7

// PGPITRSpec is what pitr.enable, pitr.base, pitr.restore and pitr.drop take.
type PGPITRSpec struct {
	// Keep is how many base backups to keep (enable and base).
	Keep int `json:"keep,omitempty"`
	// Restart restarts Postgres after enable, which archiving needs.
	Restart bool `json:"restart,omitempty"`
	// Target is the moment to restore to (RFC 3339), and Port the copy's.
	Target string `json:"target,omitempty"`
	Port   int    `json:"port,omitempty"`
	// Copy names the copy to drop.
	Copy string `json:"copy,omitempty"`
}

// ValidatePGPITR checks an operation before anything runs.
func ValidatePGPITR(op *PGAdminOp, now time.Time) error {
	if op.Kind == AdminPITRStatus {
		return nil
	}
	p := op.PITR
	if p == nil {
		p = &PGPITRSpec{}
		op.PITR = p
	}
	if p.Keep == 0 {
		p.Keep = PITRKeepDefault
	}
	if p.Keep < 1 || p.Keep > 90 {
		return errors.New("keep between 1 and 90 base backups")
	}
	switch op.Kind {
	case AdminPITRRestore:
		t, err := time.Parse(time.RFC3339, p.Target)
		if err != nil {
			return errors.New("say the moment to restore to, as a date and time")
		}
		if t.After(now) {
			return errors.New("that moment has not happened yet")
		}
		if p.Port < 1024 || p.Port > 65535 {
			return fmt.Errorf("the copy's port must be between 1024 and 65535, not %d", p.Port)
		}
	case AdminPITRDrop:
		if !ValidPITRCopy(p.Copy) {
			return errors.New("say which copy to remove")
		}
	}
	return nil
}

// ValidPITRCopy says whether name is a copy's name as the agent makes them:
// the moment it restores, as 20060102T150405Z, and its port.
func ValidPITRCopy(name string) bool {
	if len(name) < 18 || len(name) > 24 {
		return false
	}
	for _, r := range name {
		if !(r >= '0' && r <= '9' || r == 'T' || r == 'Z' || r == '-') {
			return false
		}
	}
	return true
}

// PGPITRText is what an operation records.
func PGPITRText(op PGAdminOp) string {
	p := op.PITR
	if p == nil {
		p = &PGPITRSpec{}
	}
	switch op.Kind {
	case AdminPITREnable:
		s := fmt.Sprintf("ALTER SYSTEM SET archive_mode = on; ALTER SYSTEM SET archive_command = '<copy to the Argus archive>'; ALTER SYSTEM SET archive_timeout = '60s'; -- keep %d base backups", p.Keep)
		if p.Restart {
			s += "; restart Postgres"
		}
		return s
	case AdminPITRBase:
		return fmt.Sprintf("-- pg_basebackup into the Argus archive, keeping the newest %d", p.Keep)
	case AdminPITRRestore:
		return fmt.Sprintf("-- restore a copy of this server as of %s, on 127.0.0.1 port %d", p.Target, p.Port)
	case AdminPITRDrop:
		return "-- stop and remove the restored copy " + p.Copy
	}
	return op.Kind
}

// PITRBase is one base backup.
type PITRBase struct {
	Name     string `json:"name"`
	Started  string `json:"started"`
	Finished string `json:"finished"`
	Bytes    int64  `json:"bytes"`
	// StartWAL is the first WAL segment a restore from it needs.
	StartWAL string `json:"startWal"`
}

// PITRCopy is one restored copy.
type PITRCopy struct {
	Name    string `json:"name"`
	Target  string `json:"target"`
	Port    int    `json:"port"`
	Running bool   `json:"running"`
	// State is how far recovery got, when it did not finish.
	Error string `json:"error,omitempty"`
}

// PGPITR answers every point-in-time operation: the state after it.
type PGPITR struct {
	Supported bool   `json:"supported"`
	Why       string `json:"why,omitempty"`
	// Archiving is whether archive_mode and Argus's archive_command are
	// in effect; Pending is set when they are written but Postgres has not
	// restarted yet.
	Archiving bool   `json:"archiving"`
	Pending   bool   `json:"pending,omitempty"`
	Other     string `json:"otherArchiveCommand,omitempty"`
	Keep      int    `json:"keep"`
	// From pg_stat_archiver.
	LastArchived    string     `json:"lastArchived,omitempty"`
	LastArchivedWAL string     `json:"lastArchivedWal,omitempty"`
	Failed          int64      `json:"failed"`
	LastFailed      string     `json:"lastFailed,omitempty"`
	Bases           []PITRBase `json:"bases"`
	Copies          []PITRCopy `json:"copies"`
	WALBytes        int64      `json:"walBytes"`
	// Earliest and Latest bound what can be restored now.
	Earliest string `json:"earliest,omitempty"`
	Latest   string `json:"latest,omitempty"`
	// Restarted and RestartError report an enable's restart.
	Restarted    bool   `json:"restarted,omitempty"`
	RestartError string `json:"restartError,omitempty"`
}
