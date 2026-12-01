package agent

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus"
	"github.com/gsoultan/caduceus/wire"
)

/*
The pg-backup helper's physical operations: whole-server backups with
pg_basebackup (Postgres 17 or later, for incrementals) and putting a chain
back together to copy one database out of it.

	physical-info       what the server can do, as JSON
	physical-summaries  summarize_wal = on, and a reload: incrementals need it
	physical-dump       pg_basebackup as one tar on stdout; with Incremental,
	                    the base backup's manifest comes on stdin
	physical-unpack     one part's tar on stdin into <work>/parts/<Part>
	physical-build      pg_combinebackup of the parts, then the copy started
	                    on a socket of its own, as JSON {socket, port}
	physical-drop       the copy stopped and its directory removed

The restore's work directory is <postgres home>/argus-restore/<Work>, the
postgres account's and nobody else's. The copy listens on no TCP address,
only on a socket in that directory, so it cannot clash with anything and
nothing outside can reach it. It archives nothing and summarizes nothing.

As for the other operations, the helper never sees a key: the daemon
decrypts and decompresses before a byte reaches the helper, and encrypts
what pg_basebackup writes.
*/

// physicalCopyPort is the port of a restore's side copy. It only names the
// socket file, in a directory of the copy's own, so it never clashes.
const physicalCopyPort = 54329

// validWork is a restore work directory's name.
var validWork = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// physicalInfo is what physical-info answers.
type physicalInfo struct {
	Major        int    `json:"major"`
	SummarizeWAL bool   `json:"summarizeWal"`
	Tablespaces  int    `json:"tablespaces"`
	BaseBackup   bool   `json:"baseBackup"`
	Combine      bool   `json:"combine"`
	HomeFree     int64  `json:"homeFree"`
	Home         string `json:"home"`
}

// Why says why the server cannot take physical backups, or "" when it can.
func (i physicalInfo) Why() string {
	switch {
	case i.Major < tunnel.PhysicalMinMajor:
		return fmt.Sprintf("needs Postgres %d or later (this server runs %d)", tunnel.PhysicalMinMajor, i.Major)
	case i.Tablespaces > 0:
		return "this server has tablespaces of its own, which whole-server backups do not cover yet"
	case !i.BaseBackup:
		return fmt.Sprintf("pg_basebackup %d is not installed on this server", i.Major)
	case !i.Combine:
		return fmt.Sprintf("pg_combinebackup %d is not installed on this server", i.Major)
	}
	return ""
}

// physicalCopy is what physical-build answers.
type physicalCopy struct {
	Socket string `json:"socket"`
	Port   int    `json:"port"`
}

func runPhysical(ctx context.Context, req PGBackupRequest, user string, stdin io.Reader, stdout, stderr io.Writer) error {
	switch req.Op {
	case "physical-info":
		info, err := physicalServerInfo(ctx, req, user)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(info)
	case "physical-summaries":
		return physicalSummaries(ctx, req, user)
	case "physical-dump":
		return physicalBaseBackup(ctx, req, user, stdin, stdout, stderr)
	case "physical-unpack":
		dir, err := physicalWork(req.Work)
		if err != nil {
			return err
		}
		if req.Part < 0 || req.Part >= tunnel.MaxBackupParts {
			return errors.New("bad part")
		}
		if req.Part == 0 {
			// A copy left by a restore this process did not finish.
			if err := dropPhysicalCopy(ctx, dir); err != nil {
				return err
			}
		}
		return untarSafe(stdin, filepath.Join(dir, "parts", fmt.Sprintf("%03d", req.Part)))
	case "physical-build":
		dir, err := physicalWork(req.Work)
		if err != nil {
			return err
		}
		c, err := buildPhysicalCopy(ctx, dir, user, stderr)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(c)
	case "physical-drop":
		dir, err := physicalWork(req.Work)
		if err != nil {
			return err
		}
		return dropPhysicalCopy(ctx, dir)
	}
	return errors.New("unknown operation " + req.Op)
}

