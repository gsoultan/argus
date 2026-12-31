package agent

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/klauspost/compress/zstd"
)

/*
Whole-server (physical) backups, and the differentials and incrementals
that build on them. Postgres 17 or later.

	dump:    pg_basebackup ─tar─▶ this daemon ─▶ zstd ─▶ encrypt ─▶ <dir>/<db>/<id>.argusdump
	                                 └── backup_manifest kept as <dir>/<db>/<id>.manifest

The manifest is what the next incremental or differential builds on
(pg_basebackup --incremental). When it is gone, or WAL summaries are off,
or Postgres refuses the incremental, the run becomes a full and says why:
a scheduled run never fails just because its base is gone.

	restore: each part ─hash─▶ decrypt ─▶ unzstd ─▶ helper unpacks it
	         ─▶ pg_combinebackup ─▶ the copy starts on a socket of its own
	         ─▶ pg_dump of the one database ─▶ pg_restore, as for any backup
	         ─▶ the copy stopped and removed

Compression is ours (zstd at its fastest level), not pg_basebackup's, so it
does not depend on how the server's tools were built, and the manifest can
be read out of the stream on its way past.
*/

// physicalFormat is the archive header's format for a physical backup.
const physicalFormat = "basebackup-tar"

// physicalRoomFactor is how much room a restore wants under the postgres
// account's home, per byte of compressed backup: the parts unpacked, and
// the copy they are combined into.
const physicalRoomFactor = 8

func (j *backupJob) manifestPath(id string) string {
	return strings.TrimSuffix(j.localPath(id), backupExt) + ".manifest"
}

// physicalInfo asks the helper what the server can do.
func (j *backupJob) physicalInfo(ctx context.Context) (physicalInfo, error) {
	var out, errb bytes.Buffer
	if err := j.cfg.Tool(ctx, PGBackupRequest{Op: "physical-info", Socket: j.socket(), Port: j.b.Port, User: j.b.AdminUser},
		nil, &out, &errb); err != nil {
		return physicalInfo{}, fmt.Errorf("%s", strings.TrimSpace(lastLine(errb.String())+" "+err.Error()))
	}
	var info physicalInfo
	if err := json.Unmarshal(out.Bytes(), &info); err != nil {
		return info, errors.New("the helper's answer could not be read")
	}
	return info, nil
}

// physicalDump takes the physical backup the grant asks for, or the
// nearest one this server can take, and says why when it is not the same.
func (j *backupJob) physicalDump(ctx context.Context) tunnel.BackupResult {
	j.progress("starting", "", 0)
	info, err := j.physicalInfo(ctx)
	if err != nil {
		return j.logicalDump(ctx, "A whole-server backup could not be started ("+err.Error()+"), so this is a backup of the one database")
	}
	if why := info.Why(); why != "" {
		return j.logicalDump(ctx, "A whole-server backup "+why+", so this is a backup of the one database")
	}
	summariesOn := false
	if j.b.Summaries && !info.SummarizeWAL {
		j.progress("starting", "turning WAL summaries on", -1)
		var errb bytes.Buffer
		if err := j.cfg.Tool(ctx, PGBackupRequest{Op: "physical-summaries", Socket: j.socket(), Port: j.b.Port, User: j.b.AdminUser},
			nil, io.Discard, &errb); err == nil {
			info.SummarizeWAL, summariesOn = true, true
		}
	}
	kind, note := j.b.Kind, ""
	if kind == "" {
		kind = tunnel.BackupKindFull
	}
	var base []byte
	if kind != tunnel.BackupKindFull {
		var err error
		switch base, err = os.ReadFile(j.manifestPath(j.b.BaseID)); {
		case err != nil:
			kind, note = tunnel.BackupKindFull, "The backup this one would build on is no longer on this server, so this is a full backup"
		case !info.SummarizeWAL:
			kind, note = tunnel.BackupKindFull, "WAL summaries are off on this server, which changes need, so this is a full backup"
		}
	}
	res := j.baseBackup(ctx, kind, base)
	if !res.OK && kind != tunnel.BackupKindFull && ctx.Err() == nil && res.Stage != "start" {
		why := res.Error
		j.log.Info("backup: an incremental could not build on its base; taking a full", "database", j.b.Name, "error", why)
		kind, note = tunnel.BackupKindFull, "Postgres could not build on the last backup ("+lastLine(why)+"), so this is a full backup"
		res = j.baseBackup(ctx, kind, nil)
	}
	if !res.OK {
		return res
	}
	res.Kind, res.Format, res.Note, res.SummariesOn = kind, tunnel.BackupFormatPhysical, note, summariesOn
	return j.ship(ctx, res)
}

