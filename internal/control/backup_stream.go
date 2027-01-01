package control

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/storage"
	"github.com/gsoultan/argus/internal/tunnel"
)

/*
A backup that comes up the tunnel, passed on to where it is kept as it
arrives.

It used to wait in the control plane's temp folder until all of it was
there, so the largest backup was the size of disk a control plane needed,
and one that did not fit failed after the whole dump. Now a chunk that
arrives is written to the destination under an unfinished name (or as a part
of a multipart upload), and the file takes its own name only once its size
and hash are the ones the agent reported for the file it wrote and read
back.

A destination that goes away is waited for (streamPatience), and the file
goes on from where it was. What a failed backup left there is removed; when
that cannot be done now, or this program ends in the middle, the row says
what is left (database_backups.unfinished) and the sweep removes it.
*/

// streamPatience is how long a destination may be away in the middle of a
// backup. The agent waits a little longer for its data to be taken
// (agent/backup.go, uploadStall).
var streamPatience = 10 * time.Minute

// streamedCopy is one backup's copy on its way.
type streamedCopy struct {
	a     *API
	ctx   context.Context
	files backupFiles
	db    Database
	row   DatabaseBackup

	// key and size are known before the first chunk when the agent said
	// what it would send (tunnel.UploadBegin); else the key is settled from
	// what was asked for, and the size is not known.
	key  string
	size int64

	up      storage.Upload
	sum     hash.Hash
	n       int64
	checked int64
	ended   bool
	stored  bool
	kept    bool
}

// unfinished is what a row remembers of a copy that is not kept yet.
type unfinished struct {
	Key string `json:"key"`
	Ref string `json:"ref,omitempty"`
	// Whole is a copy that took its name, or may have: that goes too.
	Whole bool `json:"whole,omitempty"`
}

func (u unfinished) String() string {
	b, _ := json.Marshal(u)
	return string(b)
}

func (c *streamedCopy) start() error {
	if c.key == "" {
		c.key = c.a.backupFileKey(c.ctx, c.files, c.db, c.row)
	}
	up, err := c.files.StartUpload(c.ctx, c.key, storage.UploadOptions{Size: c.size, Patience: streamPatience,
		OnWait: func(why error) {
			c.a.log.Warn("backup: waiting for the destination to come back", "backup", c.row.ID, "error", why)
			_ = c.a.store.BackupProgress(c.ctx, c.row.ID, "uploading",
				"waiting for "+c.a.targetName(c.ctx, c.row.TargetID)+" to come back: "+why.Error(), c.n)
		}})
	if err != nil {
		return fmt.Errorf("the destination would not take the backup: %w", err)
	}
	c.up, c.sum = up, sha256.New()
	c.remember(false)
	return nil
}

// remember writes down what is at the destination, before it has to be
// found again by a program that did not put it there.
func (c *streamedCopy) remember(whole bool) {
	if err := c.a.store.SetBackupUnfinished(context.WithoutCancel(c.ctx), c.row.ID,
		unfinished{Key: c.up.Key(), Ref: c.up.Ref(), Whole: whole}.String()); err != nil {
		c.a.log.Warn("backup: could not record an unfinished copy", "backup", c.row.ID, "error", err)
	}
}

// write takes the next chunk; nil is the end.
func (c *streamedCopy) write(p []byte) error {
	if c.ended {
		return errors.New("the agent sent data after the end of the backup")
	}
	if c.up == nil {
		if err := c.start(); err != nil {
			return err
		}
	}
	if p == nil {
		c.ended = true
		return nil
	}
	// The control plane's own storage can be this machine's disk, which
	// must not fill up; every other destination says so itself.
	if f, ok := c.up.(interface{ Folder() string }); ok && (c.n == 0 || c.n-c.checked >= spoolCheckEvery) {
		c.checked = c.n
		if err := spoolRoom(f.Folder(), max(int64(len(p)), c.size-c.n)); err != nil {
			return err
		}
	}
	_, _ = c.sum.Write(p)
	n, err := c.up.Write(p)
	c.n += int64(n)
	return err
}

