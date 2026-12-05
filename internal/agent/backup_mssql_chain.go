package agent

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
SQL Server's own backup chain: a full that differentials and log backups
build on, a differential (BACKUP DATABASE … WITH DIFFERENTIAL) of what
changed since that full, and an incremental, which is a log backup (BACKUP
LOG) of what happened since the backup before it.

Unlike a copy-only full, a chain full is an ordinary full backup, so it
becomes the base of every later differential, Argus's or anyone's; and a
log backup truncates the log, so two tools taking log backups split the log
chain between them and neither can restore past the other's gap. Argus
therefore checks before each run that the chain is still its own, and takes
a full, saying why, when it is not:

  - a differential's base must still be the database's differential base
    (sys.master_files.differential_base_guid), or another full came since;
  - a log backup needs the FULL or BULK_LOGGED recovery model, a log chain
    the server has started (last_log_backup_lsn), and no log backup by
    anyone else since the one it builds on (msdb's history).

What each backup was is kept beside its archive (<id>.manifest, as for a
Postgres physical backup), from msdb's record of it: the backup set's id
and its LSNs, which is what the next run compares against. A restore reads
the chain in order, each WITH NORECOVERY but the last.
*/

// msChainInfo is what msdb recorded about one of Argus's chain backups.
type msChainInfo struct {
	SetUUID      string `json:"setUuid"`
	Type         string `json:"type"` // D full, I differential, L log
	FirstLSN     string `json:"firstLsn"`
	LastLSN      string `json:"lastLsn"`
	DiffBaseGUID string `json:"diffBaseGuid,omitempty"`
	FinishedAt   string `json:"finishedAt"`
}

// msShot is the backup a run takes after the checks.
type msShot struct {
	kind, format, note string
	summariesOn        bool
}

// msRecoveryModel is the database's recovery model and whether the server
// has a log chain for it.
func msRecoveryModel(ctx context.Context, a *mssqlAdmin, name string) (model string, logChain bool, err error) {
	var lsn sql.NullString
	err = a.db.QueryRowContext(ctx, `SELECT d.recovery_model_desc, CAST(rs.last_log_backup_lsn AS varchar(40))
	  FROM sys.databases d LEFT JOIN sys.database_recovery_status rs ON rs.database_id = d.database_id
	  WHERE d.name = @p1`, name).Scan(&model, &lsn)
	if err != nil {
		return "", false, errors.New(mssqlMessage(err))
	}
	return model, lsn.Valid && lsn.String != "", nil
}

// msForeignLog says when someone other than Argus last backed up the
// database's log, within the last week: the device name Argus writes always
// starts argus-.
func msForeignLog(ctx context.Context, a *mssqlAdmin, name string) (string, error) {
	var at sql.NullTime
	var dev sql.NullString
	err := a.db.QueryRowContext(ctx, `SELECT TOP 1 bs.backup_finish_date, mf.physical_device_name
	  FROM msdb.dbo.backupset bs JOIN msdb.dbo.backupmediafamily mf ON mf.media_set_id = bs.media_set_id
	  WHERE bs.database_name = @p1 AND bs.type = 'L' AND bs.is_copy_only = 0
	    AND bs.backup_finish_date > DATEADD(day, -7, GETDATE())
	    AND mf.physical_device_name NOT LIKE '%argus-%'
	  ORDER BY bs.backup_finish_date DESC`, name).Scan(&at, &dev)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", errors.New(mssqlMessage(err))
	}
	where := dev.String
	if where == "" {
		where = "a device Argus did not write"
	}
	return fmt.Sprintf("another tool backed up its log on %s, to %s; two tools taking log backups split the log between them, so Argus leaves the log to it",
		at.Time.Format("2 Jan 15:04"), where), nil
}

// msNewestLog is msdb's newest log backup of the database that broke no
// chain: its set id and last LSN, or "" when there is none.
func msNewestLog(ctx context.Context, a *mssqlAdmin, name string) (uuid, last string, err error) {
	err = a.db.QueryRowContext(ctx, `SELECT TOP 1 CAST(backup_set_uuid AS varchar(40)), CAST(last_lsn AS varchar(40))
	  FROM msdb.dbo.backupset WHERE database_name = @p1 AND type = 'L' AND is_copy_only = 0
	  ORDER BY backup_finish_date DESC, last_lsn DESC`, name).Scan(&uuid, &last)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", errors.New(mssqlMessage(err))
	}
	return uuid, last, nil
}

