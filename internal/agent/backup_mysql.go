package agent

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
MySQL and MariaDB backups, through the same service, grants and archive as
Postgres's.

	dump:    mysqldump --single-transaction ─SQL─▶ this daemon ─▶ zstd ─▶ encrypt ─▶ <dir>/<db>/<id>.argusdump
	restore: archive ─hash─▶ decrypt ─▶ unzstd ─▶ mysql, into a new database or over this one

mysqldump signs in the way the agent's administrator connection does (root
over the socket, or the entry's option file), through an option file of
the agent's own made for the one run, 0600 in a 0700 directory and deleted
after: a password never goes on a command line. --single-transaction reads
InnoDB tables as of one moment without locking them; the dump is of the one
database, without CREATE DATABASE or USE, so it restores under any name.

"Verified" means the archive decrypts and decompresses to the end and the
end is mysqldump's own "-- Dump completed" line: a dump cut short has none.

A restore goes into a new database, or over this one, which is copied to
a kept name first because MySQL cannot rename a database
(backup_mysql_replace.go).
*/

// myDumpFormat is the archive's format: mysqldump's SQL, zstd-compressed.
const myDumpFormat = "mysql-sql"

// myDumpEnd is the comment mysqldump ends a complete dump with.
var myDumpEnd = []byte("-- Dump completed")

// myRun is run for a MySQL or MariaDB database.
func (j *backupJob) myRun(ctx context.Context, data <-chan []byte) tunnel.BackupResult {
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
		return j.myCatalog(ctx)
	case tunnel.BackupJobPrune:
		return j.prune()
	case tunnel.BackupJobDump:
		return j.myDump(ctx)
	case tunnel.BackupJobRestore:
		return j.myRestore(ctx, data)
	case tunnel.BackupJobDrop, tunnel.BackupJobUndo:
		return j.myKept(ctx)
	case tunnel.BackupJobCDC:
		return j.myCDC(ctx)
	case tunnel.BackupJobCluster:
		return j.cluster(ctx)
	case tunnel.BackupJobMaint:
		return j.myMaint(ctx)
	case tunnel.BackupJobMaintSurvey:
		return j.myMaintSurvey(ctx)
	}
	return j.fail("start", fmt.Errorf("MySQL has no %s job", j.b.Job))
}

// myConn signs in as the administrator, as the mysql service does.
func (j *backupJob) myConn(ctx context.Context) (*mysqlAdmin, error) {
	return adminConn(ctx, mysqlSockets, tunnel.GrantDB{Host: j.b.Host, Port: j.b.Port, ConfigPath: j.b.ConfigPath})
}

// myTool is mysqldump or mysql's version line, or why it cannot run.
func myTool(ctx context.Context, name string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("%s is not installed on this server (it comes with the MySQL or MariaDB client package)", name)
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, path, "--version").Output()
	if err != nil {
		return "", fmt.Errorf("%s --version failed: %w", name, err)
	}
	return strings.TrimSpace(string(out)), nil
}

