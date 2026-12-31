package agent

import (
	"bufio"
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
	"sort"
	"strconv"
	"strings"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
`argus-agent pg-backup <request>`: the fixed-purpose helper the backup
service runs as the server's postgres account, over the local socket with
peer authentication. It takes one request (base64 JSON in its one argument:
no secrets, nothing a `ps` would mind) and does exactly one of:

	dump      pg_dump of the database to stdout, --verbose progress on stderr;
	          with Method none, uncompressed (a restore copy's database,
	          piped straight into pg_restore)
	physical-*  whole-server backups and restores; backup_physical_helper.go
	restore   createdb + pg_restore of the plain archive on stdin; with
	          Existing, pg_restore alone into a test copy already made
	catalog   the versions of the tools, on stdout as JSON
	toc       pg_restore --list of the archive on stdin: proves it is readable
	amcheck   pg_amcheck of the database: heap and B-tree corruption, on
	          stdout as pg_amcheck prints it; installs the amcheck
	          extension (schema pg_amcheck) when it is missing

It never sees a key: the daemon encrypts what comes out of the dump and
decrypts what goes into the restore. The database and the new name are
checked here again against tunnel.ValidDBName, so nothing reaches the
command line that needs quoting.
*/

// PGBackupRequest is the helper's one argument.
type PGBackupRequest struct {
	Op       string `json:"op"`
	Socket   string `json:"socket"`
	Port     int    `json:"port"`
	Database string `json:"database,omitempty"`
	// User is the Postgres role to sign in as over peer auth; empty is
	// postgres.
	User string `json:"user,omitempty"`
	// Compression is pg_dump's level: 1..9 with gzip, 1..22 with zstd; 0
	// is the method's default (gzip 6, zstd 1).
	Compression int `json:"compression,omitempty"`
	// Method is pg_dump's compression method: zstd (pg_dump 16+, built with
	// it; the catalog says which) or gzip, the default.
	Method string `json:"method,omitempty"`
	// Existing restores into a database already made (a test copy, which
	// create-test made with no connections allowed) instead of creating it.
	Existing bool `json:"existing,omitempty"`
	// Low runs the tool at low CPU and I/O priority where nice and ionice
	// are installed: a test restore should not slow the server's real work.
	Low bool `json:"low,omitempty"`
	// Clone is what basebackup and basebackup-undo act on; the
	// replication password comes on stdin.
	Clone *PGCloneRequest `json:"clone,omitempty"`
	// Standby is what standby writes into a stopped data directory; the
	// replication password comes on stdin (pgcluster.go).
	Standby *ClusterStandby `json:"standby,omitempty"`
	// Incremental makes physical-dump an incremental backup on the base
	// manifest that comes on stdin.
	Incremental bool `json:"incremental,omitempty"`
	// Work and Part name a physical restore's work directory and the part
	// of the chain being unpacked (backup_physical_helper.go).
	Work string `json:"work,omitempty"`
	Part int    `json:"part,omitempty"`
	// Schemas and Exclude make dump a selective one; Keep makes restore
	// apply only those entries of the archive; Verbose makes toc print
	// what each entry depends on (backup_selection.go).
	// All dumps every schema, leaving out only Exclude and the rows of
	// ExcludeData.
	Schemas     []string              `json:"schemas,omitempty"`
	All         bool                  `json:"all,omitempty"`
	Exclude     []tunnel.BackupObject `json:"exclude,omitempty"`
	ExcludeData []tunnel.BackupObject `json:"excludeData,omitempty"`
	Keep        []int                 `json:"keep,omitempty"`
	Verbose     bool                  `json:"verbose,omitempty"`
	// NoPrivileges makes restore leave out the archive's GRANTs.
	NoPrivileges bool `json:"noPrivileges,omitempty"`
}

// EncodePGBackupRequest and DecodePGBackupRequest carry it on the command line.
func EncodePGBackupRequest(r PGBackupRequest) string {
	b, _ := json.Marshal(r)
	return base64.RawURLEncoding.EncodeToString(b)
}

func DecodePGBackupRequest(s string) (PGBackupRequest, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return PGBackupRequest{}, errors.New("bad request")
	}
	var r PGBackupRequest
	if err := json.Unmarshal(b, &r); err != nil {
		return PGBackupRequest{}, errors.New("bad request")
	}
	return r, nil
}

