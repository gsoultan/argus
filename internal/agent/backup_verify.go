package agent

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Verifying a backup: the quick check, with nothing restored.

	hash ─▶ the engine's own reader, to the end of the archive

  - Postgres, one database: pg_restore --list reads the archive's table of
    contents; the tables with data in it are counted.
  - Postgres, whole server: every file of the tar is checked against the
    size and checksum its backup_manifest records, as pg_verifybackup does,
    without unpacking it anywhere.
  - MySQL and MariaDB: the dump decompresses to mysqldump's own last line,
    and its "Dumping data for table" lines are counted; a binary log part
    untars to its metadata and files.
  - SQL Server: the .bak goes into SQL Server's backup folder and RESTORE
    VERIFYONLY reads it, checksums included, then it is removed.
  - ClickHouse: the zip is written beside the agent's backups and every file
    in it is read back against its CRC-32, then it is removed.
  - MongoDB: mongodump's archive is read to its end (mongo_archive.go):
    every collection it lists ends, and its documents match their CRC-64.

The hash is checked first, by archive, on whatever copy the control plane
sent or on this server's own; a backup that does not hash to what was
recorded is never opened.
*/

// verifyBackup runs a verify job.
func (j *backupJob) verifyBackup(ctx context.Context, data <-chan []byte) tunnel.BackupResult {
	out := &tunnel.BackupVerifyResult{Steps: []tunnel.TestStep{}, Tables: -1}
	step := func(name string, st time.Time, ok bool, detail string) {
		out.Steps = append(out.Steps, tunnel.TestStep{Name: name, OK: ok, Detail: detail, MS: time.Since(st).Milliseconds()})
	}
	done := func(res tunnel.BackupResult) tunnel.BackupResult {
		res.Verify = out
		return res
	}
	key, err := base64.StdEncoding.DecodeString(j.b.DataKey)
	if err != nil || len(key) != 32 {
		return done(j.fail("start", errors.New("the grant's key is not readable")))
	}
	defer zero(key)

	st := time.Now()
	path, cleanup, bad := j.archive(ctx, j.b.Verify.Source, data)
	defer cleanup()
	if bad != nil {
		step("Hash", st, false, bad.Error)
		return done(*bad)
	}
	where := "this server's copy"
	if j.b.Verify.Source == "stream" {
		where = "the copy the control plane sent"
	}
	step("Hash", st, true, "SHA-256 of "+where+" matches what was recorded when it was taken")

	st = time.Now()
	j.progress("reading", "", -1)
	tool, tables, detail, err := j.readArchive(ctx, path, key)
	out.Tool, out.Tables = tool, tables
	if err != nil {
		if ctx.Err() != nil {
			err = errors.New("cancelled")
		}
		step("Readable", st, false, err.Error())
		return done(j.fail("reading", err))
	}
	step("Readable", st, true, detail)
	var n int64
	if fi, err := os.Stat(path); err == nil {
		n = fi.Size()
	}
	return done(tunnel.BackupResult{OK: true, Bytes: n})
}

// readArchive reads the archive at path to its end with the engine's own
// reader. It returns what read it, how many tables it has data for (-1 when
// the archive does not say), and a line for the report.
func (j *backupJob) readArchive(ctx context.Context, path string, key []byte) (string, int, string, error) {
	switch j.b.Engine {
	case tunnel.EngineMySQL:
		return j.myReadArchive(ctx, path, key)
	case tunnel.EngineMSSQL:
		return j.msReadArchive(ctx, path, key)
	case tunnel.EngineClickHouse:
		return j.chReadArchive(ctx, path, key)
	case tunnel.EngineMongoDB:
		return j.moReadArchive(ctx, path, key)
	}
	if hdr, err := archiveHeader(path); err == nil && hdr.Format == physicalFormat {
		files, err := j.checkManifest(ctx, path, key)
		if err != nil {
			return "backup_manifest", -1, "", err
		}
		return "backup_manifest", -1, fmt.Sprintf("all %d files of the server match the size and checksum in its backup_manifest", files), nil
	}
	tables, err := j.tocTables(ctx, path, key)
	if err != nil {
		return "pg_restore --list", -1, "", err
	}
	return "pg_restore --list", len(tables), fmt.Sprintf("pg_restore reads the table of contents: %d tables with data", len(tables)), nil
}