// msDiffBase is the database's differential base now.
func msDiffBase(ctx context.Context, a *mssqlAdmin, name string) (string, error) {
	var g sql.NullString
	err := a.db.QueryRowContext(ctx, `SELECT CAST(differential_base_guid AS varchar(40)) FROM sys.master_files
	  WHERE database_id = DB_ID(@p1) AND file_id = 1`, name).Scan(&g)
	if err != nil {
		return "", errors.New(mssqlMessage(err))
	}
	return g.String, nil
}

// lsnAfter says whether LSN x comes after y; LSNs are decimal numbers too
// long for an int64.
func lsnAfter(x, y string) bool {
	a, ok1 := new(big.Int).SetString(strings.TrimSpace(x), 10)
	b, ok2 := new(big.Int).SetString(strings.TrimSpace(y), 10)
	return ok1 && ok2 && a.Cmp(b) > 0
}

// msBase reads what Argus kept about the backup this one builds on.
func (j *backupJob) msBase() (msChainInfo, error) {
	var info msChainInfo
	b, err := os.ReadFile(j.manifestPath(j.b.BaseID))
	if err != nil {
		return info, err
	}
	return info, json.Unmarshal(b, &info)
}

// msPlan settles what this run takes: what the grant asks for when the
// chain is still Argus's, else a full and why.
func (j *backupJob) msPlan(ctx context.Context, a *mssqlAdmin) (msShot, error) {
	shot := msShot{kind: j.b.Kind, format: j.b.Format}
	if shot.kind == "" {
		shot.kind = tunnel.BackupKindFull
	}
	if shot.format == "" {
		shot.format = tunnel.BackupFormatLogical
	}
	if shot.format != tunnel.BackupFormatNative {
		return shot, nil
	}
	full := func(why string) msShot {
		return msShot{kind: tunnel.BackupKindFull, format: tunnel.BackupFormatNative, note: why, summariesOn: shot.summariesOn}
	}
	model, logChain, err := msRecoveryModel(ctx, a, j.b.Name)
	if err != nil {
		return shot, err
	}
	// The log can only be backed up in the FULL recovery model; the grant
	// says whether Argus may put the database in it.
	if model == "SIMPLE" && j.b.Summaries && (shot.kind == tunnel.BackupKindFull || shot.kind == tunnel.BackupKindIncremental) {
		if _, err := a.db.ExecContext(ctx, "ALTER DATABASE "+tunnel.MSSQLIdent(j.b.Name)+" SET RECOVERY FULL"); err != nil {
			return shot, fmt.Errorf("could not put %s in the FULL recovery model: %s", j.b.Name, mssqlMessage(err))
		}
		shot.summariesOn, model, logChain = true, "FULL", false
		if shot.kind == tunnel.BackupKindIncremental {
			return full("Argus put " + j.b.Name + " in the FULL recovery model so its log can be backed up, and took a full backup for the log backups to start from"), nil
		}
	}
	switch shot.kind {
	case tunnel.BackupKindDifferential:
		base, err := j.msBase()
		if err != nil {
			return full("The full backup it would build on is no longer on this server, so this is a full backup"), nil
		}
		now, err := msDiffBase(ctx, a, j.b.Name)
		if err != nil {
			return shot, err
		}
		if !strings.EqualFold(now, base.SetUUID) {
			return full("Another full backup of " + j.b.Name + " was taken after Argus's, so a differential would not build on Argus's; this is a full backup"), nil
		}
	case tunnel.BackupKindIncremental:
		if model == "SIMPLE" {
			return full(j.b.Name + " is in the SIMPLE recovery model, which keeps no log to back up, so this is a full backup"), nil
		}
		if !logChain {
			return full("SQL Server has no log chain for " + j.b.Name + " yet (it starts at a full backup), so this is a full backup"), nil
		}
		if why, err := msForeignLog(ctx, a, j.b.Name); err != nil {
			return shot, err
		} else if why != "" {
			return full("Not an incremental: " + why), nil
		}
		base, err := j.msBase()
		if err != nil {
			return full("The backup it would build on is no longer on this server, so this is a full backup"), nil
		}
		uuid, last, err := msNewestLog(ctx, a, j.b.Name)
		if err != nil {
			return shot, err
		}
		if uuid != "" && !strings.EqualFold(uuid, base.SetUUID) && lsnAfter(last, base.LastLSN) {
			return full("Another tool backed up the log after Argus's last backup, so the chain has a gap; this is a full backup"), nil
		}
	}
	return shot, nil
}