// PGBackupMain is the helper's entry point.
func PGBackupMain(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: argus-agent pg-backup <request>")
		return 2
	}
	req, err := DecodePGBackupRequest(args[0])
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if err := RunPGBackup(ctx, req, stdin, stdout, stderr); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

// RunPGBackup does the request with the Postgres tools on PATH or in the
// usual package directories.
func RunPGBackup(ctx context.Context, req PGBackupRequest, stdin io.Reader, stdout, stderr io.Writer) error {
	if !strings.HasPrefix(req.Socket, "/") && !tunnel.LocalPGHost(req.Socket) {
		return errors.New("the database must be on this server")
	}
	if strings.Contains(req.Socket, "..") || req.Port <= 0 || req.Port > 65535 {
		return errors.New("bad socket or port")
	}
	user := req.User
	if user == "" {
		user = "postgres"
	}
	if !safeAccountName.MatchString(user) {
		return errors.New("bad account name")
	}
	if req.Op == "basebackup" || req.Op == "basebackup-undo" {
		return runBaseBackup(ctx, req, stdin, stdout, stderr)
	}
	if req.Op == "standby" {
		return runStandby(req, stdin)
	}
	if strings.HasPrefix(req.Op, "physical-") {
		return runPhysical(ctx, req, user, stdin, stdout, stderr)
	}
	conn := []string{"--host=" + req.Socket, "--port=" + strconv.Itoa(req.Port), "--no-password", "--username=" + user}
	switch req.Op {
	case "catalog":
		c, err := pgToolCatalog()
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(c)
	case "dump":
		if !tunnel.ValidDBName.MatchString(req.Database) {
			return errors.New("not a database name Argus will dump")
		}
		bin, err := pgTool("pg_dump")
		if err != nil {
			return err
		}
		args := append([]string{"--format=custom", "--compress=" + dumpCompress(req.Method, req.Compression), "--verbose",
			"--dbname=" + req.Database}, conn...)
		if len(req.Exclude)+len(req.ExcludeData) > 0 && len(req.Schemas) == 0 && !req.All {
			return errors.New("a selective dump names its schemas")
		}
		if req.All && len(req.Schemas) > 0 {
			return errors.New("a dump of every schema names none")
		}
		args = append(args, selectionArgs(req.Schemas, req.Exclude, req.ExcludeData)...)
		return runTool(ctx, bin, args, nil, stdout, stderr)
	case "toc":
		bin, err := pgTool("pg_restore")
		if err != nil {
			return err
		}
		args := []string{"--list"}
		if req.Verbose {
			args = append(args, "--verbose")
		}
		return runTool(ctx, bin, args, stdin, stdout, stderr)
	case "amcheck":
		if !tunnel.ValidDBName.MatchString(req.Database) {
			return errors.New("not a database name Argus will check")
		}
		bin, err := pgTool("pg_amcheck")
		if err != nil {
			return err
		}
		// --install-missing creates the amcheck extension in its own
		// schema when the database lacks it; nothing else is written.
		// One job, low priority: this reads every page of every table.
		args := append([]string{"--install-missing", "--progress", "--jobs=1", "--no-strict-names", req.Database}, conn...)
		if req.Low {
			bin, args = lowPriority(bin, args)
		}
		return runTool(ctx, bin, args, nil, stdout, stderr)
	case "restore":
		if !tunnel.ValidDBName.MatchString(req.Database) {
			return errors.New("not a database name Argus will create")
		}
		if req.Existing {
			// Only ever a test copy: anything else must not already exist.
			if !tunnel.ValidTestDB.MatchString(req.Database) {
				return errors.New("only a test copy is restored into an existing database")
			}
		} else {
			createdb, err := pgTool("createdb")
			if err != nil {
				return err
			}
			if err := runTool(ctx, createdb, append([]string{"--template=template0", req.Database}, conn...),
				nil, stdout, stderr); err != nil {
				return fmt.Errorf("createdb %s: %w", req.Database, err)
			}
		}
		bin, err := pgTool("pg_restore")
		if err != nil {
			return err
		}
		args := append([]string{"--format=custom", "--no-owner", "--verbose", "--dbname=" + req.Database}, conn...)
		if req.NoPrivileges {
			args = append(args, "--no-privileges")
		}
		if len(req.Keep) > 0 {
			list, err := writeKeepList(req.Keep)
			if err != nil {
				return fmt.Errorf("could not write the restore list: %w", err)
			}
			defer os.Remove(list)
			args = append(args, "--use-list="+list)
		}
		if req.Low {
			bin, args = lowPriority(bin, args)
		}
		return runTool(ctx, bin, args, stdin, stdout, stderr)
	}
	return errors.New("unknown operation " + req.Op)
}