// archiveHeader reads the .argusdump header at path.
func archiveHeader(path string) (tunnel.DumpHeader, error) {
	f, err := os.Open(path)
	if err != nil {
		return tunnel.DumpHeader{}, err
	}
	defer f.Close()
	hdr, _, err := tunnel.ReadDumpHeader(bufio.NewReader(f))
	return hdr, err
}

/* ── Postgres, whole server ─────────────────────────────────────────────── */

// pgManifest is the part of a backup_manifest the check reads.
type pgManifest struct {
	Version int `json:"PostgreSQL-Backup-Manifest-Version"`
	Files   []struct {
		Path      string `json:"Path"`
		Size      int64  `json:"Size"`
		Algorithm string `json:"Checksum-Algorithm"`
		Checksum  string `json:"Checksum"`
	} `json:"Files"`
}

// fileSum is what the tar held for one file.
type fileSum struct {
	size int64
	sums map[string]string
}

// checkManifest walks the physical archive's tar, works out each file's
// size and checksums, and compares them with the backup_manifest in it.
func (j *backupJob) checkManifest(ctx context.Context, path string, key []byte) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	dr, err := tunnel.NewDumpReader(f, key, j.b.BackupID)
	if err != nil {
		return 0, fmt.Errorf("the backup does not open: %w", err)
	}
	zr, err := zstd.NewReader(dr, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return 0, err
	}
	defer zr.Close()
	tr := tar.NewReader(&countReader{r: zr, job: j})
	seen := map[string]fileSum{}
	var manifest []byte
	for {
		if ctx.Err() != nil {
			return 0, errors.New("cancelled")
		}
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, fmt.Errorf("the tar inside the backup does not read: %w", err)
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		name := strings.TrimPrefix(h.Name, "./")
		if name == "backup_manifest" {
			if manifest, err = io.ReadAll(io.LimitReader(tr, 4<<30)); err != nil {
				return 0, fmt.Errorf("the backup_manifest does not read: %w", err)
			}
			continue
		}
		c := crc32.New(crc32.MakeTable(crc32.Castagnoli))
		s2 := sha256.New()
		s5 := sha512.New()
		s224, s384 := sha256.New224(), sha512.New384()
		n, err := io.Copy(io.MultiWriter(c, s2, s5, s224, s384), tr)
		if err != nil {
			return 0, fmt.Errorf("%s does not read: %w", name, err)
		}
		hx := func(h hash.Hash) string { return hex.EncodeToString(h.Sum(nil)) }
		seen[name] = fileSum{size: n, sums: map[string]string{"CRC32C": crc32cHex(c.Sum32()), "SHA224": hx(s224), "SHA256": hx(s2),
			"SHA384": hx(s384), "SHA512": hx(s5)}}
	}
	if manifest == nil {
		return 0, errors.New("the backup has no backup_manifest, so its files cannot be checked")
	}
	return compareManifest(manifest, seen)
}

// crc32cHex is a CRC-32C as a backup_manifest writes it: Postgres copies
// the uint32 out in the machine's byte order, little-endian on every
// platform it builds backups on, where Go's Sum is big-endian.
func crc32cHex(v uint32) string {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], v)
	return hex.EncodeToString(b[:])
}

// compareManifest checks every file the manifest lists against what the
// tar held: there, the same size, the same checksum. It also checks the
// manifest's own checksum.
func compareManifest(manifest []byte, seen map[string]fileSum) (int, error) {
	if err := manifestSelfCheck(manifest); err != nil {
		return 0, err
	}
	var m pgManifest
	if err := json.Unmarshal(manifest, &m); err != nil {
		return 0, fmt.Errorf("the backup_manifest is not JSON: %w", err)
	}
	var bad []string
	for _, f := range m.Files {
		got, ok := seen[f.Path]
		switch {
		case !ok:
			bad = append(bad, f.Path+" is missing")
		case got.size != f.Size:
			bad = append(bad, fmt.Sprintf("%s is %d bytes, the manifest says %d", f.Path, got.size, f.Size))
		case f.Algorithm == "" || f.Algorithm == "NONE":
		default:
			sum, known := got.sums[f.Algorithm]
			if !known {
				bad = append(bad, f.Path+" has a checksum of a kind Argus does not know: "+f.Algorithm)
			} else if !strings.EqualFold(sum, f.Checksum) {
				bad = append(bad, f.Path+" does not match its "+f.Algorithm+" checksum")
			}
		}
	}
	if len(bad) > 0 {
		return 0, fmt.Errorf("%d of %d files do not match the backup_manifest: %s", len(bad), len(m.Files), firstOf(bad))
	}
	return len(m.Files), nil
}

