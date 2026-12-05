package agent

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
MySQL and MariaDB backup chains: a full that records where in the binary
log it stands, and after it the binary log itself.

	full:        mysqldump --single-transaction --source-data=2 (or --master-data=2)
	incremental: FLUSH BINARY LOGS, then the closed binary log files from where
	             the backup before ended (mysqlbinlog --read-from-remote-server --raw)
	differential: the same, from where the full ended
	restore:     the full into the target, then each part's log replayed with
	             mysqlbinlog --database (--rewrite-db into another name) | mysql,
	             the last one up to a moment if asked (--stop-datetime)

The log is the server's, every database's, and is filtered to this one only
when it is replayed, so an incremental holds all of it; the archive is
encrypted like any other. Each part carries where its log starts in the
archive itself (argus-binlog.json), so a restore needs nothing from this
server's disk; what the next run builds on is kept beside the archive
(<id>.manifest), as for the other engines' chains.

The log must be row-based (binlog_format=ROW, MySQL's default, not
MariaDB's). A statement-based log replays a statement where it was run:
one that names the database outright, from another database, cannot be
filtered to it or moved to another name. A replay into another name could
change the live database instead. So the agent refuses an incremental on a
log that is not ROW, and before a replay reads the log for any statement
(DDL, in a row-based log) that names the database from another one or, into
another name, names it at all, and refuses the restore rather than drop the
statement or run it against the live database.

mysqlbinlog must be the server's own: MariaDB's cannot read MySQL 8's log
and MySQL's cannot read MariaDB's. A server that has no binary log, purged
the files the chain needs, or is not the server the chain began on (a
failover), gets a full, and the backup says why.
*/

// myBinlogFormat is an incremental's archive: a tar of binary log files.
const myBinlogFormat = "mysql-binlog"

// myBinlogMeta is the tar entry that says where a part's log starts.
const myBinlogMeta = "argus-binlog.json"

// myBinlogMagic starts every binary log file.
var myBinlogMagic = []byte("\xfebin")

// myBinlogPos is a place in a server's binary log.
type myBinlogPos struct {
	File string `json:"file"`
	Pos  int64  `json:"pos"`
	// Server is the server the log is of (server_uuid on MySQL, server_id
	// and host on MariaDB); Flavor mysql or mariadb.
	Server string `json:"server,omitempty"`
	Flavor string `json:"flavor,omitempty"`
}

// myChainInfo is what a chain backup kept: where its log ended (the next
// backup starts there) and, for a log part, where it started and its files.
type myChainInfo struct {
	Start *myBinlogPos `json:"start,omitempty"`
	End   myBinlogPos  `json:"end"`
	Files []string     `json:"files,omitempty"`
}

// myShot is what a run takes after the checks.
type myShot struct {
	kind, format, note string
	server, flavor     string
	base               myChainInfo
}

func (j *backupJob) myKeep(info myChainInfo) error {
	b, err := json.Marshal(info)
	if err != nil {
		return err
	}
	return os.WriteFile(j.manifestPath(j.b.BackupID), b, 0o600)
}

func (j *backupJob) myBase() (myChainInfo, error) {
	var info myChainInfo
	b, err := os.ReadFile(j.manifestPath(j.b.BaseID))
	if err != nil {
		return info, err
	}
	return info, json.Unmarshal(b, &info)
}

// myServerID names the server the log is of.
func myServerID(ctx context.Context, a *mysqlAdmin) (string, error) {
	q := "SELECT @@server_uuid"
	if a.mariaDB() {
		q = "SELECT CONCAT(@@server_id, '@', @@hostname)"
	}
	var id string
	err := a.db.QueryRowContext(ctx, q).Scan(&id)
	return id, err
}

// myBinlogWhy says why this server's binary log cannot make a chain, or "".
func myBinlogWhy(ctx context.Context, a *mysqlAdmin) (string, error) {
	var on int
	var format string
	if err := a.db.QueryRowContext(ctx, "SELECT @@log_bin, @@binlog_format").Scan(&on, &format); err != nil {
		return "", err
	}
	if on != 1 {
		return "the binary log is off (log_bin), so there is nothing to back up between fulls", nil
	}
	if !strings.EqualFold(format, "ROW") {
		return "the binary log is " + format + "-based; incrementals need binlog_format=ROW, since a statement cannot always be moved to the restored database", nil
	}
	tool, err := myTool(ctx, "mysqlbinlog")
	if err != nil {
		return err.Error(), nil
	}
	if myToolIsMariaDB("mysqlbinlog", tool) != a.mariaDB() {
		return "the mysqlbinlog on this server is not " + map[bool]string{true: "MariaDB", false: "MySQL"}[a.mariaDB()] + "'s, and cannot read this server's binary log", nil
	}
	return "", nil
}

// myToolIsMariaDB says whether a client tool is MariaDB's: its version says
// so, or it is mariadb-binlog under the old name (whose version is "Ver 3.5"
// and names no one).
func myToolIsMariaDB(name, version string) bool {
	if strings.Contains(strings.ToLower(version), "mariadb") {
		return true
	}
	if p, err := exec.LookPath(name); err == nil {
		if real, err := filepath.EvalSymlinks(p); err == nil && strings.Contains(filepath.Base(real), "mariadb") {
			return true
		}
	}
	return false
}

// myLogFiles lists the server's binary log files, oldest first.
func myLogFiles(ctx context.Context, a *mysqlAdmin) ([]string, error) {
	c, err := a.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	rows, err := myShow(ctx, c, "SHOW BINARY LOGS")
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r["Log_name"])
	}
	return out, nil
}

