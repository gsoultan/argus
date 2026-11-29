//go:build linux

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus"
	"github.com/gsoultan/caduceus/wire"
)

/*
`argus-agent pg-pitr`: point-in-time recovery's work, run as the postgres
account (the one peer authentication maps to a superuser) with one JSON
request on stdin and one answer on stdout. See tunnel/pgpitr.go for what
each operation does; this is how.

The archive is <home>/argus-pitr/<port>:

	wal/                 archived WAL segments, written by Postgres itself
	base/<name>/         base.tar.gz, backup_manifest, meta.json
	copies/<name>/       a restored copy: data/, log, meta.json
	keep                 how many base backups to keep

Everything is mode 0700, the postgres account's.
*/

// PITRRequest is what the pg-pitr helper is asked.
type PITRRequest struct {
	Op        string            `json:"op"`
	Socket    string            `json:"socket"`
	Port      int               `json:"port"`
	AdminUser string            `json:"adminUser,omitempty"`
	Spec      tunnel.PGPITRSpec `json:"spec"`
	// Root overrides <home>/argus-pitr/<port>, for tests.
	Root string `json:"root,omitempty"`
}

// PITRResult is what it answers.
type PITRResult struct {
	OK    bool          `json:"ok"`
	Error string        `json:"error,omitempty"`
	State tunnel.PGPITR `json:"state"`
	// PID is the postmaster's, to find its service by for a restart.
	PID int `json:"pid,omitempty"`
}

// PGPITRMain is `argus-agent pg-pitr`.
func PGPITRMain(ctx context.Context, stdin io.Reader, stdout io.Writer) int {
	var req PITRRequest
	if err := json.NewDecoder(io.LimitReader(stdin, 1<<16)).Decode(&req); err != nil {
		_ = json.NewEncoder(stdout).Encode(PITRResult{Error: "unreadable request"})
		return 1
	}
	res := runPITR(ctx, req)
	_ = json.NewEncoder(stdout).Encode(res)
	if !res.OK {
		return 1
	}
	return 0
}

type pitr struct {
	req  PITRRequest
	root string
	conn *caduceus.Conn
	// From the server.
	major    int
	dataDir  string
	segBytes int64
}

func runPITR(ctx context.Context, req PITRRequest) PITRResult {
	p := &pitr{req: req, root: req.Root}
	if p.root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return PITRResult{Error: "the postgres account has no home directory for the archive"}
		}
		p.root = filepath.Join(home, "argus-pitr", strconv.Itoa(req.Port))
	}
	if err := p.connect(ctx); err != nil {
		return PITRResult{Error: "could not reach Postgres as " + p.admin() + ": " + err.Error()}
	}
	defer p.conn.Close(context.WithoutCancel(ctx))
	var err error
	switch req.Op {
	case "status":
	case "enable":
		err = p.enable(ctx)
	case "base":
		err = p.base(ctx)
	case "restore":
		err = p.restore(ctx)
	case "drop":
		err = p.drop(ctx)
	default:
		err = errors.New("unknown operation " + req.Op)
	}
	st, serr := p.status(ctx)
	res := PITRResult{OK: err == nil && serr == nil, State: st, PID: p.postmasterPID()}
	switch {
	case err != nil:
		res.Error = err.Error()
	case serr != nil:
		res.Error = serr.Error()
	}
	return res
}

func (p *pitr) admin() string {
	if p.req.AdminUser != "" {
		return p.req.AdminUser
	}
	return "postgres"
}

func (p *pitr) connect(ctx context.Context) error {
	cfg, err := wire.ParseConfig("dbname=postgres sslmode=disable connect_timeout=10")
	if err != nil {
		return err
	}
	cfg.Host, cfg.Port, cfg.User = p.req.Socket, uint16(p.req.Port), p.admin()
	if p.conn, err = pgConnectConfig(ctx, cfg); err != nil {
		return err
	}
	var v, seg string
	if err := p.conn.QueryRow(ctx, "SELECT current_setting('server_version_num'), current_setting('data_directory'), "+
		"(SELECT setting FROM pg_settings WHERE name = 'wal_segment_size')").Scan(&v, &p.dataDir, &seg); err != nil {
		return err
	}
	n, _ := strconv.Atoi(v)
	p.major = n / 10000
	p.segBytes, _ = strconv.ParseInt(seg, 10, 64)
	if p.segBytes == 0 {
		p.segBytes = 16 << 20
	}
	return nil
}

