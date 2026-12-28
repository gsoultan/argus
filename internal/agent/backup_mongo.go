package agent

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
MongoDB backups, through the same service, grants and archive as the other
engines'.

	dump:    mongodump --archive ─▶ this daemon ─▶ zstd ─▶ encrypt ─▶ <dir>/<db>/<id>.argusdump
	restore: archive ─hash─▶ decrypt ─▶ unzstd ─▶ mongorestore --archive --nsFrom db.* --nsTo new.*

mongodump and mongorestore (MongoDB's Database Tools) sign in as the
administrator in the entry's admin file, through a config file of the
agent's own made for the one run, 0600 in a 0700 directory and deleted
after: a password never goes on a command line. The dump is of the one
database, with its collections' options and indexes, views and time series
collections; its users and roles stay out, as they belong to the server.

mongodump reads each collection as it goes, not the whole database as of
one moment: a backup of a database that is written to while it runs holds
each collection as it was when its turn came.

"Verified" means the archive decrypts and decompresses to the end and reads
as mongodump's own archive does (mongo_archive.go): every collection it
lists ends with its end marker and the CRC-64 of its documents.

A restore goes into a new database, on the replica set's primary. Replacing
the live one in place would mean dropping it first, which is refused for
now.
*/

// moDumpFormat is the archive's format: mongodump's archive, zstd-compressed.
const moDumpFormat = "mongodump-archive"

// moRun is run for a MongoDB database.
func (j *backupJob) moRun(ctx context.Context, data <-chan []byte) tunnel.BackupResult {
	switch j.b.Job {
	case tunnel.BackupJobTest:
		return j.engineTestRestore(ctx, data)
	case tunnel.BackupJobDropTest:
		return j.engineDropTest(ctx)
	case tunnel.BackupJobVerify:
		return j.verifyBackup(ctx, data)
	case tunnel.BackupJobIntegrity:
		return j.integrity(ctx)
	case tunnel.BackupJobCatalog:
		return j.moCatalog(ctx)
	case tunnel.BackupJobPrune:
		return j.prune()
	case tunnel.BackupJobDump:
		return j.moDump(ctx)
	case tunnel.BackupJobRestore:
		return j.moRestore(ctx, data)
	case tunnel.BackupJobMaint:
		return j.moMaint(ctx)
	case tunnel.BackupJobMaintSurvey:
		return j.moMaintSurvey(ctx)
	case tunnel.BackupJobCDC:
		return j.mongoCDC(ctx)
	}
	return j.fail("start", fmt.Errorf("MongoDB has no %s job", j.b.Job))
}

// moConn signs in as the administrator on the entry's member, as the
// mongodb service does, and reads how the server runs.
func (j *backupJob) moConn(ctx context.Context) (*moMaintAccess, *mongo.Client, moMaintHead, error) {
	acc, c, err := j.moMaintOpen(ctx)
	if err != nil {
		return nil, nil, moMaintHead{}, err
	}
	head, err := moMaintHeadOf(ctx, c)
	if err != nil {
		_ = c.Disconnect(context.WithoutCancel(ctx))
		return nil, nil, moMaintHead{}, err
	}
	return acc, c, head, nil
}

// moToolVersionLine is the first line of a Database Tools --version.
var moToolVersionLine = regexp.MustCompile(`version:\s*(\S+)`)

// moTool is mongodump's or mongorestore's version line, or why it cannot
// run.
func moTool(ctx context.Context, name string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("%s is not installed on this server (it comes with MongoDB's Database Tools, "+
			"the mongodb-database-tools package)", name)
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, path, "--version").Output()
	if err != nil {
		return "", fmt.Errorf("%s --version failed: %w", name, err)
	}
	if m := moToolVersionLine.FindStringSubmatch(string(out)); m != nil {
		return name + " " + m[1], nil
	}
	return strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0]), nil
}