// myPlan settles what this run takes: what the grant asks for when the
// chain can go on, else a full and why.
func (j *backupJob) myPlan(ctx context.Context, a *mysqlAdmin) (myShot, error) {
	shot := myShot{kind: j.b.Kind, format: j.b.Format, flavor: tunnel.MyFlavorMySQL}
	if a.mariaDB() {
		shot.flavor = tunnel.MyFlavorMariaDB
	}
	if shot.kind == "" {
		shot.kind = tunnel.BackupKindFull
	}
	if shot.format == "" {
		shot.format = tunnel.BackupFormatLogical
	}
	if shot.format != tunnel.BackupFormatNative {
		return shot, nil
	}
	why, err := myBinlogWhy(ctx, a)
	if err != nil {
		return shot, err
	}
	if why != "" {
		// Without a usable log a full cannot say where the next one starts.
		shot.kind, shot.format = tunnel.BackupKindFull, tunnel.BackupFormatLogical
		if j.b.Kind != "" && j.b.Kind != tunnel.BackupKindFull {
			shot.note = "Not an " + j.b.Kind + ": " + why + ". This is a full backup."
		}
		return shot, nil
	}
	if shot.server, err = myServerID(ctx, a); err != nil {
		return shot, err
	}
	if shot.kind == tunnel.BackupKindFull {
		return shot, nil
	}
	full := func(why string) (myShot, error) {
		shot.kind, shot.note = tunnel.BackupKindFull, why
		return shot, nil
	}
	base, err := j.myBase()
	if err != nil {
		return full("The backup it would build on is no longer on this server, so this is a full backup")
	}
	if base.End.Server != shot.server {
		return full("This is not the server the backup it would build on was taken on (a failover?), so this is a full backup")
	}
	files, err := myLogFiles(ctx, a)
	if err != nil {
		return shot, err
	}
	if !slices.Contains(files, base.End.File) {
		return full("The server no longer has the binary log the backup before ends in (" + base.End.File + "; binlog_expire_logs_seconds?), so this is a full backup")
	}
	shot.base = base
	return shot, nil
}