// baseBackup writes one pg_basebackup into the archive, and keeps its
// manifest beside it.
func (j *backupJob) baseBackup(ctx context.Context, kind string, base []byte) tunnel.BackupResult {
	var manifest []byte
	lines := &baseBackupLines{job: j, kind: kind}
	res := j.writeArchive(ctx, archiveSpec{
		format:      physicalFormat,
		compression: func() string { return tunnel.CompressionZstd },
		produce: func(ctx context.Context, w io.Writer) error {
			enc, err := zstd.NewWriter(w, zstd.WithEncoderLevel(zstd.SpeedFastest))
			if err != nil {
				return err
			}
			pr, pw := io.Pipe()
			found := make(chan []byte, 1)
			go func() {
				m := manifestFromTar(pr)
				_, _ = io.Copy(io.Discard, pr)
				found <- m
			}()
			req := PGBackupRequest{Op: "physical-dump", Socket: j.socket(), Port: j.b.Port, User: j.b.AdminUser,
				Incremental: kind != tunnel.BackupKindFull}
			var stdin io.Reader
			if req.Incremental {
				stdin = bytes.NewReader(base)
			}
			err = j.cfg.Tool(ctx, req, stdin, io.MultiWriter(enc, pw), lines)
			_ = pw.CloseWithError(err)
			manifest = <-found
			if cerr := enc.Close(); err == nil {
				err = cerr
			}
			if err == nil && len(manifest) == 0 {
				err = errors.New("pg_basebackup wrote no backup_manifest")
			}
			return err
		},
		failed: func(err error) error {
			why := strings.TrimSpace(lines.last)
			if why == "" {
				why = err.Error()
			}
			return fmt.Errorf("pg_basebackup failed: %s", why)
		},
		verify: j.verifyPhysical,
	})
	if !res.OK {
		return res
	}
	if err := os.WriteFile(j.manifestPath(j.b.BackupID), manifest, 0o600); err != nil {
		_ = os.Remove(res.LocalPath)
		return j.fail("finishing", fmt.Errorf("could not keep the backup's manifest: %w", err))
	}
	return res
}

// manifestFromTar reads a pg_basebackup tar for its backup_manifest.
func manifestFromTar(r io.Reader) []byte {
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err != nil {
			return nil
		}
		if h.Name == "backup_manifest" && h.Typeflag == tar.TypeReg {
			b, err := io.ReadAll(io.LimitReader(tr, 4<<30))
			if err != nil {
				return nil
			}
			return b
		}
	}
}

// verifyPhysical reads the whole archive back: every frame decrypts, the
// zstd stream ends cleanly, the tar walks to its end, and the manifest is in it.
func (j *backupJob) verifyPhysical(ctx context.Context, path string, key []byte) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	dr, err := tunnel.NewDumpReader(f, key, j.b.BackupID)
	if err != nil {
		return fmt.Errorf("the file just written does not open: %w", err)
	}
	zr, err := zstd.NewReader(dr, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return err
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	manifest := false
	for {
		if ctx.Err() != nil {
			return errors.New("cancelled")
		}
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("the backup does not read back: %w", err)
		}
		if h.Name == "backup_manifest" {
			manifest = true
		}
		if _, err := io.Copy(io.Discard, tr); err != nil {
			return fmt.Errorf("the backup does not read back: %w", err)
		}
	}
	if !manifest {
		return errors.New("the backup read back has no manifest")
	}
	return nil
}

// baseBackupLines is pg_basebackup's stderr: --progress lines end in a
// carriage return, the rest in a newline.
type baseBackupLines struct {
	job  *backupJob
	kind string
	buf  bytes.Buffer
	last string
}

var baseBackupPercent = regexp.MustCompile(`(\d+)/(\d+) kB \((\d+)%\)`)