// manifestSelfCheck checks the manifest's last line, its SHA-256 of
// everything before that line.
func manifestSelfCheck(manifest []byte) error {
	body := bytes.TrimRight(manifest, "\n")
	i := bytes.LastIndex(body, []byte("\n"))
	if i < 0 {
		return errors.New("the backup_manifest is cut short")
	}
	last := string(body[i+1:])
	const pre = `"Manifest-Checksum": "`
	k := strings.Index(last, pre)
	if k < 0 {
		return errors.New("the backup_manifest has no checksum of its own")
	}
	want := strings.TrimSuffix(strings.TrimSpace(last[k+len(pre):]), "}")
	want = strings.TrimSuffix(strings.TrimSpace(want), `"`)
	got := sha256.Sum256(body[:i+1])
	if !strings.EqualFold(hex.EncodeToString(got[:]), want) {
		return errors.New("the backup_manifest does not match its own checksum")
	}
	return nil
}

func firstOf(s []string) string {
	if len(s) <= 3 {
		return strings.Join(s, "; ")
	}
	return strings.Join(s[:3], "; ") + fmt.Sprintf("; and %d more", len(s)-3)
}

/* ── MySQL and MariaDB ──────────────────────────────────────────────────── */

// myReadArchive reads a mysqldump archive to its end, or a binary log
// part to its last file.
func (j *backupJob) myReadArchive(ctx context.Context, path string, key []byte) (string, int, string, error) {
	format, err := myArchiveFormat(path)
	if err != nil {
		return "", -1, "", err
	}
	if format == myBinlogFormat {
		if err := j.myVerifyLog(ctx, path, key); err != nil {
			return "tar", -1, "", err
		}
		return "tar", -1, "the binary log files and their positions read back to the end", nil
	}
	r, done, err := j.mySQLReader(path, key, j.b.BackupID)
	if err != nil {
		return "mysqldump", -1, "", err
	}
	defer done()
	scan := &dumpTables{}
	tail, err := lastBytes(io.TeeReader(&countReader{r: r, job: j}, scan), 512)
	if err != nil {
		return "mysqldump", -1, "", fmt.Errorf("the dump does not decompress to its end: %w", err)
	}
	if !bytes.Contains(tail, myDumpEnd) {
		return "mysqldump", -1, "", errors.New("the dump does not end as a complete mysqldump does; it was cut short")
	}
	return "mysqldump", len(scan.names()), fmt.Sprintf("decompresses to mysqldump's last line; %d tables with data", len(scan.names())), nil
}

// dumpTables collects the tables a mysqldump has data for, from its
//
//	-- Dumping data for table `orders`
//
// comments, as the dump goes past.
type dumpTables struct {
	partial []byte
	list    []string
}

var dumpDataLine = []byte("-- Dumping data for table `")

func (d *dumpTables) Write(p []byte) (int, error) {
	buf := append(d.partial, p...)
	for {
		i := bytes.IndexByte(buf, '\n')
		if i < 0 {
			break
		}
		d.line(buf[:i])
		buf = buf[i+1:]
	}
	// A line longer than this is a row, not a comment.
	if len(buf) > 4096 {
		buf = buf[:0]
	}
	d.partial = append(d.partial[:0], buf...)
	return len(p), nil
}

func (d *dumpTables) line(l []byte) {
	rest, ok := bytes.CutPrefix(l, dumpDataLine)
	if !ok || !bytes.HasSuffix(rest, []byte("`")) {
		return
	}
	d.list = append(d.list, strings.ReplaceAll(string(rest[:len(rest)-1]), "``", "`"))
}

func (d *dumpTables) names() []string { return d.list }

/* ── SQL Server ─────────────────────────────────────────────────────────── */