func (j *backupJob) moCatalog(ctx context.Context) tunnel.BackupResult {
	_, c, head, err := j.moConn(ctx)
	if err != nil {
		return j.fail("catalog", err)
	}
	defer func() { _ = c.Disconnect(context.WithoutCancel(ctx)) }()
	cat := tunnel.BackupCatalog{ServerVersion: head.version, RestoreVersion: head.version, Compression: tunnel.CompressionZstd,
		PhysicalWhy: "differentials and incrementals of MongoDB are not in Argus yet"}
	if v, err := moTool(ctx, "mongodump"); err == nil {
		cat.DumpVersion = v
	} else {
		cat.DumpVersion = err.Error()
	}
	cat.Dir = j.cfg.Dir
	cat.FreeBytes = freeBytes(j.cfg.Dir)
	cat.Local = map[string]int64{}
	if entries, err := os.ReadDir(filepath.Join(j.cfg.Dir, filepath.Base(j.b.DatabaseID))); err == nil {
		for _, e := range entries {
			if fi, err := e.Info(); err == nil && strings.HasSuffix(e.Name(), backupExt) {
				cat.Local[strings.TrimSuffix(e.Name(), backupExt)] = fi.Size()
			}
		}
	}
	return tunnel.BackupResult{OK: true, Catalog: &cat}
}

// moToolURI is the address a Database Tools run signs in with, the
// administrator's password in it: it goes only into moToolConfig's file.
func moToolURI(host string, port int, cred options.Credential) string {
	u := mongoURI(host, port)
	rest, _ := strings.CutPrefix(u, "mongodb://")
	u = "mongodb://" + url.UserPassword(cred.Username, cred.Password).String() + "@" + rest
	if cred.AuthSource != "" {
		u += "&authSource=" + url.QueryEscape(cred.AuthSource)
	}
	if cred.AuthMechanism != "" {
		u += "&authMechanism=" + url.QueryEscape(cred.AuthMechanism)
	}
	return u
}

// moToolConfig writes the config file a Database Tools run signs in with,
// and returns its path and what removes it.
func moToolConfig(host string, port int, cred options.Credential) (string, func(), error) {
	dir, err := os.MkdirTemp("", "argus-mongo-")
	if err != nil {
		return "", func() {}, err
	}
	done := func() { _ = os.RemoveAll(dir) }
	q := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	path := filepath.Join(dir, "tools.yaml")
	if err := os.WriteFile(path, []byte(`uri: "`+q.Replace(moToolURI(host, port, cred))+"\"\n"), 0o600); err != nil {
		done()
		return "", func() {}, err
	}
	return path, done, nil
}

// moToolErr keeps what a Database Tools run says went wrong: its last
// line, without the timestamp each line starts with.
type moToolErr struct {
	last   string
	failed int64
}

var (
	moToolStamp  = regexp.MustCompile(`^\d{4}-\d\d-\d\dT[\d:.]+[+-]\d{4}\s+`)
	moToolFailed = regexp.MustCompile(`(\d+) document\(s\) failed to restore`)
)

func (t *moToolErr) Write(p []byte) (int, error) {
	for _, l := range strings.Split(string(p), "\n") {
		l = strings.TrimSpace(moToolStamp.ReplaceAllString(strings.TrimSpace(l), ""))
		if l == "" {
			continue
		}
		if m := moToolFailed.FindStringSubmatch(l); m != nil {
			t.failed, _ = strconv.ParseInt(m[1], 10, 64)
			continue
		}
		t.last = l
	}
	return len(p), nil
}

func (t *moToolErr) why(err error) string {
	if t.last != "" {
		return t.last
	}
	return err.Error()
}