// msStatement is the BACKUP statement for shot, to srvBak.
func msStatement(name, srvBak, comp string, shot msShot) string {
	with := " WITH CHECKSUM, INIT, FORMAT"
	switch {
	case shot.format != tunnel.BackupFormatNative:
		with = " WITH COPY_ONLY, CHECKSUM, INIT, FORMAT"
	case shot.kind == tunnel.BackupKindDifferential:
		with = " WITH DIFFERENTIAL, CHECKSUM, INIT, FORMAT"
	}
	if comp != "" {
		with += ", COMPRESSION"
	}
	what := "BACKUP DATABASE "
	if shot.format == tunnel.BackupFormatNative && shot.kind == tunnel.BackupKindIncremental {
		what = "BACKUP LOG "
	}
	return what + tunnel.MSSQLIdent(name) + " TO DISK = " + tunnel.MSSQLString(srvBak) + with
}

// msRecord is what msdb recorded about the backup just written to srvBak.
func msRecord(ctx context.Context, a *mssqlAdmin, name, srvBak string) (msChainInfo, error) {
	var info msChainInfo
	var finished time.Time
	var diff sql.NullString
	err := a.db.QueryRowContext(ctx, `SELECT TOP 1 CAST(bs.backup_set_uuid AS varchar(40)), bs.type,
	    CAST(bs.first_lsn AS varchar(40)), CAST(bs.last_lsn AS varchar(40)),
	    CAST(bs.differential_base_guid AS varchar(40)), bs.backup_finish_date
	  FROM msdb.dbo.backupset bs JOIN msdb.dbo.backupmediafamily mf ON mf.media_set_id = bs.media_set_id
	  WHERE bs.database_name = @p1 AND mf.physical_device_name = @p2
	  ORDER BY bs.backup_finish_date DESC`, name, srvBak).Scan(&info.SetUUID, &info.Type, &info.FirstLSN, &info.LastLSN, &diff, &finished)
	if err != nil {
		return info, fmt.Errorf("SQL Server's record of the backup could not be read: %s", mssqlMessage(err))
	}
	info.DiffBaseGUID, info.FinishedAt = diff.String, finished.UTC().Format(time.RFC3339)
	return info, nil
}

// msKeep writes what Argus keeps about a chain backup beside its archive.
func (j *backupJob) msKeep(info msChainInfo) error {
	b, err := json.Marshal(info)
	if err != nil {
		return err
	}
	return os.WriteFile(j.manifestPath(j.b.BackupID), b, 0o600)
}

// msBackupType is what RESTORE HEADERONLY says the backup is: 1 a full,
// 2 a log backup, 5 a differential.
func msBackupType(ctx context.Context, a *mssqlAdmin, srvBak string) (int, error) {
	rows, err := a.db.QueryContext(ctx, "RESTORE HEADERONLY FROM DISK = "+tunnel.MSSQLString(srvBak))
	if err != nil {
		return 0, errors.New(mssqlMessage(err))
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return 0, err
	}
	if !rows.Next() {
		return 0, errors.New("the backup has no backup set")
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return 0, err
	}
	for i, c := range cols {
		if c == "BackupType" {
			var t int
			_, err := fmt.Sscan(fmt.Sprint(vals[i]), &t)
			return t, err
		}
	}
	return 0, errors.New("RESTORE HEADERONLY did not say what the backup is")
}

// msRestoreChain restores the chain the grant lists into target, the full
// first and each later backup on top, all but the last WITH NORECOVERY.
// It returns the bytes read; on failure the caller drops target.
func (j *backupJob) msRestoreChain(ctx context.Context, a *mssqlAdmin, stg msStaging, target string, data <-chan []byte,
	prepare func() error) (int64, string, error) {
	var total int64
	n := len(j.b.Parts)
	for i, p := range j.b.Parts {
		path, cleanup, res := j.archivePart(ctx, p.BackupID, p.SHA256, p.Source, data)
		if res != nil {
			cleanup()
			return total, res.Stage, errors.New(res.Error)
		}
		key, err := base64.StdEncoding.DecodeString(p.DataKey)
		if err != nil || len(key) != 32 {
			cleanup()
			return total, "start", errors.New("the grant's key is not readable")
		}
		srvBak, locBak := stg.file("argus-restore-" + filepath.Base(p.BackupID) + ".bak")
		err = j.msUnpackPart(path, locBak, key, p.BackupID, stg.local)
		zero(key)
		if fi, e := os.Stat(path); e == nil {
			total += fi.Size()
		}
		cleanup()
		if err != nil {
			_ = os.Remove(locBak)
			return total, "unpacking", err
		}
		stage, err := j.msApply(ctx, a, i, n, target, srvBak, prepare)
		_ = os.Remove(locBak)
		if err != nil {
			return total, stage, err
		}
	}
	return total, "", nil
}