func (p *baseBackupLines) Write(b []byte) (int, error) {
	p.buf.Write(b)
	for {
		i := bytes.IndexAny(p.buf.Bytes(), "\r\n")
		if i < 0 {
			break
		}
		line := strings.TrimSpace(string(p.buf.Next(i + 1)))
		if line == "" {
			continue
		}
		if m := baseBackupPercent.FindStringSubmatch(line); m != nil {
			done, _ := strconv.ParseInt(m[1], 10, 64)
			total, _ := strconv.ParseInt(m[2], 10, 64)
			what := "copying the server"
			if p.kind != tunnel.BackupKindFull {
				what = "copying what changed"
			}
			p.job.progress("data", fmt.Sprintf("%s · %s%% of %s", what, m[3], humanBytes(total<<10)), -1)
			_ = done
			continue
		}
		if strings.HasPrefix(line, "argus: ") {
			p.job.log.Warn("backup: "+strings.TrimPrefix(line, "argus: "), "database", p.job.b.Name)
			continue
		}
		p.last = strings.TrimPrefix(line, "pg_basebackup: ")
		switch {
		case strings.Contains(line, "checkpoint"):
			p.job.progress("starting", "waiting for a checkpoint", -1)
		case strings.Contains(line, "write-ahead log"):
			p.job.progress("finishing", "fetching the WAL the backup needs", -1)
		}
	}
	return len(b), nil
}

// restoreSource is what a restore or test feeds pg_restore: the archive's
// plain bytes, and what to do once they are read.
type restoreSource struct {
	r io.Reader
	// wait is the producer's end: nil when it finished cleanly.
	wait    func() error
	cleanup func()
	// tables is what a test expects, when the source knows it up front.
	tables []string
}

// logicalSource opens a pg_dump archive.
func (j *backupJob) logicalSource(ctx context.Context, source string, data <-chan []byte) (*restoreSource, *tunnel.BackupResult) {
	key, err := base64.StdEncoding.DecodeString(j.b.DataKey)
	if err != nil || len(key) != 32 {
		r := j.fail("start", errors.New("the grant's key is not readable"))
		return nil, &r
	}
	path, cleanup, bad := j.archivePart(ctx, j.b.BackupID, j.b.SHA256, source, data)
	if bad != nil {
		zero(key)
		cleanup()
		return nil, bad
	}
	// Before anything is created or renamed: a dump made by a newer
	// pg_dump, elsewhere, may be one this server's pg_restore cannot read.
	if j.b.Restore != nil {
		if err := j.verify(ctx, path, key); err != nil {
			zero(key)
			cleanup()
			r := j.fail("verifying", err)
			return nil, &r
		}
	}
	f, err := os.Open(path)
	if err != nil {
		zero(key)
		cleanup()
		r := j.fail("restoring", err)
		return nil, &r
	}
	dr, err := tunnel.NewDumpReader(f, key, j.b.BackupID)
	zero(key)
	if err != nil {
		f.Close()
		cleanup()
		r := j.fail("restoring", err)
		return nil, &r
	}
	return &restoreSource{r: dr, wait: func() error { return nil }, cleanup: func() { f.Close(); cleanup() }}, nil
}

// physicalWorkName is the restore's work directory, one per backup: a
// copy left by a run that died is found and replaced by the next one.
func (j *backupJob) physicalWorkName() string {
	return "r-" + strings.ToLower(filepath.Base(j.b.BackupID))
}