// keep puts the copy under its name when it is the file the agent wrote.
func (c *streamedCopy) keep(res tunnel.BackupResult) error {
	switch {
	case c.up == nil || !c.ended:
		return errors.New("the agent reported success but no upload arrived")
	case c.n != res.Bytes:
		return fmt.Errorf("the upload is %d bytes, the agent wrote %d", c.n, res.Bytes)
	case res.SHA256 != "" && hex.EncodeToString(c.sum.Sum(nil)) != res.SHA256:
		return errors.New("the upload does not hash to what the agent wrote")
	}
	defer c.a.stillWorking(c.ctx, c.row.ID, "uploading", "finishing the copy", c.n)()
	// From here the whole file can be there, whatever Commit answers.
	c.remember(true)
	if err := c.up.Commit(); err != nil {
		return fmt.Errorf("storing the backup as %s failed: %w", c.key, err)
	}
	c.stored = true
	if c.up.Reconnected() {
		if err := c.readBack(); err != nil {
			return err
		}
	}
	return nil
}

// readBack hashes the copy where it is kept.
func (c *streamedCopy) readBack() error {
	rc, err := c.files.Get(c.ctx, c.up.Key())
	if err != nil {
		return fmt.Errorf("the destination went away while the backup was written, and the copy could not be read back: %w", err)
	}
	defer rc.Close()
	h := sha256.New()
	if _, err := io.Copy(h, rc); err != nil {
		return fmt.Errorf("the destination went away while the backup was written, and the copy could not be read back: %w", err)
	}
	if string(h.Sum(nil)) != string(c.sum.Sum(nil)) {
		return errors.New("the destination went away while the backup was written, and its copy is not what was sent")
	}
	return nil
}

// drop removes a copy the backup does not keep.
func (c *streamedCopy) drop() {
	if c.up == nil || c.kept {
		return
	}
	if err := c.up.Abort(); err != nil {
		c.a.log.Warn("backup: an unfinished copy is still at the destination; it will be removed later",
			"backup", c.row.ID, "key", c.up.Key(), "error", err)
		return
	}
	c.forget()
}

// forget clears what the row remembers: nothing is left there that the row
// does not keep.
func (c *streamedCopy) forget() {
	_ = c.a.store.SetBackupUnfinished(context.WithoutCancel(c.ctx), c.row.ID, "")
}

// stillWorking reports on a running backup while the control plane is at
// something long, so that the sweep does not count it as lost.
func (a *API) stillWorking(ctx context.Context, id, stage, detail string, bytes int64) (stop func()) {
	_ = a.store.BackupProgress(ctx, id, stage, detail, bytes)
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				_ = a.store.BackupProgress(ctx, id, stage, detail, bytes)
			case <-done:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	return func() { close(done) }
}

// relayNote is why a backup came through the control plane, when its
// destination takes one from the server itself.
func (c *streamedCopy) relayNote(direct *directUpload) string {
	switch {
	case direct == nil || direct.up == nil && direct.share == nil:
		return ""
	case direct.why != "":
		return "Sent through the control plane, not straight from " + c.db.Hostname + ": " + direct.why
	}
	return "Sent through the control plane: the agent on " + c.db.Hostname +
		" is too old to send backups straight to where they are kept; update it"
}

// kindNote says so when the file's name carries a kind the backup turned
// out not to be: an agent that does not announce what it sends settles it
// after the name was given.
func (c *streamedCopy) kindNote(kind string) string {
	if kind == "" || kind == c.row.Kind {
		return ""
	}
	pattern := ""
	if c.row.namePattern != nil {
		pattern = *c.row.namePattern
	} else if s, err := c.a.store.BackupSchedule(c.ctx, c.db.ID); err == nil {
		pattern = s.NamePattern
	}
	if !strings.Contains(pattern, "{type}") {
		return ""
	}
	return "The file is named for " + c.row.Kind + " and is " + kind + ": update the agent on " + c.db.Hostname
}

