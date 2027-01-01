package control

import (
	"bufio"
	"cmp"
	"context"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Backups that leave their own server, and files that arrive from elsewhere.

  - Restore onto another server: a Postgres backup, read from where it is
    kept (the control plane's storage, a backup destination, or its own
    server through the agent there, backup_read.go), is streamed to the
    agent on another server Argus manages, which restores it into a new
    database there. The person needs Owner on the backup's database (what a
    restore into a new database always needed) and Owner on a database of
    the other server (what lets them make one beside it). The restore row
    keeps the backup's database and names the other in target_database_id.

  - Download for pg_restore: the same file, decrypted by the control plane
    as it is sent, so pgAdmin or pg_restore reads it with no Argus tool and no
    secret. DBA, like the encrypted download, and audited as decrypted.

  - Upload a pg_dump archive: an admin sends a custom-format archive made
    anywhere; the control plane encrypts it as it arrives, exactly as an agent
    encrypts a dump, and keeps it as a backup of the database it was uploaded
    to until someone deletes it, where every restore (here, into a new database, onto another
    server, or replacing it with an approval) reads it. Admin or owner role
    only: a restore runs the archive's statements as the server's admin
    account, so the file is trusted as much as whoever chose it. Plain SQL is
    refused for the same reason and because pg_restore cannot read it.
*/

// errUploadedTest refuses a test restore of an uploaded file: a test
// judges a backup against the database's own history, which a file made
// elsewhere is not part of.
var errUploadedTest = errors.New("test restores check Argus's own backups against the database they were taken of; " +
	"this one was uploaded, so verify it instead, or restore it into a new database and look")

// remoteRestoreRule is why a backup cannot be restored onto another server,
// or "".
func remoteRestoreRule(db Database, b DatabaseBackup) string {
	switch {
	case db.Engine != tunnel.EnginePostgres && db.Engine != "":
		return "restoring onto another server is for Postgres backups for now"
	case tunnel.Chained(b.Format):
		return "this backup is part of a whole-server chain, which restores on its own server only; pick a logical full"
	case b.storageKey == "" && !db.TunnelConnected:
		return "this backup is kept only on " + db.Hostname + ", whose agent is not connected, so it cannot be read"
	}
	return ""
}

// restoreTarget loads the database a restore onto another server goes
// beside, and checks the person may make a database there.
func (a *API) restoreTarget(ctx context.Context, email, role string, src Database, targetID string) (Database, int, string) {
	t, err := a.store.Database(ctx, targetID)
	if err != nil {
		return t, http.StatusNotFound, "no such database to restore beside"
	}
	if t.Engine != tunnel.EnginePostgres && t.Engine != "" {
		return t, http.StatusBadRequest, t.Name + " on " + t.Hostname + " is not a Postgres database"
	}
	level, err := a.dbLevelOf(ctx, email, role, t.ID)
	if err != nil {
		return t, http.StatusBadGateway, "could not read your access to " + t.Name
	}
	if tunnel.LevelRank(level) < tunnel.LevelRank(tunnel.LevelOwner) {
		return t, http.StatusForbidden, "restoring onto " + t.Hostname + " needs Owner access to a database there; you have " +
			cmp.Or(level, "none") + " on " + t.Name
	}
	if !t.TunnelConnected {
		return t, http.StatusConflict, "the agent on " + t.Hostname + " is not connected, so nothing can run there"
	}
	return t, 0, ""
}

// sameServer is true when two databases are on one Postgres server.
func sameServer(x, y Database) bool {
	return x.AssetID == y.AssetID && x.Port == y.Port && x.Host == y.Host
}

// RestoreTarget is a server a backup can be restored onto: one Postgres
// database there the person holds Owner on, which the new database goes
// beside.
type RestoreTarget struct {
	DatabaseID      string `json:"databaseId"`
	Hostname        string `json:"hostname"`
	DBName          string `json:"dbname"`
	Port            int    `json:"port"`
	Label           string `json:"label"`
	TunnelConnected bool   `json:"tunnelConnected"`
}