func (p *pitr) dir(parts ...string) string {
	return filepath.Join(append([]string{p.root}, parts...)...)
}

// archiveCommand is what Postgres runs for each finished segment. Plain
// shell, so archiving does not depend on the agent being installed.
func (p *pitr) archiveCommand() string {
	wal := p.dir("wal")
	return "test ! -f '" + wal + "/%f' && cp '%p' '" + wal + "/%f'"
}

func (p *pitr) keep() int {
	if b, err := os.ReadFile(p.dir("keep")); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && n > 0 {
			return n
		}
	}
	return tunnel.PITRKeepDefault
}

func (p *pitr) setting(ctx context.Context, name string) (value string, pending bool, err error) {
	err = p.conn.QueryRow(ctx, "SELECT setting, pending_restart FROM pg_settings WHERE name = $1", name).Scan(&value, &pending)
	return value, pending, err
}

func (p *pitr) enable(ctx context.Context) error {
	if strings.ContainsAny(p.root, "'\\\n") {
		return errors.New("the archive's path holds a quote; Argus will not put it into archive_command")
	}
	cmd, _, err := p.setting(ctx, "archive_command")
	if err != nil {
		return err
	}
	if cmd != "" && cmd != "(disabled)" && cmd != p.archiveCommand() {
		return errors.New("this server already archives WAL with its own archive_command (" + cmd + "); Argus will not replace it")
	}
	for _, d := range []string{p.dir("wal"), p.dir("base"), p.dir("copies")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	if err := os.WriteFile(p.dir("keep"), []byte(strconv.Itoa(p.req.Spec.Keep)+"\n"), 0o600); err != nil {
		return err
	}
	for _, s := range []string{
		"ALTER SYSTEM SET archive_mode = 'on'",
		"ALTER SYSTEM SET archive_command = " + caduceus.QuoteLiteral(p.archiveCommand()),
		"ALTER SYSTEM SET archive_timeout = '60s'",
		"SELECT pg_reload_conf()",
	} {
		if _, err := p.conn.Exec(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

// archiving is whether Postgres archives into this archive now, and
// whether the files already say so for a restart to take up. The files are
// read fresh (pg_file_settings), because pending_restart only shows once a
// backend has taken in the reload.
func (p *pitr) archiving(ctx context.Context) (on, pending bool, other string, err error) {
	mode, _, err := p.setting(ctx, "archive_mode")
	if err != nil {
		return false, false, "", err
	}
	cmd, _, err := p.setting(ctx, "archive_command")
	if err != nil {
		return false, false, "", err
	}
	ours := cmd == p.archiveCommand()
	if cmd != "" && cmd != "(disabled)" && !ours {
		other = cmd
	}
	on = mode == "on" && ours
	fileMode, fileCmd := p.fileSetting(ctx, "archive_mode"), p.fileSetting(ctx, "archive_command")
	pending = !on && fileMode == "on" && fileCmd == p.archiveCommand()
	return on, pending, other, nil
}

// fileSetting is what the configuration files say now, last one winning.
// A line waiting for a restart carries an error there, so errors are kept.
func (p *pitr) fileSetting(ctx context.Context, name string) string {
	var v string
	_ = p.conn.QueryRow(ctx, "SELECT setting FROM pg_file_settings WHERE name = $1 ORDER BY seqno DESC LIMIT 1", name).Scan(&v)
	return v
}

// manifestWALStart reads where a base backup's WAL starts from its
// backup_manifest, which every pg_basebackup since 13 writes.
func manifestWALStart(path string) (timeline int, hi, lo uint64, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("the base backup has no manifest: %w", err)
	}
	var m struct {
		Ranges []struct {
			Timeline int    `json:"Timeline"`
			Start    string `json:"Start-LSN"`
		} `json:"WAL-Ranges"`
	}
	if err := json.Unmarshal(raw, &m); err != nil || len(m.Ranges) == 0 {
		return 0, 0, 0, errors.New("the base backup's manifest names no WAL")
	}
	a, b, ok := strings.Cut(m.Ranges[0].Start, "/")
	if !ok {
		return 0, 0, 0, errors.New("the manifest's start LSN is unreadable")
	}
	hi, err1 := strconv.ParseUint(a, 16, 64)
	lo, err2 := strconv.ParseUint(b, 16, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, 0, errors.New("the manifest's start LSN is unreadable")
	}
	return m.Ranges[0].Timeline, hi, lo, nil
}

// walFile is the segment an LSN is in, as Postgres names it.
func walFile(timeline int, hi, lo uint64, segBytes int64) string {
	lsn := hi<<32 | lo
	seg := lsn / uint64(segBytes)
	perID := uint64(0x100000000) / uint64(segBytes)
	return fmt.Sprintf("%08X%08X%08X", timeline, seg/perID, seg%perID)
}

func (p *pitr) base(ctx context.Context) error {
	on, _, _, err := p.archiving(ctx)
	if err != nil {
		return err
	}
	if !on {
		return errors.New("WAL archiving is not on yet: turn it on (and restart Postgres) first, or the backup could not be replayed")
	}
	var spaces int
	if err := p.conn.QueryRow(ctx, "SELECT count(*) FROM pg_tablespace WHERE spcname NOT IN ('pg_default', 'pg_global')").Scan(&spaces); err != nil {
		return err
	}
	if spaces > 0 {
		return errors.New("this server has tablespaces of its own, which Argus's point-in-time backups do not cover yet")
	}
	if err := os.WriteFile(p.dir("keep"), []byte(strconv.Itoa(p.req.Spec.Keep)+"\n"), 0o600); err != nil {
		return err
	}
	bin, err := pgToolMajor("pg_basebackup", p.major)
	if err != nil {
		return err
	}
	started := time.Now().UTC()
	name := started.Format("20060102T150405Z")
	tmp := p.dir("base", "."+name)
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, "--host="+p.req.Socket, "--port="+strconv.Itoa(p.req.Port), "--username="+p.admin(),
		"--pgdata="+tmp, "--format=tar", "--gzip", "--wal-method=none", "--checkpoint=fast", "--no-password", "--verbose")
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		_ = os.RemoveAll(tmp)
		return fmt.Errorf("pg_basebackup: %w: %s", err, lastLine(strings.TrimSpace(stderr.String())))
	}
	tl, hi, lo, err := manifestWALStart(filepath.Join(tmp, "backup_manifest"))
	if err != nil {
		_ = os.RemoveAll(tmp)
		return err
	}
	b := tunnel.PITRBase{Name: name, Started: started.Format(time.RFC3339), Finished: time.Now().UTC().Format(time.RFC3339),
		Bytes: dirBytes(tmp), StartWAL: walFile(tl, hi, lo, p.segBytes)}
	meta, _ := json.Marshal(b)
	if err := os.WriteFile(filepath.Join(tmp, "meta.json"), meta, 0o600); err != nil {
		_ = os.RemoveAll(tmp)
		return err
	}
	if err := os.Rename(tmp, p.dir("base", name)); err != nil {
		_ = os.RemoveAll(tmp)
		return err
	}
	return p.prune()
}

// prune keeps the newest base backups and the WAL they need.
func (p *pitr) prune() error {
	bases := p.bases()
	keep := p.keep()
	if len(bases) <= keep {
		return nil
	}
	for _, b := range bases[:len(bases)-keep] {
		if err := os.RemoveAll(p.dir("base", b.Name)); err != nil {
			return err
		}
	}
	oldest := bases[len(bases)-keep]
	bin, err := pgToolMajor("pg_archivecleanup", p.major)
	if err != nil {
		return nil // the old WAL stays; nothing is lost
	}
	out, err := exec.Command(bin, p.dir("wal"), oldest.StartWAL).CombinedOutput()
	if err != nil {
		return fmt.Errorf("pg_archivecleanup: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// bases is every base backup, oldest first.
func (p *pitr) bases() []tunnel.PITRBase {
	entries, _ := os.ReadDir(p.dir("base"))
	var out []tunnel.PITRBase
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		var b tunnel.PITRBase
		raw, err := os.ReadFile(p.dir("base", e.Name(), "meta.json"))
		if err != nil || json.Unmarshal(raw, &b) != nil {
			continue
		}
		out = append(out, b)
	}
	slices.SortFunc(out, func(a, b tunnel.PITRBase) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// pitrCopyMeta is a copy's meta.json.
type pitrCopyMeta struct {
	Target string `json:"target"`
	Port   int    `json:"port"`
	Base   string `json:"base"`
}

func (p *pitr) restore(ctx context.Context) error {
	target, err := time.Parse(time.RFC3339, p.req.Spec.Target)
	if err != nil {
		return err
	}
	target = target.UTC()
	var from *tunnel.PITRBase
	bases := p.bases()
	for i := range bases {
		if f, err := time.Parse(time.RFC3339, bases[i].Finished); err == nil && !f.After(target) {
			from = &bases[i]
		}
	}
	if from == nil {
		if len(bases) == 0 {
			return errors.New("there is no base backup to restore from yet")
		}
		return errors.New("the earliest moment that can be restored is " + bases[0].Finished)
	}
	name := target.Format("20060102T150405Z") + "-" + strconv.Itoa(p.req.Spec.Port)
	dir := p.dir("copies", name)
	if _, err := os.Stat(dir); err == nil {
		return errors.New("a copy for that moment and port already exists")
	}
	data := filepath.Join(dir, "data")
	if err := os.MkdirAll(data, 0o700); err != nil {
		return err
	}
	fail := func(err error) error {
		_ = os.RemoveAll(dir)
		return err
	}
	if out, err := exec.CommandContext(ctx, "tar", "-xzf", p.dir("base", from.Name, "base.tar.gz"), "-C", data).CombinedOutput(); err != nil {
		return fail(fmt.Errorf("unpacking the base backup: %s", strings.TrimSpace(string(out))))
	}
	// A packaged server keeps its configuration outside the data directory,
	// so the copy gets a minimal one of its own: loopback only, its own
	// port and socket, no archiving into the live server's archive.
	for file, body := range map[string]string{
		"postgresql.conf": "# A point-in-time copy made by Argus.\n",
		"pg_hba.conf":     "local all all peer\nhost all all 127.0.0.1/32 scram-sha-256\n",
		"pg_ident.conf":   "",
	} {
		path := filepath.Join(data, file)
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				return fail(err)
			}
		}
	}
	settings := []string{
		"",
		"# Argus point-in-time copy (" + name + ")",
		"restore_command = " + caduceus.QuoteLiteral("cp '"+p.dir("wal")+"/%f' '%p'"),
		"recovery_target_time = " + caduceus.QuoteLiteral(target.Format("2006-01-02 15:04:05.999999")+"+00"),
		"recovery_target_action = 'promote'",
		"archive_mode = 'off'",
		"archive_command = ''",
		"port = " + strconv.Itoa(p.req.Spec.Port),
		"listen_addresses = '127.0.0.1'",
		"unix_socket_directories = " + caduceus.QuoteLiteral(dir),
		"hba_file = " + caduceus.QuoteLiteral(filepath.Join(data, "pg_hba.conf")),
		"ident_file = " + caduceus.QuoteLiteral(filepath.Join(data, "pg_ident.conf")),
		"",
	}
	f, err := os.OpenFile(filepath.Join(data, "postgresql.auto.conf"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fail(err)
	}
	_, werr := f.WriteString(strings.Join(settings, "\n"))
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return fail(werr)
	}
	if err := os.WriteFile(filepath.Join(data, "recovery.signal"), nil, 0o600); err != nil {
		return fail(err)
	}
	meta, _ := json.Marshal(pitrCopyMeta{Target: target.Format(time.RFC3339), Port: p.req.Spec.Port, Base: from.Name})
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), meta, 0o600); err != nil {
		return fail(err)
	}
	ctl, err := pgToolMajor("pg_ctl", p.major)
	if err != nil {
		return fail(err)
	}
	logf := filepath.Join(dir, "log")
	out, err := exec.CommandContext(ctx, ctl, "-D", data, "-l", logf, "-w", "-t", "900", "start").CombinedOutput()
	if err != nil {
		tail := logTail(logf)
		_ = exec.Command(ctl, "-D", data, "-m", "immediate", "stop").Run()
		return fail(fmt.Errorf("the copy did not start: %s %s", strings.TrimSpace(string(out)), tail))
	}
	// pg_ctl returns once connections are accepted; promotion is when
	// recovery has reached the target.
	deadline := time.Now().Add(15 * time.Minute)
	for {
		if p.copyPromoted(ctx, dir, p.req.Spec.Port) {
			return nil
		}
		if _, err := os.Stat(filepath.Join(data, "postmaster.pid")); err != nil || time.Now().After(deadline) {
			tail := logTail(logf)
			_ = exec.Command(ctl, "-D", data, "-m", "immediate", "stop").Run()
			return fail(errors.New("recovery did not reach " + p.req.Spec.Target + ": " + tail))
		}
		select {
		case <-ctx.Done():
			return fail(ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

func (p *pitr) copyPromoted(ctx context.Context, socket string, port int) bool {
	cfg, err := wire.ParseConfig("dbname=postgres sslmode=disable connect_timeout=3")
	if err != nil {
		return false
	}
	cfg.Host, cfg.Port, cfg.User = socket, uint16(port), p.admin()
	c, err := pgConnectConfig(ctx, cfg)
	if err != nil {
		return false
	}
	defer c.Close(context.WithoutCancel(ctx))
	var rec bool
	return c.QueryRow(ctx, "SELECT pg_is_in_recovery()").Scan(&rec) == nil && !rec
}

func (p *pitr) drop(ctx context.Context) error {
	dir := p.dir("copies", p.req.Spec.Copy)
	if filepath.Dir(dir) != p.dir("copies") {
		return errors.New("not a copy")
	}
	if _, err := os.Stat(dir); err != nil {
		return nil
	}
	data := filepath.Join(dir, "data")
	if _, err := os.Stat(filepath.Join(data, "postmaster.pid")); err == nil {
		ctl, err := pgToolMajor("pg_ctl", p.major)
		if err != nil {
			return err
		}
		if out, err := exec.CommandContext(ctx, ctl, "-D", data, "-m", "fast", "-w", "stop").CombinedOutput(); err != nil {
			return fmt.Errorf("stopping the copy: %s", strings.TrimSpace(string(out)))
		}
	}
	return os.RemoveAll(dir)
}

func (p *pitr) status(ctx context.Context) (tunnel.PGPITR, error) {
	st := tunnel.PGPITR{Supported: true, Keep: p.keep(), Bases: p.bases(), Copies: []tunnel.PITRCopy{}}
	if st.Bases == nil {
		st.Bases = []tunnel.PITRBase{}
	}
	on, pending, other, err := p.archiving(ctx)
	if err != nil {
		return st, err
	}
	st.Archiving, st.Pending, st.Other = on, pending, other
	var last, lastFailed *time.Time
	var lastWAL *string
	if err := p.conn.QueryRow(ctx, "SELECT last_archived_wal, last_archived_time, failed_count, last_failed_time FROM pg_stat_archiver").
		Scan(&lastWAL, &last, &st.Failed, &lastFailed); err != nil {
		return st, err
	}
	if last != nil {
		st.LastArchived = last.UTC().Format(time.RFC3339)
	}
	if lastWAL != nil {
		st.LastArchivedWAL = *lastWAL
	}
	if lastFailed != nil && (last == nil || lastFailed.After(*last)) {
		st.LastFailed = lastFailed.UTC().Format(time.RFC3339)
	}
	st.WALBytes = dirBytes(p.dir("wal"))
	if len(st.Bases) > 0 {
		st.Earliest = st.Bases[0].Finished
		st.Latest = st.LastArchived
	}
	entries, _ := os.ReadDir(p.dir("copies"))
	for _, e := range entries {
		var m pitrCopyMeta
		raw, err := os.ReadFile(p.dir("copies", e.Name(), "meta.json"))
		if err != nil || json.Unmarshal(raw, &m) != nil {
			continue
		}
		c := tunnel.PITRCopy{Name: e.Name(), Target: m.Target, Port: m.Port}
		c.Running = p.copyPromoted(ctx, p.dir("copies", e.Name()), m.Port)
		if !c.Running {
			c.Error = "not running (a copy does not start again after the server reboots); remove it and restore again"
		}
		st.Copies = append(st.Copies, c)
	}
	return st, nil
}

func (p *pitr) postmasterPID() int {
	if p.dataDir == "" {
		return 0
	}
	b, err := os.ReadFile(filepath.Join(p.dataDir, "postmaster.pid"))
	if err != nil {
		return 0
	}
	first, _, _ := strings.Cut(string(b), "\n")
	n, _ := strconv.Atoi(strings.TrimSpace(first))
	return n
}

func dirBytes(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

func logTail(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	return strings.Join(lines[max(0, len(lines)-3):], " / ")
}