func (j *backupJob) moDump(ctx context.Context) tunnel.BackupResult {
	if j.b.Kind != "" && j.b.Kind != tunnel.BackupKindFull {
		return j.fail("start", errors.New("MongoDB takes full backups only, for now"))
	}
	tool, err := moTool(ctx, "mongodump")
	if err != nil {
		return j.fail("start", err)
	}
	acc, c, head, err := j.moConn(ctx)
	if err != nil {
		return j.fail("start", err)
	}
	defer func() { _ = c.Disconnect(context.WithoutCancel(ctx)) }()
	if err := moHasDatabase(ctx, c, j.b.Name); err != nil {
		return j.fail("start", err)
	}
	conf, done, err := moToolConfig(acc.s.host, acc.s.port, acc.cred)
	if err != nil {
		return j.fail("start", err)
	}
	defer done()
	stderr := &moToolErr{}
	res := j.writeArchive(ctx, archiveSpec{
		format:      moDumpFormat,
		compression: func() string { return tunnel.CompressionZstd },
		produce: func(ctx context.Context, w io.Writer) error {
			enc, err := zstd.NewWriter(w, zstd.WithEncoderLevel(zstd.SpeedFastest))
			if err != nil {
				return err
			}
			j.progress("data", "mongodump", -1)
			cmd := exec.CommandContext(ctx, "mongodump", "--config="+conf, "--db="+j.b.Name, "--archive")
			cmd.Stdout, cmd.Stderr = enc, stderr
			if err := cmd.Run(); err != nil {
				_ = enc.Close()
				return err
			}
			return enc.Close()
		},
		failed: func(err error) error { return fmt.Errorf("mongodump failed: %s", stderr.why(err)) },
		verify: j.moVerify,
	})
	if !res.OK {
		return res
	}
	res.ServerVersion, res.DumpVersion = head.version, tool
	res.Kind, res.Format = tunnel.BackupKindFull, tunnel.BackupFormatLogical
	return j.ship(ctx, res)
}

// moHasDatabase says why name is not a database on the server, or nil.
func moHasDatabase(ctx context.Context, c *mongo.Client, name string) error {
	there, err := moDatabaseExists(ctx, c, name)
	if err != nil {
		return err
	}
	if !there {
		return fmt.Errorf("MongoDB has no database called %s (a database with no collections is not one)", name)
	}
	return nil
}

// moDatabaseExists says whether the server has a database called name.
func moDatabaseExists(ctx context.Context, c *mongo.Client, name string) (bool, error) {
	names, err := c.ListDatabaseNames(ctx, bson.D{{Key: "name", Value: name}})
	if err != nil {
		return false, fmt.Errorf("could not list the databases: %s", moMaintError(err))
	}
	return len(names) > 0, nil
}

// moReader decrypts and decompresses the archive at path.
func (j *backupJob) moReader(path string, key []byte) (io.Reader, func(), error) {
	return j.mySQLReader(path, key, j.b.BackupID)
}

// moVerify reads the archive just written to its end, as a verify does.
func (j *backupJob) moVerify(_ context.Context, path string, key []byte) error {
	r, done, err := j.moReader(path, key)
	if err != nil {
		return err
	}
	defer done()
	if _, err := readMoArchive(r); err != nil {
		return fmt.Errorf("the file just written does not read back as mongodump's archive: %w", err)
	}
	return nil
}