// physicalWork is the restore's work directory under the account's home.
func physicalWork(work string) (string, error) {
	if !validWork.MatchString(work) {
		return "", errors.New("bad work directory")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" || home == "/" {
		return "", errors.New("the postgres account has no home directory to restore in")
	}
	root := filepath.Join(home, "argus-restore")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	return filepath.Join(root, work), nil
}

func physicalConnect(ctx context.Context, req PGBackupRequest, user string) (*caduceus.Conn, error) {
	cfg, err := wire.ParseConfig("dbname=postgres sslmode=disable connect_timeout=10")
	if err != nil {
		return nil, err
	}
	cfg.Host, cfg.Port, cfg.User = req.Socket, uint16(req.Port), user
	return pgConnectConfig(ctx, cfg)
}

func physicalServerInfo(ctx context.Context, req PGBackupRequest, user string) (physicalInfo, error) {
	var info physicalInfo
	conn, err := physicalConnect(ctx, req, user)
	if err != nil {
		return info, fmt.Errorf("could not reach Postgres as %s: %w", user, err)
	}
	defer conn.Close(context.WithoutCancel(ctx))
	var v, sum, spaces string
	if err := conn.QueryRow(ctx, "SELECT current_setting('server_version_num'), "+
		"coalesce((SELECT setting FROM pg_settings WHERE name = 'summarize_wal'), 'off'), "+
		"(SELECT count(*) FROM pg_tablespace WHERE spcname NOT IN ('pg_default', 'pg_global'))::text").
		Scan(&v, &sum, &spaces); err != nil {
		return info, err
	}
	n, _ := strconv.Atoi(v)
	info.Major = n / 10000
	info.SummarizeWAL = sum == "on"
	info.Tablespaces, _ = strconv.Atoi(spaces)
	if info.Major >= tunnel.PhysicalMinMajor {
		_, err1 := pgToolMajor("pg_basebackup", info.Major)
		_, err2 := pgToolMajor("pg_combinebackup", info.Major)
		info.BaseBackup, info.Combine = err1 == nil, err2 == nil
	}
	if home, err := os.UserHomeDir(); err == nil {
		info.Home = home
		info.HomeFree = freeBytes(home)
	}
	return info, nil
}

