package agent

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/caduceus/clickhouse"
	"github.com/klauspost/compress/zstd"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
ClickHouse backups, through the same service, grants and archive as the
other engines'.

	dump:    BACKUP DATABASE ─▶ <backup folder>/argus-<id>.zip ─▶ zstd ─▶ encrypt ─▶ <dir>/<db>/<id>.argusdump
	restore: archive ─hash─▶ decrypt ─▶ unzstd ─▶ <backup folder>/argus-restore-<id>.zip ─▶ RESTORE DATABASE … AS <new>

ClickHouse has no dump tool worth the name, and its own BACKUP is what keeps
every table engine, part and setting as it is. It writes on the server, into
a folder its configuration allows (backups.allowed_path, or a disk named in
backups.allowed_disk): by default <server path>/backups, which a fresh
install allows. The admin file can name another one with backup_dir =, or a
local disk with backup_disk =. The agent reads the zip there, encrypts it
like any other backup and removes it, so nothing readable is left beside the
server; a restore puts the decrypted zip back for RESTORE and removes it
after.

"Verified" means the archive decrypts and decompresses to the end and ends
as a zip does, with its central directory: a file cut short has none.

A restore goes into a new database, RESTORE DATABASE … AS. Replacing one in
place would mean dropping the live database first, which is refused for now.
*/

// chDumpFormat is the archive's format: ClickHouse's BACKUP zip, zstd-compressed.
const chDumpFormat = "clickhouse-backup"

// chZipEnd is the signature of a zip's end of central directory record.
var chZipEnd = []byte("PK\x05\x06")

// chBackupPoll is how often a running BACKUP or RESTORE is looked at.
const chBackupPoll = time.Second

// chRun is run for a ClickHouse database.
func (j *backupJob) chRun(ctx context.Context, data <-chan []byte) tunnel.BackupResult {
	switch j.b.Job {
	case tunnel.BackupJobTest:
		return j.engineTestRestore(ctx, data)
	case tunnel.BackupJobDropTest:
		return j.engineDropTest(ctx)
	case tunnel.BackupJobVerify:
		return j.verifyBackup(ctx, data)
	case tunnel.BackupJobIntegrity:
		return j.integrity(ctx)
	case tunnel.BackupJobChecks:
		return j.engineRunChecks(ctx)
	case tunnel.BackupJobCatalog:
		return j.chCatalog(ctx)
	case tunnel.BackupJobPrune:
		return j.prune()
	case tunnel.BackupJobDump:
		return j.chDump(ctx)
	case tunnel.BackupJobRestore:
		return j.chRestore(ctx, data)
	case tunnel.BackupJobMaint:
		return j.chMaint(ctx)
	case tunnel.BackupJobMaintSurvey:
		return j.chMaintSurvey(ctx)
	}
	return j.fail("start", fmt.Errorf("ClickHouse has no %s job", j.b.Job))
}

// chConn signs in as the administrator, as the clickhouse service does.
func (j *backupJob) chConn(ctx context.Context) (*chAdmin, error) {
	return chAdminConn(ctx, j.b.Host, j.b.Port, j.b.ConfigPath, j.cfg.ClickHouseAdminFile)
}

func (j *backupJob) chCatalog(ctx context.Context) tunnel.BackupResult {
	a, err := j.chConn(ctx)
	if err != nil {
		return j.fail("catalog", err)
	}
	defer a.close()
	c := tunnel.BackupCatalog{ServerVersion: a.version, RestoreVersion: a.version, Compression: tunnel.CompressionZstd,
		DumpVersion: "BACKUP DATABASE, ClickHouse " + a.version,
		PhysicalWhy: "differentials and incrementals of ClickHouse are not in Argus yet"}
	if _, err := chPlaceOf(ctx, a); err != nil {
		c.DumpVersion = err.Error()
	}
	c.Dir = j.cfg.Dir
	c.FreeBytes = freeBytes(j.cfg.Dir)
	c.Local = map[string]int64{}
	if entries, err := os.ReadDir(filepath.Join(j.cfg.Dir, filepath.Base(j.b.DatabaseID))); err == nil {
		for _, e := range entries {
			if fi, err := e.Info(); err == nil && strings.HasSuffix(e.Name(), backupExt) {
				c.Local[strings.TrimSuffix(e.Name(), backupExt)] = fi.Size()
			}
		}
	}
	return tunnel.BackupResult{OK: true, Catalog: &c}
}

// chPlace is where BACKUP writes: as ClickHouse names it, and the folder on
// this server.
type chPlace struct {
	disk string
	dir  string
}