// mySourceDataFlag is how this mysqldump writes its binary log position:
// --source-data from MySQL 8.0.26 (8.4 dropped the old name), --master-data
// before it and on MariaDB.
func mySourceDataFlag(tool string) string {
	if strings.Contains(strings.ToLower(tool), "mariadb") {
		return "--master-data=2"
	}
	m := regexp.MustCompile(`Ver (\d+)\.(\d+)\.(\d+)`).FindStringSubmatch(tool)
	if m == nil {
		return "--source-data=2"
	}
	v := func(i int) int { n, _ := strconv.Atoi(m[i]); return n }
	if v(1) < 8 || (v(1) == 8 && v(2) == 0 && v(3) < 26) {
		return "--master-data=2"
	}
	return "--source-data=2"
}

// myHead keeps the start of a dump, where mysqldump writes its position.
type myHead struct{ b []byte }

const myHeadMax = 256 << 10

func (h *myHead) Write(p []byte) (int, error) {
	if room := myHeadMax - len(h.b); room > 0 {
		h.b = append(h.b, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

var myPosLine = regexp.MustCompile(`(?:MASTER|SOURCE)_LOG_FILE='([^']+)',\s*(?:MASTER|SOURCE)_LOG_POS=(\d+)`)

// position is where in the binary log the dump stands.
func (h *myHead) position() (myBinlogPos, bool) {
	m := myPosLine.FindSubmatch(h.b)
	if m == nil {
		return myBinlogPos{}, false
	}
	pos, err := strconv.ParseInt(string(m[2]), 10, 64)
	return myBinlogPos{File: string(m[1]), Pos: pos}, err == nil
}

// myBinlogDump backs up the binary log from where the base ended.
func (j *backupJob) myBinlogDump(ctx context.Context, a *mysqlAdmin, shot myShot) tunnel.BackupResult {
	tool, err := myTool(ctx, "mysqlbinlog")
	if err != nil {
		return j.fail("start", err)
	}
	// Close the file being written, so every file read is whole and the
	// next backup starts at the head of a new one.
	if err := a.exec(ctx, "FLUSH BINARY LOGS"); err != nil {
		return j.fail("start", fmt.Errorf("FLUSH BINARY LOGS: %w", err))
	}
	files, err := myLogFiles(ctx, a)
	if err != nil {
		return j.fail("start", err)
	}
	from := -1
	for i, f := range files {
		if f == shot.base.End.File {
			from = i
		}
	}
	if from < 0 || from >= len(files)-1 {
		return j.fail("start", fmt.Errorf("the binary log does not run from %s to a closed file", shot.base.End.File))
	}
	take, next := files[from:len(files)-1], files[len(files)-1]
	dir, err := os.MkdirTemp("", "argus-binlog-")
	if err != nil {
		return j.fail("start", err)
	}
	defer os.RemoveAll(dir)
	defaults, done, err := j.myDefaults(a)
	if err != nil {
		return j.fail("start", err)
	}
	defer done()
	j.progress("data", fmt.Sprintf("mysqlbinlog: %d file(s) from %s", len(take), take[0]), -1)
	stderr := &tailLine{}
	args := append([]string{"--defaults-file=" + defaults, "--read-from-remote-server", "--raw", "--result-file=" + dir + string(os.PathSeparator)}, take...)
	cmd := exec.CommandContext(ctx, "mysqlbinlog", args...)
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return j.fail("data", fmt.Errorf("mysqlbinlog failed: %s", whyOr(stderr, err)))
	}
	start := shot.base.End
	meta := myChainInfo{Start: &start, Files: take,
		End: myBinlogPos{File: next, Pos: 4, Server: shot.server, Flavor: shot.flavor}}
	res := j.writeArchive(ctx, archiveSpec{
		format:      myBinlogFormat,
		compression: func() string { return tunnel.CompressionZstd },
		produce: func(ctx context.Context, w io.Writer) error {
			enc, err := zstd.NewWriter(w, zstd.WithEncoderLevel(zstd.SpeedFastest))
			if err != nil {
				return err
			}
			if err := myTarLog(enc, dir, meta); err != nil {
				_ = enc.Close()
				return err
			}
			return enc.Close()
		},
		failed: func(err error) error { return fmt.Errorf("packing the binary log failed: %w", err) },
		verify: j.myVerifyLog,
	})
	if !res.OK {
		return res
	}
	if err := j.myKeep(meta); err != nil {
		return j.fail("verifying", err)
	}
	res.ServerVersion, res.DumpVersion = a.version, tool
	res.Kind, res.Format, res.Note = shot.kind, tunnel.BackupFormatNative, shot.note
	return j.ship(ctx, res)
}

// myTarLog writes the part's metadata, then its log files, as a tar.
func myTarLog(w io.Writer, dir string, meta myChainInfo) error {
	tw := tar.NewWriter(w)
	mb, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: myBinlogMeta, Mode: 0o600, Size: int64(len(mb)), ModTime: time.Now()}); err != nil {
		return err
	}
	if _, err := tw.Write(mb); err != nil {
		return err
	}
	for _, name := range meta.Files {
		if err := myTarFile(tw, filepath.Join(dir, name), name); err != nil {
			return err
		}
	}
	return tw.Close()
}