func (j *backupJob) myCatalog(ctx context.Context) tunnel.BackupResult {
	a, err := j.myConn(ctx)
	if err != nil {
		return j.fail("catalog", err)
	}
	defer a.close()
	c := tunnel.BackupCatalog{ServerVersion: a.version, RestoreVersion: a.version, Compression: tunnel.CompressionZstd}
	// Differentials and incrementals are the binary log
	// (backup_mysql_chain.go); Physical says the server's log can make them.
	if why, err := myBinlogWhy(ctx, a); err != nil {
		c.PhysicalWhy = mysqlMessage(err)
	} else if why != "" {
		c.PhysicalWhy = why
	} else {
		c.Physical = true
	}
	c.LogWhy = c.PhysicalWhy
	if v, err := myTool(ctx, "mysqldump"); err == nil {
		c.DumpVersion = v
	} else {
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

// myOptionValue quotes a value for an option file.
func myOptionValue(v string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return `"` + r.Replace(v) + `"`
}

// myDefaults writes the option file a client run signs in with, and returns
// its path and what removes it.
func (j *backupJob) myDefaults(a *mysqlAdmin) (string, func(), error) {
	dir, err := os.MkdirTemp("", "argus-mysql-")
	if err != nil {
		return "", func() {}, err
	}
	done := func() { _ = os.RemoveAll(dir) }
	w := a.way
	var b strings.Builder
	b.WriteString("[client]\nuser=" + myOptionValue(w.user) + "\n")
	if w.pw != "" {
		b.WriteString("password=" + myOptionValue(w.pw) + "\n")
	}
	if w.socket != "" {
		b.WriteString("socket=" + myOptionValue(w.socket) + "\nprotocol=SOCKET\n")
	} else {
		b.WriteString("host=" + myOptionValue(w.host) + "\nport=" + strconv.Itoa(w.port) + "\nprotocol=TCP\n")
	}
	// Not under [client]: mysqlbinlog reads that group too, and refuses
	// an option it does not have.
	b.WriteString("[mysql]\ndefault-character-set=utf8mb4\n[mysqldump]\ndefault-character-set=utf8mb4\n")
	path := filepath.Join(dir, "client.cnf")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		done()
		return "", func() {}, err
	}
	return path, done, nil
}

// myDumpArgs are mysqldump's arguments for this server and this mysqldump.
func myDumpArgs(defaults, name, toolVersion string, serverMariaDB bool) []string {
	args := []string{"--defaults-file=" + defaults, "--single-transaction", "--quick", "--routines", "--triggers",
		"--events", "--hex-blob", "--no-tablespaces"}
	toolMariaDB := strings.Contains(strings.ToLower(toolVersion), "mariadb")
	if !toolMariaDB {
		// A restore must not try to set the server's GTID history.
		args = append(args, "--set-gtid-purged=OFF")
		if serverMariaDB {
			// MySQL 8's mysqldump asks for column statistics MariaDB lacks.
			args = append(args, "--column-statistics=0")
		}
	}
	return append(args, "--", name)
}

// tailLine keeps the last line written to it: a tool's error.
type tailLine struct{ last string }

func (t *tailLine) Write(p []byte) (int, error) {
	for _, l := range strings.Split(strings.TrimSpace(string(p)), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			t.last = l
		}
	}
	return len(p), nil
}

func (j *backupJob) myDump(ctx context.Context) tunnel.BackupResult {
	tool, err := myTool(ctx, "mysqldump")
	if err != nil {
		return j.fail("start", err)
	}
	a, err := j.myConn(ctx)
	if err != nil {
		return j.fail("start", err)
	}
	defer a.close()
	shot, err := j.myPlan(ctx, a)
	if err != nil {
		return j.fail("start", err)
	}
	if shot.kind != tunnel.BackupKindFull {
		return j.myBinlogDump(ctx, a, shot)
	}
	defaults, done, err := j.myDefaults(a)
	if err != nil {
		return j.fail("start", err)
	}
	defer done()
	args := myDumpArgs(defaults, j.b.Name, tool, a.mariaDB())
	native := shot.format == tunnel.BackupFormatNative
	if native {
		// Where in the binary log the dump stands, as a comment at its
		// head: what the first incremental starts from.
		args = append([]string{args[0], mySourceDataFlag(tool)}, args[1:]...)
	}
	head := &myHead{}
	stderr := &tailLine{}
	res := j.writeArchive(ctx, archiveSpec{
		format:      myDumpFormat,
		compression: func() string { return tunnel.CompressionZstd },
		produce: func(ctx context.Context, w io.Writer) error {
			enc, err := zstd.NewWriter(w, zstd.WithEncoderLevel(zstd.SpeedFastest))
			if err != nil {
				return err
			}
			j.progress("data", "mysqldump", -1)
			cmd := exec.CommandContext(ctx, "mysqldump", args...)
			cmd.Stdout, cmd.Stderr = io.MultiWriter(enc, head), stderr
			if err := cmd.Run(); err != nil {
				_ = enc.Close()
				return err
			}
			return enc.Close()
		},
		failed: func(err error) error {
			why := stderr.last
			if why == "" {
				why = err.Error()
			}
			return fmt.Errorf("mysqldump failed: %s", why)
		},
		verify: j.myVerify,
	})
	if !res.OK {
		return res
	}
	if native {
		pos, ok := head.position()
		if !ok {
			return j.fail("verifying", errors.New("mysqldump did not write where in the binary log it stands"))
		}
		pos.Server, pos.Flavor = shot.server, shot.flavor
		if err := j.myKeep(myChainInfo{End: pos}); err != nil {
			return j.fail("verifying", err)
		}
	}
	res.ServerVersion, res.DumpVersion = a.version, tool
	res.Kind, res.Format, res.Note = tunnel.BackupKindFull, shot.format, shot.note
	return j.ship(ctx, res)
}