// dest is the BACKUP or RESTORE destination of one file in the place.
func (p chPlace) dest(file string) string {
	if p.disk != "" {
		return "Disk(" + tunnel.ClickHouseString(p.disk) + ", " + tunnel.ClickHouseString(file) + ")"
	}
	return "File(" + tunnel.ClickHouseString(filepath.Join(p.dir, file)) + ")"
}

// here says whether the place is a folder on this machine, where the agent
// can read what BACKUP writes. ClickHouse in a container keeps its own
// folders inside it.
func (p chPlace) here() error {
	// The folder itself may not be there yet: ClickHouse makes it on its
	// first backup. Its parent, the server's data folder, is.
	dir := p.dir
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		dir = filepath.Dir(dir)
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return fmt.Errorf("ClickHouse writes backups to %s, which is not a folder the agent can read on this server "+
			"(is ClickHouse in a container?); put backup_dir = with a folder both see, listed in backups.allowed_path, in the admin file", p.dir)
	}
	return nil
}

// validBackupDir is a folder the admin file may name for backups.
func validBackupDir(d string) bool {
	return filepath.IsAbs(d) && filepath.Clean(d) == d && !strings.ContainsAny(d, "\x00\n'\\")
}

// chPlaceOf works out where backups go on this server, from the admin file
// and the server's disks.
func chPlaceOf(ctx context.Context, a *chAdmin) (chPlace, error) {
	if d := a.creds.backupDisk; d != "" {
		var path, typ string
		err := a.conn.QueryRow(ctx, "SELECT path, toString(type) FROM system.disks WHERE name = {d:String}",
			clickhouse.Named("d", d)).Scan(&path, &typ)
		switch {
		case errors.Is(err, clickhouse.ErrNoRows):
			return chPlace{}, fmt.Errorf("ClickHouse has no disk called %s, which the admin file names as backup_disk", d)
		case err != nil:
			return chPlace{}, fmt.Errorf("could not read the disks: %s", chMessage(err))
		case !strings.EqualFold(typ, "local"):
			return chPlace{}, fmt.Errorf("the backup disk %s is %s; the agent reads backups from a local disk only", d, typ)
		}
		return chPlace{disk: d, dir: filepath.Clean(path)}, nil
	}
	if d := a.creds.backupDir; d != "" {
		if !validBackupDir(d) {
			return chPlace{}, fmt.Errorf("backup_dir %q in the admin file is not an absolute folder", d)
		}
		return chPlace{dir: d}, nil
	}
	var path string
	if err := a.conn.QueryRow(ctx, "SELECT path FROM system.disks WHERE name = 'default'").Scan(&path); err != nil {
		return chPlace{}, fmt.Errorf("could not read where ClickHouse keeps its data: %s", chMessage(err))
	}
	return chPlace{dir: filepath.Join(path, "backups")}, nil
}

// chOpID is a BACKUP or RESTORE's id on the server: the backup's, and a
// random part, since the server keeps the ids of earlier runs.
func chOpID(kind, backupID string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "argus-" + kind + "-" + backupID + "-" + hex.EncodeToString(b)
}

// chWait waits for the BACKUP or RESTORE with id to finish, and says why it
// did not. A cancelled wait kills it.
func (j *backupJob) chWait(ctx context.Context, a *chAdmin, id, stage string) error {
	t := time.NewTicker(chBackupPoll)
	defer t.Stop()
	for {
		var status, why string
		var files, size uint64
		err := a.conn.QueryRow(ctx, "SELECT toString(status), error, num_files, total_size FROM system.backups WHERE id = {id:String}",
			clickhouse.Named("id", id)).Scan(&status, &why, &files, &size)
		if ctx.Err() != nil {
			j.chKill(ctx, id)
			return errors.New("cancelled")
		}
		if err != nil && !errors.Is(err, clickhouse.ErrNoRows) {
			return fmt.Errorf("could not follow it: %s", chMessage(err))
		}
		switch {
		case status == "BACKUP_CREATED" || status == "RESTORED":
			return nil
		case strings.HasSuffix(status, "_FAILED") || strings.HasSuffix(status, "_CANCELLED"):
			if i := strings.Index(why, ", Stack trace"); i > 0 {
				why = why[:i]
			}
			return errors.New(strings.TrimSpace(why))
		}
		j.progress(stage, fmt.Sprintf("%d files", files), int64(size))
		select {
		case <-ctx.Done():
		case <-t.C:
		}
	}
}

// chKill stops a BACKUP or RESTORE left running by a cancelled job.
func (j *backupJob) chKill(ctx context.Context, id string) {
	kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	a, err := j.chConn(kctx)
	if err != nil {
		return
	}
	defer a.close()
	_ = a.exec(kctx, "KILL QUERY WHERE query_id IN (SELECT query_id FROM system.backups WHERE id = {id:String}) ASYNC",
		clickhouse.Named("id", id))
}