// msReadArchive puts the .bak in SQL Server's backup folder and has SQL
// Server read it: RESTORE VERIFYONLY checks the page checksums the backup
// was taken with, and HEADERONLY says what it is.
func (j *backupJob) msReadArchive(ctx context.Context, path string, key []byte) (string, int, string, error) {
	const tool = "RESTORE VERIFYONLY"
	a, err := j.msConn(ctx)
	if err != nil {
		return tool, -1, "", err
	}
	defer a.close()
	stg, err := msStagingOf(ctx, a)
	if err != nil {
		return tool, -1, "", err
	}
	srvBak, locBak := stg.file("argus-verify-" + filepath.Base(j.b.BackupID) + ".bak")
	defer os.Remove(locBak)
	if err := j.msUnpack(path, locBak, key, stg.local); err != nil {
		return tool, -1, "", fmt.Errorf("could not put the backup where SQL Server reads it: %w", err)
	}
	typ, err := msBackupType(ctx, a, srvBak)
	if err != nil {
		return tool, -1, "", fmt.Errorf("SQL Server cannot read the backup's header: %w", err)
	}
	j.progress("reading", "RESTORE VERIFYONLY", -1)
	if err := j.msExec(ctx, a, "reading", "RESTORE VERIFYONLY FROM DISK = "+tunnel.MSSQLString(srvBak)+" WITH CHECKSUM"); err != nil {
		return tool, -1, "", fmt.Errorf("RESTORE VERIFYONLY failed: %s", err)
	}
	what := map[int]string{1: "full", 2: "log", 5: "differential"}[typ]
	if what == "" {
		what = fmt.Sprintf("type %d", typ)
	}
	return tool, -1, "SQL Server reads the " + what + " backup to the end and every page checksum matches", nil
}

/* ── ClickHouse ─────────────────────────────────────────────────────────── */

// chReadArchive decrypts the zip next to the agent's backups and reads
// every file in it, which checks each against its CRC-32.
func (j *backupJob) chReadArchive(ctx context.Context, path string, key []byte) (string, int, string, error) {
	const tool = "zip CRC-32"
	in, done, err := j.chReader(path, key, j.b.BackupID)
	if err != nil {
		return tool, -1, "", err
	}
	defer done()
	tmp, err := os.CreateTemp(filepath.Dir(path), "verify-*.zip")
	if err != nil {
		return tool, -1, "", err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if _, err := io.Copy(tmp, &countReader{r: in, job: j}); err != nil {
		return tool, -1, "", fmt.Errorf("the backup does not decompress to its end: %w", err)
	}
	z, err := zip.OpenReader(tmp.Name())
	if err != nil {
		return tool, -1, "", fmt.Errorf("the backup is not a readable zip: %w", err)
	}
	defer z.Close()
	tables := 0
	for _, f := range z.File {
		if ctx.Err() != nil {
			return tool, -1, "", errors.New("cancelled")
		}
		if isCHTableMetadata(f.Name) {
			tables++
		}
		r, err := f.Open()
		if err != nil {
			return tool, -1, "", fmt.Errorf("%s in the backup does not open: %w", f.Name, err)
		}
		_, err = io.Copy(io.Discard, r)
		_ = r.Close()
		if err != nil {
			return tool, -1, "", fmt.Errorf("%s in the backup does not read back: %w", f.Name, err)
		}
	}
	return tool, tables, fmt.Sprintf("all %d files in the backup read back and match their CRC-32; %d tables", len(z.File), tables), nil
}

// isCHTableMetadata says whether a zip entry is a table's metadata:
// metadata/<database>/<table>.sql.
func isCHTableMetadata(name string) bool {
	rest, ok := strings.CutPrefix(name, "metadata/")
	if !ok || !strings.HasSuffix(rest, ".sql") {
		return false
	}
	return strings.Count(rest, "/") == 1
}

/* ── MongoDB ────────────────────────────────────────────────────────────── */

// moReadArchive reads mongodump's archive to its end, each collection's
// documents against the CRC-64 mongodump wrote after them.
func (j *backupJob) moReadArchive(_ context.Context, path string, key []byte) (string, int, string, error) {
	const tool = "mongodump archive CRC-64"
	in, done, err := j.moReader(path, key)
	if err != nil {
		return tool, -1, "", err
	}
	defer done()
	a, err := readMoArchive(&countReader{r: in, job: j})
	if err != nil {
		return tool, -1, "", err
	}
	detail := fmt.Sprintf("every collection reads to its end and matches its CRC-64: %d collections, %d documents",
		len(a.Collections), a.docs())
	if len(a.Views) > 0 {
		detail += fmt.Sprintf(", and %d views", len(a.Views))
	}
	return tool, len(a.Collections), detail, nil
}