// GET /api/v1/databases/{id}/restore-targets: the other Postgres servers
// this person may restore onto, one entry per server.
func (a *API) getRestoreTargets(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	sess, _ := a.authenticate(r)
	all, err := a.store.Databases(r.Context(), "")
	if err != nil {
		a.fail(w, "restore targets", err)
		return
	}
	out := []RestoreTarget{}
	seen := map[string]bool{}
	for _, t := range all {
		if t.Engine != tunnel.EnginePostgres && t.Engine != "" || sameServer(t, db) || strings.HasPrefix(t.Name, tunnel.TestDBPrefix) {
			continue
		}
		server := fmt.Sprintf("%s\x00%s\x00%d", t.AssetID, t.Host, t.Port)
		if seen[server] {
			continue
		}
		level, err := a.dbLevelOf(r.Context(), email, sess.Role, t.ID)
		if err != nil || tunnel.LevelRank(level) < tunnel.LevelRank(tunnel.LevelOwner) {
			continue
		}
		seen[server] = true
		out = append(out, RestoreTarget{DatabaseID: t.ID, Hostname: t.Hostname, DBName: t.Name, Port: t.Port,
			Label: t.Label, TunnelConnected: t.TunnelConnected})
	}
	writeJSON(w, http.StatusOK, out)
}

// downloadErr says why b's file could not be read. What the agent on its
// server says is for the person; a storage's own error is for the log.
func (a *API) downloadErr(w http.ResponseWriter, b DatabaseBackup, err error) {
	if b.storageKey != "" {
		a.fail(w, "backup download", err)
		return
	}
	// Not 502: a proxy in front may put its own page in a 502's place.
	writeErr(w, http.StatusConflict, err.Error())
}

// plainDownload streams b decrypted: the pg_dump archive inside. A frame
// that fails to open ends the response mid-body, so the browser marks the
// download failed rather than keeping a file cut short.
func (a *API) plainDownload(w http.ResponseWriter, r *http.Request, email string, db Database, b DatabaseBackup) {
	if db.Engine != tunnel.EnginePostgres && db.Engine != "" {
		writeErr(w, http.StatusBadRequest, "a download for pg_restore is for Postgres backups; download the encrypted file instead")
		return
	}
	if tunnel.Chained(b.Format) {
		writeErr(w, http.StatusBadRequest, "this backup is part of a whole-server chain, not a pg_dump archive; pick a logical full")
		return
	}
	key, err := unwrapDataKey(r.Context(), a, b)
	if err != nil {
		a.fail(w, "backup download", err)
		return
	}
	defer clear(key)
	rc, err := a.openBackupFile(r.Context(), db, b, email, "download")
	if err != nil {
		a.downloadErr(w, b, err)
		return
	}
	defer rc.Close()
	// Asked for on its own first: what the agent could not do reads better
	// than a file that does not open.
	br := bufio.NewReaderSize(rc, 1<<20)
	if _, err := br.Peek(1); err != nil {
		a.downloadErr(w, b, err)
		return
	}
	dr, err := tunnel.NewDumpReader(br, key, b.ID)
	if err != nil {
		a.downloadErr(w, b, fmt.Errorf("the backup's file does not open: %w", err))
		return
	}
	a.auditDB(r.Context(), "db.backup_downloaded", "notice", email, db.Hostname,
		fmt.Sprintf("Backup %s of %s (%d bytes encrypted) downloaded decrypted, as a pg_dump archive.", b.ID, db.Name, b.Bytes))
	name := strings.TrimSuffix(downloadName(db, b), ".argusdump") + ".dump"
	if b.UploadedName != "" {
		name = path.Base(b.UploadedName)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, strings.ReplaceAll(name, `"`, "")))
	w.Header().Set("Cache-Control", "no-store")
	if _, err := io.Copy(w, dr); err != nil {
		a.log.Warn("decrypted backup download stopped", "backup", b.ID, "error", err)
		panic(http.ErrAbortHandler)
	}
}