// physicalSummaries turns WAL summaries on: a reload, no restart.
func physicalSummaries(ctx context.Context, req PGBackupRequest, user string) error {
	conn, err := physicalConnect(ctx, req, user)
	if err != nil {
		return fmt.Errorf("could not reach Postgres as %s: %w", user, err)
	}
	defer conn.Close(context.WithoutCancel(ctx))
	if _, err := conn.Exec(ctx, "ALTER SYSTEM SET summarize_wal = on"); err != nil {
		return fmt.Errorf("could not turn WAL summaries on: %w", err)
	}
	if _, err := conn.Exec(ctx, "SELECT pg_reload_conf()"); err != nil {
		return fmt.Errorf("could not reload Postgres: %w", err)
	}
	// The reload reaches new sessions a moment later.
	for range 20 {
		c, err := physicalConnect(ctx, req, user)
		if err == nil {
			var on string
			err = c.QueryRow(ctx, "SELECT current_setting('summarize_wal')").Scan(&on)
			c.Close(context.WithoutCancel(ctx))
			if err == nil && on == "on" {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return errors.New("WAL summaries were turned on but Postgres has not taken it up yet")
}

// physicalBaseBackup runs pg_basebackup as one tar on stdout. The WAL the
// backup needs is fetched at its end, so a temporary replication slot,
// held on this session for the whole run, keeps the server from recycling
// it first; it goes with the session.
func physicalBaseBackup(ctx context.Context, req PGBackupRequest, user string, stdin io.Reader, stdout, stderr io.Writer) error {
	conn, err := physicalConnect(ctx, req, user)
	if err != nil {
		return fmt.Errorf("could not reach Postgres as %s: %w", user, err)
	}
	defer conn.Close(context.WithoutCancel(ctx))
	var v string
	if err := conn.QueryRow(ctx, "SELECT current_setting('server_version_num')").Scan(&v); err != nil {
		return err
	}
	n, _ := strconv.Atoi(v)
	major := n / 10000
	if major < tunnel.PhysicalMinMajor {
		return fmt.Errorf("whole-server backups need Postgres %d or later", tunnel.PhysicalMinMajor)
	}
	slot := fmt.Sprintf("argus_backup_%d", os.Getpid())
	if _, err := conn.Exec(ctx, "SELECT pg_create_physical_replication_slot("+caduceus.QuoteLiteral(slot)+", true, true)"); err != nil {
		fmt.Fprintf(stderr, "argus: no replication slot held for the backup (%v); the WAL it needs could be recycled on a busy server\n", err)
	}
	bin, err := pgToolMajor("pg_basebackup", major)
	if err != nil {
		return err
	}
	args := []string{"--host=" + req.Socket, "--port=" + strconv.Itoa(req.Port), "--username=" + user, "--no-password",
		"--pgdata=-", "--format=tar", "--wal-method=fetch", "--checkpoint=fast", "--progress", "--verbose"}
	if req.Incremental {
		f, err := os.CreateTemp("", "argus-base-manifest-*")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		_, cerr := io.Copy(f, io.LimitReader(stdin, 4<<30))
		if err := f.Close(); cerr == nil {
			cerr = err
		}
		if cerr != nil {
			return fmt.Errorf("could not keep the base backup's manifest: %w", cerr)
		}
		args = append(args, "--incremental="+f.Name())
	}
	bin, args = lowPriority(bin, args)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.Env = append(os.Environ(), "PGCONNECT_TIMEOUT=15", "LC_MESSAGES=C")
	return cmd.Run()
}

// untarSafe unpacks a tar into dir: regular files and directories only,
// every name inside dir.
func untarSafe(r io.Reader, dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("the backup's contents are not readable: %w", err)
		}
		name := filepath.Clean(filepath.FromSlash(h.Name))
		if name == "." {
			continue
		}
		if filepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, ".."+string(filepath.Separator)) {
			return fmt.Errorf("the backup names a file outside its directory: %q", h.Name)
		}
		path := filepath.Join(dir, name)
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(path, 0o700); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				return err
			}
			f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
		default:
			return fmt.Errorf("the backup holds a link or device (%q), which Argus does not restore", h.Name)
		}
	}
}