func myTarFile(tw *tar.Writer, path, name string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("mysqlbinlog did not write %s: %w", name, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: fi.Size(), ModTime: fi.ModTime()}); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

// myVerifyLog reads a log part to its end: its metadata, then each file it
// names, each a binary log.
func (j *backupJob) myVerifyLog(_ context.Context, path string, key []byte) error {
	r, done, err := j.mySQLReader(path, key, j.b.BackupID)
	if err != nil {
		return err
	}
	defer done()
	_, err = myUntarLog(r, "")
	return err
}

// myUntarLog reads a log part, writing its files into dir ("" reads only).
func myUntarLog(r io.Reader, dir string) (myChainInfo, error) {
	var meta myChainInfo
	tr := tar.NewReader(r)
	h, err := tr.Next()
	if err != nil || h.Name != myBinlogMeta {
		return meta, errors.New("the archive is not a binary log backup")
	}
	if err := json.NewDecoder(io.LimitReader(tr, 1<<20)).Decode(&meta); err != nil || meta.Start == nil || len(meta.Files) == 0 {
		return meta, errors.New("the archive does not say where its log starts")
	}
	for _, want := range meta.Files {
		h, err := tr.Next()
		if err != nil || h.Name != want || filepath.Base(want) != want {
			return meta, fmt.Errorf("the archive is missing %s", want)
		}
		if err := myUntarFile(tr, dir, want); err != nil {
			return meta, err
		}
	}
	if _, err := tr.Next(); err != io.EOF {
		return meta, errors.New("the archive holds more than its log")
	}
	return meta, nil
}

func myUntarFile(r io.Reader, dir, name string) error {
	head := make([]byte, len(myBinlogMagic))
	if _, err := io.ReadFull(r, head); err != nil || !bytes.Equal(head, myBinlogMagic) {
		return fmt.Errorf("%s is not a binary log", name)
	}
	w := io.Discard
	if dir != "" {
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		w = f
	}
	if _, err := w.Write(head); err != nil {
		return err
	}
	_, err := io.Copy(w, r)
	return err
}

// myArchiveFormat is the format an archive's header names.
func myArchiveFormat(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h, _, err := tunnel.ReadDumpHeader(bufio.NewReader(f))
	return h.Format, err
}

// myChainPart is one part of a chain, on this disk.
type myChainPart struct {
	path, id, format string
	key              []byte
}

// myLoadChain loads the chain's parts into target: the full, then each
// part's log, the last up to the grant's moment.
func (j *backupJob) myLoadChain(ctx context.Context, a *mysqlAdmin, parts []myChainPart, target string) error {
	for i, p := range parts {
		if (i == 0) != (p.format == myDumpFormat) {
			return fmt.Errorf("backup %d of %d is not what the chain needs there", i+1, len(parts))
		}
		if i == 0 {
			if err := j.mySourceFrom(ctx, a, p.path, p.key, p.id, target); err != nil {
				return err
			}
			continue
		}
		stop := ""
		if i == len(parts)-1 {
			stop = j.stopAt()
		}
		j.progress("restoring", fmt.Sprintf("%d of %d: replaying the binary log", i+1, len(parts)), -1)
		if err := j.myReplay(ctx, a, p, target, stop); err != nil {
			return fmt.Errorf("replaying backup %d of %d: %w", i+1, len(parts), err)
		}
	}
	if j.stopAt() != "" && (len(parts) < 2 || parts[len(parts)-1].format != myBinlogFormat) {
		return errors.New("a restore to a moment ends with a log backup, and this chain does not")
	}
	return nil
}