/* ── What is left behind ─────────────────────────────────────────────────── */

const (
	// leftoverAfter is how long after a backup ended what it left is looked
	// for: whoever ran it may still be removing it.
	leftoverAfter = 15 * time.Minute
	// leftoverFor is how long it is tried. A bucket or a share gone for
	// longer is not coming back for this.
	leftoverFor = 30 * 24 * time.Hour
	leftoverTry = 2 * time.Minute
)

// SetBackupUnfinished records what of a backup is at its destination and
// not kept; "" is nothing.
func (s *Store) SetBackupUnfinished(ctx context.Context, id, what string) error {
	_, err := s.db(ctx).Exec(ctx, `UPDATE database_backups SET unfinished = $2 WHERE id = $1::uuid`, id, what)
	return err
}

// SetBackupNote says something of a backup that still runs; its end writes
// its own.
func (s *Store) SetBackupNote(ctx context.Context, id, note string) error {
	_, err := s.db(ctx).Exec(ctx, `UPDATE database_backups SET note = $2 WHERE id = $1::uuid AND state = 'running'`, id, note)
	return err
}

type leftover struct{ id, target, what string }

// leftovers are the backups that ended some time ago and left something at
// their destination.
func (s *Store) leftovers(ctx context.Context) ([]leftover, error) {
	rows, err := s.db(ctx).Query(ctx, `SELECT id::text, coalesce(target_id::text, ''), unfinished FROM database_backups
		WHERE unfinished <> '' AND state <> 'running' AND finished_at < now() - $1::interval AND finished_at > now() - $2::interval
		ORDER BY finished_at DESC LIMIT 20`,
		fmt.Sprintf("%d seconds", int(leftoverAfter.Seconds())), fmt.Sprintf("%d seconds", int(leftoverFor.Seconds())))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []leftover
	for rows.Next() {
		var l leftover
		if err := rows.Scan(&l.id, &l.target, &l.what); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// sweepLeftovers removes what failed backups left at their destinations.
func (a *API) sweepLeftovers(ctx context.Context) {
	if !a.jobs.clearing.TryLock() {
		return
	}
	defer a.jobs.clearing.Unlock()
	left, err := a.store.leftovers(ctx)
	if err != nil {
		a.log.Warn("backup: could not look for unfinished copies", "error", err)
		return
	}
	away := map[string]bool{}
	for _, l := range left {
		if away[l.target] {
			continue
		}
		if err := a.removeLeftover(ctx, l); err != nil {
			away[l.target] = true
			a.log.Warn("backup: an unfinished copy could not be removed yet", "backup", l.id, "error", err)
			continue
		}
		_ = a.store.SetBackupUnfinished(ctx, l.id, "")
	}
}

func (a *API) removeLeftover(ctx context.Context, l leftover) error {
	var u unfinished
	if err := json.Unmarshal([]byte(l.what), &u); err != nil || u.Key == "" {
		return nil // nothing it names
	}
	ctx, cancel := context.WithTimeout(ctx, leftoverTry)
	defer cancel()
	files, done, err := a.backupFilesFor(ctx, l.target)
	if err != nil {
		return err
	}
	defer done()
	if err := files.DiscardUpload(ctx, u.Key, u.Ref); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !u.Whole {
		return nil
	}
	// The whole file may be there: the backup's own, unless another backup
	// has the name by now.
	if taken, err := a.store.backupKeyKept(ctx, l, u.Key); err != nil || taken {
		return err
	}
	return files.Delete(ctx, u.Key)
}

// backupKeyKept says whether another backup's copy is under key.
func (s *Store) backupKeyKept(ctx context.Context, l leftover, key string) (bool, error) {
	var n int
	err := s.db(ctx).QueryRow(ctx, `SELECT count(*) FROM database_backups
		WHERE id <> $1::uuid AND coalesce(target_id::text, '') = $2 AND state IN ('running', 'done')
			AND (storage_key = $3 OR file_name = $3)`, l.id, l.target, key).Scan(&n)
	return n > 0, err
}

/* ── Trying a scheduled backup again ─────────────────────────────────────── */

// backupRetries is how long after each failure in a row a scheduled backup
// is tried again. After the last it waits for its next time.
var backupRetries = []time.Duration{5 * time.Minute, 20 * time.Minute, time.Hour}

// worthRetrying says whether a backup that failed at stage may well work in
// a few minutes: it never started, or was lost on the way. A dump the
// database itself refused is not run again: it can take hours to fail the
// same way.
func worthRetrying(res tunnel.BackupResult) bool {
	return (res.Stage == "start" || res.Stage == "uploading") && res.Error != "cancelled"
}

// kindRank orders kinds by what they cover: a full stands in for a
// differential due with it, and either for an incremental.
func kindRank(kind string) int {
	return slices.Index([]string{tunnel.BackupKindFull, tunnel.BackupKindDifferential, tunnel.BackupKindIncremental},
		cmp.Or(kind, tunnel.BackupKindFull))
}

// dueRetry is the kind and time of the schedule's retry when it is due and
// nothing due at its own time covers it.
func (b BackupSchedule) dueRetry(now time.Time, due string, at *time.Time) bool {
	return b.RetryAt != nil && !b.RetryAt.After(now) && (at == nil || kindRank(b.retryKind) < kindRank(due))
}

// RetryBackup puts a failed scheduled backup of kind up for another try. The
// time is zero when it will not be: it was tried enough, its schedule is
// off, or its next time comes first.
func (s *Store) RetryBackup(ctx context.Context, dbID, kind string) (time.Time, error) {
	b, err := s.BackupSchedule(ctx, dbID)
	if err != nil || !b.Exists || !b.Enabled || b.RetryAt != nil || b.Retries >= len(backupRetries) {
		return time.Time{}, err
	}
	kind = cmp.Or(kind, tunnel.BackupKindFull)
	at := time.Now().Add(backupRetries[b.Retries])
	for k, next := range map[string]*time.Time{tunnel.BackupKindFull: b.NextRunAt,
		tunnel.BackupKindDifferential: b.DiffNextAt, tunnel.BackupKindIncremental: b.IncrNextAt} {
		if next != nil && !next.After(at) && kindRank(k) <= kindRank(kind) {
			return time.Time{}, nil
		}
	}
	_, err = s.db(ctx).Exec(ctx, `UPDATE database_backup_schedules SET retry_at = $2, retry_kind = $3, retries = retries + 1
		WHERE database_id = $1::uuid`, dbID, at, kind)
	return at, err
}

// startedScheduled clears the retry a run of kind stands in for. fresh is a
// run at its own time, which starts the count of retries again.
func (s *Store) startedScheduled(ctx context.Context, b BackupSchedule, kind string, fresh bool) error {
	if b.RetryAt != nil && kindRank(b.retryKind) < kindRank(kind) {
		return nil
	}
	_, err := s.db(ctx).Exec(ctx, `UPDATE database_backup_schedules
		SET retry_at = NULL, retry_kind = '', retries = CASE WHEN $2 THEN 0 ELSE retries END
		WHERE database_id = $1::uuid`, b.DatabaseID, fresh)
	return err
}

// postponeRetry puts a retry that found another backup running back.
func (s *Store) postponeRetry(ctx context.Context, dbID, kind string) error {
	_, err := s.db(ctx).Exec(ctx, `UPDATE database_backup_schedules SET retry_at = $2, retry_kind = $3
		WHERE database_id = $1::uuid AND retry_at IS NULL`, dbID, time.Now().Add(backupRetries[0]), kind)
	return err
}