// dumpCompress is pg_dump's --compress for a method and level. zstd at
// level 1 compresses about as well as gzip 6 at several times its speed:
// gzip is pg_dump's one busy core on a small server, and with zstd the
// dump goes as fast as Postgres can read the tables out.
func dumpCompress(method string, level int) string {
	if method == "none" {
		return "0"
	}
	if method == tunnel.CompressionZstd {
		if level <= 0 || level > 22 {
			level = 1
		}
		return "zstd:" + strconv.Itoa(level)
	}
	if level <= 0 || level > 9 {
		level = 6
	}
	return strconv.Itoa(level)
}

func runTool(ctx context.Context, bin string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	cmd.Env = append(os.Environ(), "PGCONNECT_TIMEOUT=15", "PGOPTIONS=-c lock_timeout=10s -c statement_timeout=0")
	return cmd.Run()
}

// lowPriority wraps a command in nice and ionice when they are installed,
// and leaves it as it is when they are not.
func lowPriority(bin string, args []string) (string, []string) {
	if ionice, err := exec.LookPath("ionice"); err == nil {
		args = append([]string{"-c3", bin}, args...)
		bin = ionice
	}
	if nice, err := exec.LookPath("nice"); err == nil {
		args = append([]string{"-n", "10", bin}, args...)
		bin = nice
	}
	return bin, args
}

// pgTool finds a Postgres client tool: on PATH, else the newest of the
// package directories Debian and Red Hat install into.
func pgTool(name string) (string, error) {
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	var found []string
	for _, pat := range []string{"/usr/lib/postgresql/*/bin/" + name, "/usr/pgsql-*/bin/" + name,
		"/usr/local/pgsql/bin/" + name, "/opt/homebrew/opt/postgresql@*/bin/" + name} {
		m, _ := filepath.Glob(pat)
		found = append(found, m...)
	}
	if len(found) == 0 {
		return "", fmt.Errorf("%s is not installed on this server (install the postgresql client package)", name)
	}
	sort.Slice(found, func(i, j int) bool { return pgPathVersion(found[i]) > pgPathVersion(found[j]) })
	return found[0], nil
}

var (
	pathVersion     = regexp.MustCompile(`(\d+)`)
	safeAccountName = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
)

func pgPathVersion(p string) int {
	m := pathVersion.FindAllString(filepath.Dir(filepath.Dir(p)), -1)
	if len(m) == 0 {
		return 0
	}
	n, _ := strconv.Atoi(m[len(m)-1])
	return n
}