// mySQLReader decrypts and decompresses the archive at path.
func (j *backupJob) mySQLReader(path string, key []byte, id string) (io.Reader, func(), error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, func() {}, err
	}
	dr, err := tunnel.NewDumpReader(f, key, id)
	if err != nil {
		_ = f.Close()
		return nil, func() {}, fmt.Errorf("the archive does not open: %w", err)
	}
	dec, err := zstd.NewReader(dr)
	if err != nil {
		_ = f.Close()
		return nil, func() {}, err
	}
	return dec, func() { dec.Close(); _ = f.Close() }, nil
}

// myVerify reads the archive to its end, which must be mysqldump's.
func (j *backupJob) myVerify(_ context.Context, path string, key []byte) error {
	r, done, err := j.mySQLReader(path, key, j.b.BackupID)
	if err != nil {
		return err
	}
	defer done()
	tail, err := lastBytes(r, 512)
	if err != nil {
		return fmt.Errorf("the file just written does not read back: %w", err)
	}
	if !bytes.Contains(tail, myDumpEnd) {
		return errors.New("the dump does not end as a complete mysqldump does; it was cut short")
	}
	return nil
}

// lastBytes reads r to the end and returns its last n bytes.
func lastBytes(r io.Reader, n int) ([]byte, error) {
	buf := make([]byte, 0, 2*n)
	chunk := make([]byte, 64<<10)
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		k, err := br.Read(chunk)
		buf = append(buf, chunk[:k]...)
		if len(buf) > n {
			buf = append(buf[:0], buf[len(buf)-n:]...)
		}
		if errors.Is(err, io.EOF) {
			return buf, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// myRestore restores the archive into a new database, or over the grant's
// (backup_mysql_replace.go).
func (j *backupJob) myRestore(ctx context.Context, data <-chan []byte) tunnel.BackupResult {
	r := j.b.Restore
	if r.Mode != tunnel.RestoreNew && r.Mode != tunnel.RestoreReplace {
		return j.fail("start", fmt.Errorf("unknown restore mode %q", r.Mode))
	}
	if _, err := myTool(ctx, "mysql"); err != nil {
		return j.fail("start", err)
	}
	load, cleanup, res := j.myParts(ctx, data)
	defer cleanup()
	if res != nil {
		return *res
	}
	a, err := j.myConn(ctx)
	if err != nil {
		return j.fail("start", err)
	}
	defer a.close()
	if r.Mode == tunnel.RestoreReplace {
		return j.myReplace(ctx, a, load)
	}
	there, err := myExists(ctx, a, r.NewName)
	if err != nil {
		return j.fail("start", err)
	}
	if there {
		return j.fail("start", fmt.Errorf("%s already has a database called %s", j.g.Host, r.NewName))
	}
	if err := a.exec(ctx, "CREATE DATABASE "+tunnel.MySQLIdent(r.NewName)); err != nil {
		return j.fail("start", fmt.Errorf("could not create %s: %w", r.NewName, err))
	}
	if err := load.into(ctx, a, r.NewName); err != nil {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		_ = a.exec(dctx, "DROP DATABASE IF EXISTS "+tunnel.MySQLIdent(r.NewName))
		if ctx.Err() != nil {
			err = errors.New("cancelled")
		}
		return j.fail("restoring", err)
	}
	return tunnel.BackupResult{OK: true, Bytes: load.bytes}
}

// mySource feeds the dump to the mysql client, into target.
func (j *backupJob) mySource(ctx context.Context, a *mysqlAdmin, path string, key []byte, target string) error {
	return j.mySourceFrom(ctx, a, path, key, j.b.BackupID, target)
}

// mySourceFrom is mySource for backup id, one part of a chain.
func (j *backupJob) mySourceFrom(ctx context.Context, a *mysqlAdmin, path string, key []byte, id, target string) error {
	in, done, err := j.mySQLReader(path, key, id)
	if err != nil {
		return err
	}
	defer done()
	defaults, rm, err := j.myDefaults(a)
	if err != nil {
		return err
	}
	defer rm()
	stderr := &tailLine{}
	j.progress("restoring", target, 0)
	cmd := exec.CommandContext(ctx, "mysql", "--defaults-file="+defaults, "--binary-mode", "--database="+target)
	if j.dumpSeen != nil {
		// A test restore lists the tables the dump has data for as it
		// goes past; only the full of a chain goes through here.
		in = io.TeeReader(in, j.dumpSeen)
	}
	cmd.Stdin, cmd.Stderr = &countReader{r: unqualifyTriggers(in), job: j}, stderr
	if err := cmd.Run(); err != nil {
		why := stderr.last
		if why == "" {
			why = err.Error()
		}
		return fmt.Errorf("mysql stopped: %s", why)
	}
	return nil
}