// myReplay replays one log part into target.
func (j *backupJob) myReplay(ctx context.Context, a *mysqlAdmin, p myChainPart, target, stopAt string) error {
	dir, err := os.MkdirTemp("", "argus-binlog-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	r, done, err := j.mySQLReader(p.path, p.key, p.id)
	if err != nil {
		return err
	}
	meta, err := myUntarLog(r, dir)
	done()
	if err != nil {
		return err
	}
	src := j.b.Name
	common := []string{fmt.Sprintf("--start-position=%d", meta.Start.Pos)}
	if stopAt != "" {
		t, err := time.Parse(time.RFC3339, stopAt)
		if err != nil {
			return err
		}
		// mysqlbinlog reads the moment in this machine's time zone.
		common = append(common, "--stop-datetime="+t.Local().Format(time.DateTime))
	}
	paths := make([]string, len(meta.Files))
	for i, f := range meta.Files {
		paths[i] = filepath.Join(dir, f)
	}
	// What would be dropped, or run against the live database, refuses
	// the restore first.
	if err := myGuardLog(ctx, append(common, paths...), src, target); err != nil {
		return err
	}
	args := append([]string{}, common...)
	mariadb := meta.End.Flavor == tunnel.MyFlavorMariaDB
	if !mariadb {
		// The transactions' GTIDs are the source's, executed already;
		// kept, the server would skip every one of them.
		args = append(args, "--skip-gtids")
	}
	filter := target
	if mariadb {
		// MariaDB filters on the name before it is rewritten, MySQL after.
		filter = src
	}
	args = append(args, "--database="+filter)
	if target != src {
		args = append(args, "--rewrite-db="+src+"->"+target)
	}
	args = append(args, paths...)
	defaults, rm, err := j.myDefaults(a)
	if err != nil {
		return err
	}
	defer rm()
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	decErr, loadErr := &tailLine{}, &tailLine{}
	dec := exec.CommandContext(pctx, "mysqlbinlog", args...)
	load := exec.CommandContext(pctx, "mysql", "--defaults-file="+defaults, "--binary-mode", "--database="+target)
	pr, pw := io.Pipe()
	dec.Stdout, dec.Stderr = pw, decErr
	load.Stdin, load.Stderr = pr, loadErr
	if err := load.Start(); err != nil {
		return err
	}
	derr := dec.Run()
	_ = pw.CloseWithError(derr)
	if derr != nil {
		cancel()
	}
	lerr := load.Wait()
	_ = pr.Close()
	switch {
	case derr != nil:
		return fmt.Errorf("mysqlbinlog stopped: %s", whyOr(decErr, derr))
	case lerr != nil:
		return fmt.Errorf("mysql stopped: %s", whyOr(loadErr, lerr))
	}
	return nil
}

// myGuardLog reads the log as it would be replayed, unfiltered, for a
// statement that names src from another database (the filter would drop
// it) or, into another name, names src at all (it would run against the
// live database). Row changes are BINLOG events and are filtered and moved
// by table, so only statements are looked at.
func myGuardLog(ctx context.Context, args []string, src, target string) error {
	cmd := exec.CommandContext(ctx, "mysqlbinlog", args...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	errb := &tailLine{}
	cmd.Stderr = errb
	if err := cmd.Start(); err != nil {
		return err
	}
	bad := myGuardScan(out, src, target)
	_, _ = io.Copy(io.Discard, out)
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("mysqlbinlog stopped: %s", whyOr(errb, err))
	}
	if bad != "" {
		return fmt.Errorf("the binary log has a statement Argus cannot replay into %s safely: %s; restore to the backup before it, or to a moment before it", target, bad)
	}
	return nil
}

// myGuardScan is the first statement myGuardLog refuses, or "".
func myGuardScan(r io.Reader, src, target string) string {
	names := regexp.MustCompile("(?i)(`" + regexp.QuoteMeta(strings.ReplaceAll(src, "`", "``")) + "`|\\b" + regexp.QuoteMeta(src) + `)\s*\.\s*[` + "`" + `\w]`)
	use := regexp.MustCompile("^use `((?:[^`]|``)*)`")
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	db, inBinlog := "", false
	for sc.Scan() {
		line := sc.Text()
		switch {
		case inBinlog:
			inBinlog = !strings.HasSuffix(line, "'/*!*/;")
			continue
		case strings.HasPrefix(line, "BINLOG '"):
			inBinlog = !strings.HasSuffix(line, "'/*!*/;")
			continue
		case strings.HasPrefix(line, "#"), strings.HasPrefix(line, "/*!"), strings.HasPrefix(line, "SET "),
			strings.HasPrefix(line, "DELIMITER"), line == "", strings.HasPrefix(line, "BEGIN"),
			strings.HasPrefix(line, "COMMIT"), strings.HasPrefix(line, "ROLLBACK"), strings.HasPrefix(line, "START TRANSACTION"):
			continue
		}
		if m := use.FindStringSubmatch(line); m != nil {
			db = strings.ReplaceAll(m[1], "``", "`")
			continue
		}
		if !names.MatchString(line) {
			continue
		}
		if db != src || target != src {
			if len(line) > 200 {
				line = line[:200] + "…"
			}
			return strings.TrimSuffix(line, "/*!*/;")
		}
	}
	return ""
}

// myLoader is what a restore loads: one full, or a chain.
type myLoader struct {
	j     *backupJob
	parts []myChainPart
	bytes int64
}

// into loads it into target, which exists and is empty.
func (l *myLoader) into(ctx context.Context, a *mysqlAdmin, target string) error {
	if len(l.parts) == 1 && l.j.stopAt() == "" {
		p := l.parts[0]
		return l.j.mySourceFrom(ctx, a, p.path, p.key, p.id, target)
	}
	return l.j.myLoadChain(ctx, a, l.parts, target)
}

// myParts fetches what the grant restores, the one archive or each part of
// the chain, each checked against its hash, before anything is touched.
func (j *backupJob) myParts(ctx context.Context, data <-chan []byte) (*myLoader, func(), *tunnel.BackupResult) {
	l := &myLoader{j: j}
	var cleanups []func()
	cleanup := func() {
		for _, c := range cleanups {
			c()
		}
		for _, p := range l.parts {
			zero(p.key)
		}
	}
	type src struct{ id, sha, source, dataKey string }
	srcs := []src{{j.b.BackupID, j.b.SHA256, j.b.Restore.Source, j.b.DataKey}}
	if len(j.b.Parts) > 0 {
		srcs = srcs[:0]
		for _, p := range j.b.Parts {
			srcs = append(srcs, src{p.BackupID, p.SHA256, p.Source, p.DataKey})
		}
	}
	for _, s := range srcs {
		key, err := base64.StdEncoding.DecodeString(s.dataKey)
		if err != nil || len(key) != 32 {
			r := j.fail("start", errors.New("the grant's key is not readable"))
			return l, cleanup, &r
		}
		path, done, res := j.archivePart(ctx, s.id, s.sha, s.source, data)
		cleanups = append(cleanups, done)
		if res != nil {
			zero(key)
			return l, cleanup, res
		}
		format, err := myArchiveFormat(path)
		if err != nil {
			zero(key)
			r := j.fail("start", err)
			return l, cleanup, &r
		}
		l.parts = append(l.parts, myChainPart{path: path, id: s.id, format: format, key: key})
		if fi, err := os.Stat(path); err == nil {
			l.bytes += fi.Size()
		}
	}
	return l, cleanup, nil
}