// pgToolCatalog is the installed tools' versions.
func pgToolCatalog() (tunnel.BackupCatalog, error) {
	var c tunnel.BackupCatalog
	ver := func(tool string) string {
		bin, err := pgTool(tool)
		if err != nil {
			return ""
		}
		out, err := exec.Command(bin, "--version").Output()
		if err != nil {
			return ""
		}
		return toolVersion(string(out))
	}
	c.DumpVersion = ver("pg_dump")
	c.RestoreVersion = ver("pg_restore")
	if c.DumpVersion == "" {
		return c, errors.New("pg_dump is not installed on this server (install the postgresql client package)")
	}
	c.Compression = tunnel.CompressionGzip
	if bin, err := pgTool("pg_dump"); err == nil && zstdUsable(c.DumpVersion, c.RestoreVersion, bin) {
		c.Compression = tunnel.CompressionZstd
	}
	return c, nil
}

// zstdUsable is whether this server's tools can write and read a zstd
// archive: pg_dump and pg_restore 16 or later, and a pg_dump built with zstd.
func zstdUsable(dump, restore, pgDump string) bool {
	if toolMajor(dump) < 16 || toolMajor(restore) < 16 {
		return false
	}
	return pgDumpHasZstd(pgDump)
}

// pgDumpHasZstd asks pg_dump itself. It checks --compress before it
// connects, so pointed at a socket directory that does not exist it fails
// either way, and only a build without zstd fails about compression.
func pgDumpHasZstd(bin string) bool {
	cmd := exec.Command(bin, "--format=custom", "--compress=zstd:1", "--schema-only", "--no-password",
		"--host=/nonexistent/argus-zstd-probe", "--dbname=postgres")
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C", "LC_MESSAGES=C", "PGCONNECT_TIMEOUT=2")
	out, _ := cmd.CombinedOutput()
	return !strings.Contains(strings.ToLower(string(out)), "compress")
}

// toolMajor is the major version of "16.4" or "9.6.24", 0 when unreadable.
func toolMajor(v string) int {
	n, _ := strconv.Atoi(strings.SplitN(v, ".", 2)[0])
	return n
}

// toolVersion turns "pg_dump (PostgreSQL) 16.4 (Debian 16.4-1)" into "16.4".
func toolVersion(s string) string {
	f := strings.Fields(s)
	for i, w := range f {
		if w == "(PostgreSQL)" && i+1 < len(f) {
			return f[i+1]
		}
	}
	if len(f) >= 3 {
		return f[2]
	}
	return strings.TrimSpace(s)
}

// dumpProgress reads pg_dump's --verbose stderr into stage and detail.
func dumpProgress(line string) (stage, detail string, ok bool) {
	line = strings.TrimPrefix(strings.TrimSpace(line), "pg_dump: ")
	switch {
	case strings.HasPrefix(line, "dumping contents of table "):
		return "data", strings.Trim(strings.TrimPrefix(line, "dumping contents of table "), `"`), true
	case strings.HasPrefix(line, "processing data for table "):
		return "data", strings.Trim(strings.TrimPrefix(line, "processing data for table "), `"`), true
	case strings.HasPrefix(line, "saving ") || strings.HasPrefix(line, "reading ") ||
		strings.HasPrefix(line, "finding ") || strings.HasPrefix(line, "flagging ") ||
		strings.HasPrefix(line, "identifying ") || strings.HasPrefix(line, "creating "):
		return "schema", line, true
	}
	return "", "", false
}

// restoreWarnings counts pg_restore's "errors ignored on restore: N".
func restoreWarnings(stderr string) int {
	for _, l := range strings.Split(stderr, "\n") {
		if i := strings.Index(l, "errors ignored on restore: "); i >= 0 {
			n, _ := strconv.Atoi(strings.TrimSpace(l[i+len("errors ignored on restore: "):]))
			return n
		}
	}
	return 0
}

// lineScanner reads lines of any length from a tool's stderr.
func lineScanner(r io.Reader) *bufio.Scanner {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 64<<10), 1<<20)
	return s
}