// buildPhysicalCopy puts the parts together and starts the copy.
func buildPhysicalCopy(ctx context.Context, dir, user string, stderr io.Writer) (physicalCopy, error) {
	parts, _ := filepath.Glob(filepath.Join(dir, "parts", "[0-9][0-9][0-9]"))
	if len(parts) == 0 {
		return physicalCopy{}, errors.New("no backup was unpacked")
	}
	raw, err := os.ReadFile(filepath.Join(parts[0], "PG_VERSION"))
	if err != nil {
		return physicalCopy{}, errors.New("the full backup has no PG_VERSION: it is not a whole-server backup")
	}
	major, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	data := filepath.Join(dir, "data")
	_ = os.RemoveAll(data)
	if len(parts) == 1 {
		if err := os.Rename(parts[0], data); err != nil {
			return physicalCopy{}, err
		}
	} else {
		bin, err := pgToolMajor("pg_combinebackup", major)
		if err != nil {
			return physicalCopy{}, err
		}
		bin, args := lowPriority(bin, append(append([]string{}, parts...), "--output="+data))
		var out bytes.Buffer
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Stdout, cmd.Stderr = &out, io.MultiWriter(&out, stderr)
		cmd.Env = append(os.Environ(), "LC_MESSAGES=C")
		if err := cmd.Run(); err != nil {
			return physicalCopy{}, fmt.Errorf("pg_combinebackup could not put the backups together: %s", lastLine(strings.TrimSpace(out.String())))
		}
	}
	_ = os.RemoveAll(filepath.Join(dir, "parts"))
	if err := os.Chmod(data, 0o700); err != nil {
		return physicalCopy{}, err
	}
	// The copy comes up as a server of its own, not a standby.
	for _, f := range []string{"standby.signal", "recovery.signal", "postmaster.pid"} {
		_ = os.Remove(filepath.Join(data, f))
	}
	// Configuration of its own: a packaged server keeps its files outside
	// the data directory, and the live server's rules are not the copy's.
	hba, ident := filepath.Join(dir, "hba.conf"), filepath.Join(dir, "ident.conf")
	for path, body := range map[string]string{hba: "local all all peer\n", ident: ""} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			return physicalCopy{}, err
		}
	}
	if _, err := os.Stat(filepath.Join(data, "postgresql.conf")); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(filepath.Join(data, "postgresql.conf"), []byte("# A restore copy made by Argus.\n"), 0o600); err != nil {
			return physicalCopy{}, err
		}
	}
	ctl, err := pgToolMajor("pg_ctl", major)
	if err != nil {
		return physicalCopy{}, err
	}
	opts := strings.Join([]string{
		"-p " + strconv.Itoa(physicalCopyPort),
		"-k '" + dir + "'",
		"-c listen_addresses=''",
		"-c hba_file='" + hba + "'",
		"-c ident_file='" + ident + "'",
		"-c archive_mode=off",
		"-c summarize_wal=off",
		"-c ssl=off",
		"-c logging_collector=off",
		"-c shared_buffers=128MB",
		"-c max_connections=20",
		"-c cluster_name=argus-restore",
	}, " ")
	logf := filepath.Join(dir, "log")
	out, err := exec.CommandContext(ctx, ctl, "-D", data, "-l", logf, "-w", "-t", "3600", "-o", opts, "start").CombinedOutput()
	if err != nil {
		tail := copyLogTail(logf)
		_ = exec.Command(ctl, "-D", data, "-m", "immediate", "stop").Run()
		return physicalCopy{}, fmt.Errorf("the restored copy did not start: %s %s", strings.TrimSpace(string(out)), tail)
	}
	c := physicalCopy{Socket: dir, Port: physicalCopyPort}
	conn, err := physicalConnect(ctx, PGBackupRequest{Socket: dir, Port: physicalCopyPort}, user)
	if err != nil {
		return c, fmt.Errorf("the restored copy started but does not take connections: %w", err)
	}
	conn.Close(context.WithoutCancel(ctx))
	return c, nil
}

// dropPhysicalCopy stops a restore's copy and removes its directory.
func dropPhysicalCopy(ctx context.Context, dir string) error {
	data := filepath.Join(dir, "data")
	if _, err := os.Stat(filepath.Join(data, "postmaster.pid")); err == nil {
		raw, _ := os.ReadFile(filepath.Join(data, "PG_VERSION"))
		major, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
		ctl, err := pgToolMajor("pg_ctl", major)
		if err != nil {
			return err
		}
		if out, err := exec.CommandContext(ctx, ctl, "-D", data, "-m", "fast", "-w", "-t", "120", "stop").CombinedOutput(); err != nil {
			if _, serr := os.Stat(filepath.Join(data, "postmaster.pid")); serr == nil {
				return fmt.Errorf("stopping the restored copy: %s", strings.TrimSpace(string(out)))
			}
		}
	}
	return os.RemoveAll(dir)
}

// copyLogTail is the last lines of a restore copy's log, for an error.
func copyLogTail(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	return strings.Join(lines[max(0, len(lines)-3):], " / ")
}