// POST /api/v1/databases/{id}/backups/upload?name=<file>&reason=<why>: the
// body is a pg_dump custom-format archive.
func (a *API) postBackupUpload(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	sess, _ := a.authenticate(r)
	if sess.Role != "admin" && sess.Role != "owner" {
		writeErr(w, http.StatusForbidden, "uploading a backup is for admins: restoring it runs everything in the file as "+
			db.Hostname+"'s admin account")
		return
	}
	if db.Engine != tunnel.EnginePostgres && db.Engine != "" {
		writeErr(w, http.StatusBadRequest, "uploading a backup is for Postgres databases for now")
		return
	}
	name := path.Base(strings.ReplaceAll(strings.TrimSpace(r.URL.Query().Get("name")), `\`, "/"))
	if name == "" || name == "." || name == "/" {
		name = "upload.dump"
	}
	if len(name) > 200 {
		name = name[:200]
	}
	reason := strings.TrimSpace(r.URL.Query().Get("reason"))
	priv, err := a.backupKeyFor(r.Context())
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	body := bufio.NewReaderSize(r.Body, 1<<20)
	head, _ := body.Peek(pgArchiveHead)
	info, err := pgArchiveInfo(head)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// From here on the browser may have gone: what is recorded is recorded.
	ctx := context.WithoutCancel(r.Context())
	sched, err := a.store.BackupSchedule(ctx, db.ID)
	if err != nil {
		a.fail(w, "backup upload", err)
		return
	}
	files, done, err := a.backupFilesFor(ctx, sched.TargetID)
	if err != nil {
		writeErr(w, http.StatusConflict, "the backup could not be kept in "+a.targetName(ctx, sched.TargetID)+": "+err.Error())
		return
	}
	defer done()
	note := fmt.Sprintf("Uploaded from %s: pg_dump %s of %s", name, shortVersion(info.DumpVersion), cmp.Or(info.DBName, "a database"))
	if info.ServerVersion != "" {
		note += " on Postgres " + shortVersion(info.ServerVersion)
	}
	row := DatabaseBackup{ID: uuid.New().String(), DatabaseID: db.ID, StartedBy: email, Reason: reason, StartedAt: time.Now(),
		TargetID: sched.TargetID, UploadedName: name, Note: note + ".", ServerVersion: info.ServerVersion}
	res, key, err := receiveUpload(ctx, files, db, row, body, priv.PublicKey(), info)
	if err != nil {
		a.auditDB(ctx, "db.backup_upload_failed", "warn", email, db.Hostname,
			fmt.Sprintf("Uploading %s as a backup of %s failed: %v", name, db.Name, err))
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	out, err := a.store.AddUpload(ctx, row, res, key)
	if err != nil {
		_ = files.Delete(ctx, key)
		a.fail(w, "backup upload", err)
		return
	}
	a.auditDB(ctx, "db.backup_uploaded", "notice", email, db.Hostname,
		fmt.Sprintf("%s Kept as backup %s of %s in %s (%d bytes)%s.", row.Note, row.ID, db.Name,
			a.targetName(ctx, sched.TargetID), res.Bytes, reasonSuffix(reason)))
	// Read it to the end on the server now, so a file pg_restore there
	// cannot open says so before anyone counts on it.
	if db.TunnelConnected {
		go func() {
			if _, err := a.RunBackupVerify(ctx, db, out, email); err != nil && !errors.Is(err, ErrVerifyRunning) {
				a.log.Warn("uploaded backup did not verify", "backup", out.ID, "error", err)
			}
		}()
	}
	writeJSON(w, http.StatusCreated, out)
}

// receiveUpload encrypts the body into a spool file, then stores it under
// the backup's own key. No database row exists while a file arrives: a slow
// upload would otherwise hold the one running backup a database may have,
// and its scheduled backup would be missed.
func receiveUpload(ctx context.Context, files backupFiles, db Database, row DatabaseBackup, body io.Reader,
	pub *ecdh.PublicKey, info pgArchive) (tunnel.BackupResult, string, error) {
	none := tunnel.BackupResult{}
	spool, err := os.CreateTemp("", "argus-upload-*.argusdump")
	if err != nil {
		return none, "", fmt.Errorf("could not spool the upload: %w", err)
	}
	defer os.Remove(spool.Name())
	defer spool.Close()
	hasher := sha256.New()
	out := &uploadCounter{w: io.MultiWriter(spool, hasher)}
	dw, hdr, err := tunnel.NewDumpWriter(out, pub, tunnel.DumpHeader{
		BackupID: row.ID, DatabaseID: db.ID, Organization: tenantIDOf(ctx), DBName: cmp.Or(info.DBName, db.Name),
		Host: db.Hostname, ServerVersion: info.ServerVersion, DumpVersion: info.DumpVersion,
		Compression: info.Compression, StartedAt: row.StartedAt.UTC(), Reason: row.Reason})
	if err != nil {
		return none, "", err
	}
	defer dw.Forget()
	n, err := io.CopyBuffer(struct{ io.Writer }{dw}, struct{ io.Reader }{body}, make([]byte, 1<<20))
	if err != nil {
		if out.err != nil {
			return none, "", out.err
		}
		return none, "", fmt.Errorf("the upload stopped after %s: %w", humanSize(n), err)
	}
	if err := dw.Close(); err != nil {
		return none, "", err
	}
	if err := spool.Sync(); err != nil {
		return none, "", err
	}
	key, err := files.PutKey(ctx, spool.Name(), fmt.Sprintf("backups/%s/%s.argusdump", db.ID, row.ID))
	if err != nil {
		return none, "", fmt.Errorf("storing the upload failed: %w", err)
	}
	return tunnel.BackupResult{OK: true, Bytes: out.n, SHA256: hex.EncodeToString(hasher.Sum(nil)),
		WrappedKey: hdr.WrappedKey + "." + hdr.Ephemeral, KeyID: hdr.KeyID, DumpVersion: info.DumpVersion,
		Compression: info.Compression}, key, nil
}

// uploadCounter counts what is spooled, and stops before the spool's disk
// is down to Argus's reserve.
type uploadCounter struct {
	w          io.Writer
	n, checked int64
	err        error
}

func (c *uploadCounter) Write(p []byte) (int, error) {
	if c.n == 0 || c.n-c.checked >= spoolCheckEvery {
		c.checked = c.n
		if c.err = spoolRoom(os.TempDir(), int64(len(p))); c.err != nil {
			return 0, c.err
		}
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	c.err = err
	return n, err
}

// shortVersion is "16.16" of "16.16 (Ubuntu 16.16-0ubuntu0.24.04.1)".
func shortVersion(v string) string {
	v, _, _ = strings.Cut(v, " ")
	return cmp.Or(v, "of an unknown version")
}

// AddUpload records a file that has been stored as a finished logical full.
func (s *Store) AddUpload(ctx context.Context, b DatabaseBackup, res tunnel.BackupResult, key string) (DatabaseBackup, error) {
	return scanBackup(s.db(ctx).QueryRow(ctx, `
		INSERT INTO database_backups (id, database_id, started_by, reason, state, destination, kind, format, chain_id, target_id,
			uploaded_name, note, server_version, dump_version, compression, bytes, sha256, wrapped_key, key_id, storage_key,
			started_at, finished_at, reported_at)
		VALUES ($1::uuid, $2::uuid, $3, $4, 'done', $5, 'full', 'logical', $1::uuid, nullif($6, '')::uuid,
			$7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, now(), now()) RETURNING `+backupCols,
		b.ID, b.DatabaseID, b.StartedBy, b.Reason, tunnel.BackupDestControl, b.TargetID, b.UploadedName, b.Note, b.ServerVersion,
		res.DumpVersion, res.Compression, res.Bytes, res.SHA256, res.WrappedKey, res.KeyID, key, b.StartedAt))
}