func (j *backupJob) chDump(ctx context.Context) tunnel.BackupResult {
	if j.b.Kind != "" && j.b.Kind != tunnel.BackupKindFull {
		return j.fail("start", errors.New("ClickHouse takes full backups only, for now"))
	}
	a, err := j.chConn(ctx)
	if err != nil {
		return j.fail("start", err)
	}
	defer a.close()
	place, err := chPlaceOf(ctx, a)
	if err != nil {
		return j.fail("start", err)
	}
	if err := place.here(); err != nil {
		return j.fail("start", err)
	}
	file := "argus-" + j.b.BackupID + ".zip"
	local := filepath.Join(place.dir, file)
	// One left by an earlier try of this backup would make BACKUP refuse.
	_ = os.Remove(local)
	defer os.Remove(local)
	id := chOpID("backup", j.b.BackupID)
	j.progress("data", "BACKUP DATABASE", -1)
	q := "BACKUP DATABASE " + tunnel.ClickHouseIdent(j.b.Name) + " TO " + place.dest(file) +
		" SETTINGS id = " + tunnel.ClickHouseString(id) + " ASYNC"
	if err := a.exec(ctx, q); err != nil {
		return j.fail("data", fmt.Errorf("BACKUP DATABASE was refused: %s", chMessage(err)))
	}
	if err := j.chWait(ctx, a, id, "data"); err != nil {
		return j.fail("data", fmt.Errorf("BACKUP DATABASE failed: %s", chMessage(err)))
	}
	if _, err := os.Stat(local); err != nil {
		return j.fail("data", fmt.Errorf("ClickHouse wrote the backup to %s, which the agent cannot read: %w", local, err))
	}
	res := j.writeArchive(ctx, archiveSpec{
		format:      chDumpFormat,
		compression: func() string { return tunnel.CompressionZstd },
		produce: func(ctx context.Context, w io.Writer) error {
			f, err := openPlainFile(local)
			if err != nil {
				return err
			}
			defer f.Close()
			enc, err := zstd.NewWriter(w, zstd.WithEncoderLevel(zstd.SpeedFastest))
			if err != nil {
				return err
			}
			j.progress("data", file, 0)
			if _, err := io.Copy(enc, &countReader{r: f, job: j}); err != nil {
				_ = enc.Close()
				return err
			}
			return enc.Close()
		},
		failed: func(err error) error { return fmt.Errorf("could not read the backup ClickHouse wrote: %w", err) },
		verify: j.chVerify,
	})
	if !res.OK {
		return res
	}
	res.ServerVersion, res.DumpVersion = a.version, "BACKUP DATABASE, ClickHouse "+a.version
	res.Kind, res.Format = tunnel.BackupKindFull, tunnel.BackupFormatLogical
	return j.ship(ctx, res)
}

// openPlainFile opens path only if it is a regular file, not a symlink, and
// is still the file that was looked at when it opens. The backup folder is
// ClickHouse's account's to write, and the agent reads it as root.
func openPlainFile(path string) (*os.File, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a plain file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if after, err := f.Stat(); err != nil || !os.SameFile(before, after) {
		_ = f.Close()
		return nil, fmt.Errorf("%s changed while it was opened", path)
	}
	return f, nil
}

// chReader decrypts and decompresses the archive at path.
func (j *backupJob) chReader(path string, key []byte, id string) (io.Reader, func(), error) {
	return j.mySQLReader(path, key, id)
}

// chVerify reads the archive to its end, which must be a zip's.
func (j *backupJob) chVerify(_ context.Context, path string, key []byte) error {
	r, done, err := j.chReader(path, key, j.b.BackupID)
	if err != nil {
		return err
	}
	defer done()
	// The end record is 22 bytes and a comment of up to 64 KiB.
	tail, err := lastBytes(r, 22+65535)
	if err != nil {
		return fmt.Errorf("the file just written does not read back: %w", err)
	}
	if !bytes.Contains(tail, chZipEnd) {
		return errors.New("the backup does not end as a complete ClickHouse backup does; it was cut short")
	}
	return nil
}

// chBackupDB is the one database a BACKUP zip holds, from its
// metadata/<name>.sql, with ClickHouse's file name escaping undone.
func chBackupDB(path string) (string, error) {
	z, err := zip.OpenReader(path)
	if err != nil {
		return "", fmt.Errorf("the backup is not a ClickHouse backup: %w", err)
	}
	defer z.Close()
	var dbs []string
	for _, f := range z.File {
		rest, ok := strings.CutPrefix(f.Name, "metadata/")
		if !ok || strings.Contains(rest, "/") || !strings.HasSuffix(rest, ".sql") {
			continue
		}
		name, err := chUnescapeFileName(strings.TrimSuffix(rest, ".sql"))
		if err != nil {
			return "", err
		}
		dbs = append(dbs, name)
	}
	if len(dbs) != 1 {
		return "", fmt.Errorf("the backup holds %d databases, not one", len(dbs))
	}
	return dbs[0], nil
}