// moRestore restores the archive into a new database.
func (j *backupJob) moRestore(ctx context.Context, data <-chan []byte) tunnel.BackupResult {
	r := j.b.Restore
	if r.Mode != tunnel.RestoreNew {
		return j.fail("start", errors.New("a MongoDB restore goes into a new database for now; restore into a new one and point the application at it"))
	}
	if !tunnel.ValidMongoDB(r.NewName) {
		return j.fail("start", fmt.Errorf("%q is not a database name Argus restores into", r.NewName))
	}
	if _, err := moTool(ctx, "mongorestore"); err != nil {
		return j.fail("start", err)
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
	// A restore writes, so it goes to the primary.
	pr, err := j.moPrimary(ctx)
	if err != nil {
		return j.fail("start", err)
	}
	defer pr.close(ctx)
	primary := pr.c
	if taken, err := moDatabaseExists(ctx, primary, r.NewName); err != nil {
		return j.fail("start", err)
	} else if taken {
		return j.fail("start", fmt.Errorf("%s already has a database called %s", j.g.Host, r.NewName))
	}
	// Which database the archive is of, and what it holds, before a
	// document is written.
	in, done, err := j.moReader(path, key)
	if err != nil {
		return j.fail("restoring", err)
	}
	held, err := readMoArchive(in)
	done()
	if err != nil {
		return j.fail("restoring", err)
	}
	if held.Database == "" {
		return j.fail("restoring", errors.New("the backup holds no collections"))
	}
	if j.moSeen != nil {
		*j.moSeen = held
	}
	conf, rm, err := moToolConfig(pr.host, pr.port, pr.cred)
	if err != nil {
		return j.fail("start", err)
	}
	defer rm()
	if err := j.moLoad(ctx, conf, path, key, held.Database, r.NewName); err != nil {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		_ = primary.Database(r.NewName).Drop(dctx)
		if ctx.Err() != nil {
			err = errors.New("cancelled")
		}
		return j.fail("restoring", err)
	}
	var size int64
	if fi, err := os.Stat(path); err == nil {
		size = fi.Size()
	}
	return tunnel.BackupResult{OK: true, Bytes: size}
}

// moLoad feeds the archive to mongorestore, renaming database from into
// target.
func (j *backupJob) moLoad(ctx context.Context, conf, path string, key []byte, from, target string) error {
	in, done, err := j.moReader(path, key)
	if err != nil {
		return err
	}
	defer done()
	stderr := &moToolErr{}
	j.progress("restoring", target, 0)
	cmd := exec.CommandContext(ctx, "mongorestore", "--config="+conf, "--archive", "--stopOnError",
		"--nsInclude="+moNSPattern(from), "--nsFrom="+moNSPattern(from), "--nsTo="+moNSPattern(target))
	cmd.Stdin, cmd.Stderr = &countReader{r: in, job: j}, stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("mongorestore stopped: %s", stderr.why(err))
	}
	if stderr.failed > 0 {
		return fmt.Errorf("mongorestore could not restore %d documents: %s", stderr.failed, stderr.last)
	}
	return nil
}

// moPrimaryConn is a sign-in on the replica set's primary, or on the
// server itself when it is not in a set.
type moPrimaryConn struct {
	c    *mongo.Client
	host string
	port int
	cred options.Credential
}

func (p *moPrimaryConn) close(ctx context.Context) { _ = p.c.Disconnect(context.WithoutCancel(ctx)) }

// moPrimary signs in on the primary: where a restore writes, and where its
// copy is read and dropped.
func (j *backupJob) moPrimary(ctx context.Context) (*moPrimaryConn, error) {
	acc, c, head, err := j.moConn(ctx)
	if err != nil {
		return nil, err
	}
	if head.replicaSet == "" || head.writable {
		return &moPrimaryConn{c: c, host: acc.s.host, port: acc.s.port, cred: acc.cred}, nil
	}
	_ = c.Disconnect(context.WithoutCancel(ctx))
	if head.primary == "" {
		return nil, fmt.Errorf("the replica set %s has no primary", head.replicaSet)
	}
	h, p, err := net.SplitHostPort(head.primary)
	if err != nil {
		return nil, fmt.Errorf("the replica set names a primary %q Argus cannot reach", head.primary)
	}
	port, _ := strconv.Atoi(p)
	pc, err := acc.member(ctx, head.primary)
	if err != nil {
		return nil, err
	}
	return &moPrimaryConn{c: pc, host: h, port: port, cred: acc.cred}, nil
}

// moNSPattern is every collection of db as a Database Tools namespace
// pattern, in which * and \ are special.
func moNSPattern(db string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`).Replace(db) + ".*"
}