// physicalSource rebuilds the server as of the chain's last backup beside
// the live one, and dumps the one database out of it.
func (j *backupJob) physicalSource(ctx context.Context, data <-chan []byte) (*restoreSource, *tunnel.BackupResult) {
	work := j.physicalWorkName()
	drop := func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), backupDropTimeout)
		defer cancel()
		var errb bytes.Buffer
		if err := j.cfg.Tool(dctx, PGBackupRequest{Op: "physical-drop", Socket: j.socket(), Port: j.b.Port, User: j.b.AdminUser,
			Work: work}, nil, io.Discard, &errb); err != nil {
			j.log.Warn("backup: could not remove a restore copy", "work", work, "error", lastLine(errb.String()))
		}
	}
	fail := func(stage string, err error) (*restoreSource, *tunnel.BackupResult) {
		drop()
		r := j.fail(stage, err)
		return nil, &r
	}
	info, err := j.physicalInfo(ctx)
	if err != nil {
		return fail("start", err)
	}
	var need int64
	for _, p := range j.b.Parts {
		if fi, err := os.Stat(j.localPath(p.BackupID)); err == nil {
			need += fi.Size()
		}
	}
	need *= physicalRoomFactor
	if info.HomeFree > 0 && need > 0 && info.HomeFree < need {
		return fail("room", fmt.Errorf("not enough room to put the backups together: about %s needed, %s free under %s",
			humanBytes(need), humanBytes(info.HomeFree), info.Home))
	}
	for i, p := range j.b.Parts {
		j.progress("unpacking", fmt.Sprintf("backup %d of %d", i+1, len(j.b.Parts)), -1)
		if err := j.unpackPart(ctx, work, i, p, data); err != nil {
			return fail("unpacking", err)
		}
	}
	what := "starting the restored server"
	if len(j.b.Parts) > 1 {
		what = fmt.Sprintf("putting %d backups together, then starting the restored server", len(j.b.Parts))
	}
	j.progress("combining", what, -1)
	var out, errb bytes.Buffer
	if err := j.cfg.Tool(ctx, PGBackupRequest{Op: "physical-build", Socket: j.socket(), Port: j.b.Port, User: j.b.AdminUser,
		Work: work}, nil, &out, &errb); err != nil {
		return fail("combining", fmt.Errorf("%s", strings.TrimSpace(lastLine(errb.String())+" "+err.Error())))
	}
	var c physicalCopy
	if err := json.Unmarshal(out.Bytes(), &c); err != nil || c.Socket == "" {
		return fail("combining", errors.New("the helper's answer could not be read"))
	}
	// pg_dump of the one database, uncompressed: it goes straight into
	// pg_restore and never touches a disk.
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	dumpLines := &progressLines{job: j}
	go func() {
		err := j.cfg.Tool(ctx, PGBackupRequest{Op: "dump", Socket: c.Socket, Port: c.Port, User: j.b.AdminUser,
			Database: j.b.Name, Method: "none"}, nil, pw, dumpLines)
		if err != nil {
			why := strings.TrimSpace(dumpLines.last)
			if why == "" {
				why = err.Error()
			}
			err = fmt.Errorf("copying %s out of the restored server failed: %s", j.b.Name, why)
		}
		// The answer first, so whoever sees the pipe end can read why.
		done <- err
		_ = pw.CloseWithError(err)
	}()
	wait := func() error {
		// A dump that failed first is the cause; one that fails because
		// the restore stopped reading is not.
		select {
		case err := <-done:
			return err
		default:
		}
		_ = pr.Close()
		<-done
		return nil
	}
	return &restoreSource{r: pr, wait: wait, cleanup: func() { _ = pr.Close(); drop() }}, nil
}

// backupDropTimeout bounds removing a restore copy.
const backupDropTimeout = 3 * time.Minute

// unpackPart checks one part's hash and unpacks it on the server.
func (j *backupJob) unpackPart(ctx context.Context, work string, i int, p tunnel.GrantPart, data <-chan []byte) error {
	key, err := base64.StdEncoding.DecodeString(p.DataKey)
	if err != nil || len(key) != 32 {
		return errors.New("the grant's key for a backup of the chain is not readable")
	}
	defer zero(key)
	path, cleanup, bad := j.archivePart(ctx, p.BackupID, p.SHA256, p.Source, data)
	defer cleanup()
	if bad != nil {
		return errors.New(bad.Error)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	dr, err := tunnel.NewDumpReader(f, key, p.BackupID)
	if err != nil {
		return fmt.Errorf("backup %d of the chain does not open: %w", i+1, err)
	}
	zr, err := zstd.NewReader(dr)
	if err != nil {
		return err
	}
	defer zr.Close()
	var errb bytes.Buffer
	if err := j.cfg.Tool(ctx, PGBackupRequest{Op: "physical-unpack", Socket: j.socket(), Port: j.b.Port, User: j.b.AdminUser,
		Work: work, Part: i}, &countReader{r: zr, job: j}, io.Discard, &errb); err != nil {
		if ctx.Err() != nil {
			return errors.New("cancelled")
		}
		return fmt.Errorf("unpacking backup %d of the chain: %s", i+1, strings.TrimSpace(lastLine(errb.String())+" "+err.Error()))
	}
	return nil
}

// restoreSourceFor picks the source a restore or test reads.
func (j *backupJob) restoreSourceFor(ctx context.Context, source string, data <-chan []byte) (*restoreSource, *tunnel.BackupResult) {
	if j.b.Physical() {
		return j.physicalSource(ctx, data)
	}
	return j.logicalSource(ctx, source, data)
}