// chUnescapeFileName undoes escapeForFileName: %XX for each byte that is not
// a letter, digit or _.
func chUnescapeFileName(s string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			b.WriteByte(s[i])
			continue
		}
		if i+3 > len(s) {
			return "", fmt.Errorf("not a ClickHouse file name: %q", s)
		}
		v, err := strconv.ParseUint(s[i+1:i+3], 16, 8)
		if err != nil {
			return "", fmt.Errorf("not a ClickHouse file name: %q", s)
		}
		b.WriteByte(byte(v))
		i += 2
	}
	return b.String(), nil
}

// chRestore restores the archive into a new database.
func (j *backupJob) chRestore(ctx context.Context, data <-chan []byte) tunnel.BackupResult {
	r := j.b.Restore
	if r.Mode != tunnel.RestoreNew {
		return j.fail("start", errors.New("a ClickHouse restore goes into a new database for now; restore into a new one and point the application at it"))
	}
	key, err := base64.StdEncoding.DecodeString(j.b.DataKey)
	if err != nil || len(key) != 32 {
		return j.fail("start", errors.New("the grant's key is not readable"))
	}
	defer zero(key)
	path, cleanup, res := j.archive(ctx, r.Source, data)
	defer cleanup()
	if res != nil {
		return *res
	}
	a, err := j.chConn(ctx)
	if err != nil {
		return j.fail("start", err)
	}
	defer a.close()
	if taken, err := a.hasDatabase(ctx, r.NewName); err != nil {
		return j.fail("start", errors.New(chMessage(err)))
	} else if taken {
		return j.fail("start", fmt.Errorf("%s already has a database called %s", j.g.Host, r.NewName))
	}
	place, err := chPlaceOf(ctx, a)
	if err != nil {
		return j.fail("start", err)
	}
	if err := place.here(); err != nil {
		return j.fail("start", err)
	}
	file := "argus-restore-" + j.b.BackupID + ".zip"
	local := filepath.Join(place.dir, file)
	_ = os.Remove(local)
	defer os.Remove(local)
	if err := j.chUnpack(path, key, local, place.dir); err != nil {
		return j.fail("restoring", err)
	}
	from, err := chBackupDB(local)
	if err != nil {
		return j.fail("restoring", err)
	}
	if j.chSeen != nil {
		// A test restore checks the copy against the tables the backup holds.
		if names, err := chBackupTables(local); err == nil {
			*j.chSeen = names
		} else {
			j.chSeen = nil
		}
	}
	id := chOpID("restore", j.b.BackupID)
	j.progress("restoring", r.NewName, 0)
	q := "RESTORE DATABASE " + tunnel.ClickHouseIdent(from) + " AS " + tunnel.ClickHouseIdent(r.NewName) +
		" FROM " + place.dest(file) + " SETTINGS id = " + tunnel.ClickHouseString(id) + " ASYNC"
	err = a.exec(ctx, q)
	if err == nil {
		err = j.chWait(ctx, a, id, "restoring")
	}
	if err != nil {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if b, cerr := j.chConn(dctx); cerr == nil {
			_ = b.exec(dctx, "DROP DATABASE IF EXISTS "+tunnel.ClickHouseIdent(r.NewName)+" SYNC")
			b.close()
		}
		return j.fail("restoring", fmt.Errorf("RESTORE DATABASE failed: %s", chMessage(err)))
	}
	var size int64
	if fi, err := os.Stat(path); err == nil {
		size = fi.Size()
	}
	return tunnel.BackupResult{OK: true, Bytes: size}
}

// chUnpack decrypts the archive into the backup folder as a zip ClickHouse
// can read: owned like the folder, readable by its owner only.
func (j *backupJob) chUnpack(path string, key []byte, local, dir string) error {
	in, done, err := j.chReader(path, key, j.b.BackupID)
	if err != nil {
		return err
	}
	defer done()
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("ClickHouse's backup folder %s is not on this server: %w", dir, err)
	}
	out, err := os.OpenFile(local, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	// Owned like the folder, through the open file: the folder is
	// ClickHouse's account's to write, so the path itself is not trusted.
	err = fchownLike(out, info)
	if err == nil {
		j.progress("restoring", "unpacking", 0)
		_, err = io.Copy(out, &countReader{r: in, job: j})
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}