// msApply restores backup i of n from srvBak into target.
func (j *backupJob) msApply(ctx context.Context, a *mssqlAdmin, i, n int, target, srvBak string, prepare func() error) (string, error) {
	typ, err := msBackupType(ctx, a, srvBak)
	if err != nil {
		return "unpacking", fmt.Errorf("SQL Server cannot read backup %d of %d: %s", i+1, n, err)
	}
	if (i == 0) != (typ == 1) {
		return "unpacking", fmt.Errorf("backup %d of %d is not what the chain needs there", i+1, n)
	}
	if i == n-1 && j.stopAt() != "" && typ != 2 {
		return "unpacking", errors.New("a restore to a moment ends with a log backup, and this chain does not")
	}
	recovery := "NORECOVERY"
	if i == n-1 {
		recovery = "RECOVERY"
	}
	var q string
	switch typ {
	case 1:
		files, err := msFiles(ctx, a, srvBak)
		if err != nil {
			return "unpacking", fmt.Errorf("SQL Server cannot read the backup: %s", err)
		}
		moves, err := msMoves(ctx, a, target, j.b.BackupID, files)
		if err != nil {
			return "unpacking", err
		}
		if err := prepare(); err != nil {
			return "preparing", err
		}
		q = "RESTORE DATABASE " + tunnel.MSSQLIdent(target) + " FROM DISK = " + tunnel.MSSQLString(srvBak) + " WITH " + moves + ", CHECKSUM, " + recovery
	case 5:
		q = "RESTORE DATABASE " + tunnel.MSSQLIdent(target) + " FROM DISK = " + tunnel.MSSQLString(srvBak) + " WITH CHECKSUM, " + recovery
	case 2:
		stop := ""
		if at := j.stopAt(); at != "" {
			local, err := msServerTime(ctx, a, at)
			if err != nil {
				return "restoring", err
			}
			stop = ", STOPAT = " + tunnel.MSSQLString(local)
		}
		q = "RESTORE LOG " + tunnel.MSSQLIdent(target) + " FROM DISK = " + tunnel.MSSQLString(srvBak) + " WITH CHECKSUM, " + recovery + stop
	default:
		return "unpacking", fmt.Errorf("backup %d of %d is of a kind Argus does not restore (%d)", i+1, n, typ)
	}
	j.progress("restoring", fmt.Sprintf("%d of %d: %s", i+1, n, strings.SplitN(q, " FROM", 2)[0]), -1)
	if err := j.msExec(ctx, a, "restoring", q); err != nil {
		return "restoring", fmt.Errorf("restoring backup %d of %d failed: %s", i+1, n, err)
	}
	if i == n-1 && j.stopAt() != "" {
		// A moment after the log ends leaves the database restoring,
		// waiting for more log, with only a warning.
		var state string
		if err := a.db.QueryRowContext(ctx, `SELECT state_desc FROM sys.databases WHERE name = @p1`, target).Scan(&state); err != nil {
			return "restoring", err
		}
		if state != "ONLINE" {
			return "restoring", fmt.Errorf("%s is after the last log backup ends, so the database stayed %s; pick an earlier moment, or the next log backup", j.stopAt(), strings.ToLower(state))
		}
	}
	return "", nil
}

// stopAt is the moment a restore stops at, or "".
func (j *backupJob) stopAt() string {
	if j.b.Restore == nil {
		return ""
	}
	return j.b.Restore.StopAt
}

// msServerTime is an RFC 3339 moment as the server's own local time, which
// is how STOPAT reads it, at the server's offset now.
func msServerTime(ctx context.Context, a *mssqlAdmin, rfc string) (string, error) {
	var local string
	err := a.db.QueryRowContext(ctx, `SELECT CONVERT(varchar(30), CAST(SWITCHOFFSET(CAST(@p1 AS datetimeoffset(3)),
 DATENAME(TZOFFSET, SYSDATETIMEOFFSET())) AS datetime2(3)), 126)`, rfc).Scan(&local)
	if err != nil {
		return "", fmt.Errorf("could not read the server's time zone: %w", err)
	}
	return local, nil
}
