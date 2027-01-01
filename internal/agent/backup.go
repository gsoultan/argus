package agent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Backups, on this server, through the tunnel.

	argus-control ──"backup" stream──▶ this daemon ──pg-backup helper as postgres──▶ pg_dump
	                                        │
	                                        └── encrypts, writes <dir>/<database>/<backup>.argusdump,
	                                            checks it reads back, streams it up if asked

A grant names one job. A dump grant carries the organization's public key and
nothing that could decrypt; the data key exists in this process only between
the first byte and the readability check, and the file on disk is useless to
whoever takes the disk. A restore grant carries the one key for the one
backup it names; the archive is decrypted in memory straight into
pg_restore, and the plaintext touches no disk.

Replacing a database renames the current one and keeps it; see
pgReplaceOp. A restore that fails puts it back.
*/

// BackupService is the tunnel service name.
const BackupService = tunnel.BackupService

// BackupConfig is the backup service.
type BackupConfig struct {
	Verifier *tunnel.GrantVerifier
	Log      *slog.Logger
	// Dir is where backups are kept on this server; root-only.
	Dir string
	// AdminUser, Helper, Spawn and HelperEnv are as for postgres.
	AdminUser string
	Helper    string
	Spawn     SpawnMode
	HelperEnv []string
	// Admin runs pg-admin operations; nil runs the helper as AdminUser.
	Admin func(context.Context, PGAdminRequest) PGAdminResult
	// Tool runs one pg-backup request; nil runs the helper as AdminUser.
	// stderr sees the tool's progress lines.
	Tool func(ctx context.Context, req PGBackupRequest, stdin io.Reader, stdout, stderr io.Writer) error
	// ClickHouseAdminFile is where a ClickHouse backup finds the admin
	// sign-in when the entry names no file; empty is
	// tunnel.ClickHouseAdminFile.
	ClickHouseAdminFile string
	// Units stops and starts the Postgres service for a replica clone; nil
	// is systemctl and /proc.
	Units *pgUnits
	// PGRoot is where pgbouncer.ini is looked for, for a Postgres on another
	// server that this server's PgBouncer sends to (pgremote.go); "" is /.
	PGRoot string

	// leases keeps the cluster lease files and their guards (pgcluster_job.go).
	leases *clusterLeases
}

const (
	backupDirMode   = 0o700
	backupProgress  = 2 * time.Second
	backupExt       = ".argusdump"
	backupStreamTTL = 30 * time.Second
	// uploadStall is how long the control plane may take to take a piece of
	// the upload. It passes the file on as it arrives, so it takes nothing
	// while the destination is away, and it waits ten minutes for that.
	uploadStall = 12 * time.Minute
)

// Backup is the backup service.
func Backup(cfg BackupConfig) TunnelService {
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	if cfg.Dir == "" {
		cfg.Dir = filepath.Join(DefaultStateDir, "backups")
	}
	if cfg.Admin == nil {
		// A Postgres behind this server's PgBouncer, on another server, is
		// reached as a session reaches it: with a password PgBouncer has.
		cfg.Admin = withPooledRemote(cfg.PGRoot, helperAdmin(PostgresConfig{AdminUser: cfg.AdminUser, Helper: cfg.Helper,
			Spawn: cfg.Spawn, HelperEnv: cfg.HelperEnv}))
	}
	if cfg.Tool == nil {
		cfg.Tool = helperTool(cfg)
	}
	if cfg.Units == nil {
		cfg.Units = systemUnits()
	}
	cfg.leases = newClusterLeases(filepath.Join(cfg.Dir, "cluster"), cfg.Admin, cfg.Units, log)
	cfg.leases.resume()
	busy, kept := &serverJobs{}, &unsentDumps{}
	return func(ctx context.Context, call *Call) {
		if call.GrantKeyErr != nil {
			call.Refuse(call.GrantKeyErr.Error())
			return
		}
		g, err := cfg.Verifier.Verify(call.GrantKey, call.Header.Grant)
		if err != nil {
			log.Warn("tunnel: refused a backup job", "error", err)
			call.Refuse(err.Error())
			return
		}
		if !g.ForService(BackupService) || g.Backup == nil {
			log.Warn("tunnel: refused a backup job on a grant for another service",
				"service", g.Service, "for", g.Email)
			call.Refuse(tunnel.ErrGrant{Reason: "it is not for a backup"}.Error())
			return
		}
		if err := g.Backup.Validate(); err != nil {
			call.Refuse(err.Error())
			return
		}
		b := *g.Backup
		// One job per database at a time, whatever the control plane asks;
		// and a test restore, which copies a whole database, runs alone on
		// the server.
		switch b.Job {
		case tunnel.BackupJobDump, tunnel.BackupJobSend, tunnel.BackupJobRestore, tunnel.BackupJobIntegrity:
			if !busy.take(b.DatabaseID) {
				call.Refuse("another backup, restore or test restore is " + tunnel.BackupBusy)
				return
			}
			defer busy.give(b.DatabaseID)
		case tunnel.BackupJobReplicaClone:
			if !busy.takeAlone(b.DatabaseID) {
				call.Refuse("a backup, restore or test restore is " + tunnel.BackupBusy)
				return
			}
			defer busy.give(b.DatabaseID)
		case tunnel.BackupJobTest:
			if !busy.takeAlone(b.DatabaseID) {
				call.Refuse("another backup, restore or test restore is " + tunnel.BackupBusy + "; a test restore runs alone")
				return
			}
			defer busy.give(b.DatabaseID)
		}
		if err := call.AcceptWith(tunnel.Answer{Session: b.BackupID, Direct: true, Shares: true}); err != nil {
			return
		}
		j := &backupJob{cfg: cfg, log: log, g: g, b: b, stream: call.Stream, started: time.Now(), goOn: make(chan struct{}, 1),
			upl: make(chan tunnel.BackupUpload, 1), verdict: make(chan string, 1), gone: make(chan struct{}), unsent: kept}
		res := j.run(ctx)
		if !res.OK {
			log.Warn("tunnel: backup job failed", "job", b.Job, "database", b.Name, "backup", b.BackupID,
				"stage", res.Stage, "error", res.Error, "for", g.Email)
		} else {
			log.Info("tunnel: backup job done", "job", b.Job, "database", b.Name, "backup", b.BackupID,
				"bytes", res.Bytes, "for", g.Email)
		}
		err = j.send(tunnel.FrameBackupResult, tunnel.EncodeBackupMessage(res))
		j.settle(res, err == nil)
		_ = call.Stream.Close()
	}
}

type backupJob struct {
	cfg     BackupConfig
	log     *slog.Logger
	g       tunnel.Grant
	b       tunnel.GrantBackup
	stream  tunnel.Stream
	started time.Time
	wmu     sync.Mutex
	// goOn is signalled when the control plane sends go.
	goOn chan struct{}
	// upl hands the control plane's answers about a direct upload to it
	// (backup_direct.go).
	upl chan tunnel.BackupUpload
	// written is the dump this job shipped, and verdict what the control
	// plane says became of it; gone is closed when the stream ends
	// (backup_resend.go).
	written *unsentDump
	verdict chan string
	gone    chan struct{}
	unsent  *unsentDumps
	// the latest progress, sent on a timer
	pmu   sync.Mutex
	stage string
	det   string
	bytes int64
	// maintP is a maintenance run's latest progress sample (maint.go).
	maintP *tunnel.MaintProgress
	// dumpSeen and chSeen collect the tables a MySQL dump or a ClickHouse
	// backup holds as a test restore loads it (backup_testrestore_engines.go).
	dumpSeen *dumpTables
	chSeen   *[]string
	// moSeen is what a MongoDB backup holds, read before it is restored.
	moSeen *moArchive
}

func (j *backupJob) send(typ byte, p []byte) error {
	ttl := backupStreamTTL
	if typ == tunnel.FrameBackupData {
		ttl = uploadStall
	}
	j.wmu.Lock()
	defer j.wmu.Unlock()
	_ = j.stream.SetDeadline(time.Now().Add(ttl))
	err := tunnel.WriteFrame(j.stream, typ, p)
	_ = j.stream.SetDeadline(time.Time{})
	return err
}

func (j *backupJob) progress(stage, detail string, n int64) {
	j.pmu.Lock()
	if stage != "" {
		j.stage = stage
	}
	if detail != "" {
		j.det = detail
	}
	if n >= 0 {
		j.bytes = n
	}
	j.pmu.Unlock()
}

func (j *backupJob) flushProgress() {
	j.pmu.Lock()
	p := tunnel.BackupProgress{Stage: j.stage, Detail: j.det, Bytes: j.bytes,
		ElapsedMS: time.Since(j.started).Milliseconds(), Maint: j.maintP}
	j.pmu.Unlock()
	_ = j.send(tunnel.FrameBackupProgress, tunnel.EncodeBackupMessage(p))
}

func (j *backupJob) fail(stage string, err error) tunnel.BackupResult {
	return tunnel.BackupResult{Stage: stage, Error: err.Error()}
}

func (j *backupJob) socket() string {
	return socketDir(tunnel.GrantDB{Host: j.b.Host, Port: j.b.Port})
}

func (j *backupJob) localPath(id string) string {
	return filepath.Join(j.cfg.Dir, filepath.Base(j.b.DatabaseID), filepath.Base(id)+backupExt)
}

// run does the job, with a goroutine reading the stream for a cancel and a
// ticker sending progress.
func (j *backupJob) run(ctx context.Context) tunnel.BackupResult {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// What the control plane sends: a cancel, or the archive of a streamed
	// restore. The reader hands data frames to whoever is waiting for them.
	data := make(chan []byte, 8)
	wantEnds := max(1, j.b.StreamedParts())
	go func() {
		ends := 0
		defer close(data)
		if j.gone != nil {
			defer close(j.gone)
		}
		// A download in hand hands its bytes to data too: it is over
		// before data closes.
		var fetching sync.WaitGroup
		defer fetching.Wait()
		fr := tunnel.NewFrameReader(j.stream)
		for {
			typ, p, err := fr.Next()
			if err != nil {
				// A dump goes on without the control plane, which asks for
				// it when the tunnel is back; only its copy needs one.
				if !j.outlives() {
					cancel()
				}
				return
			}
			switch typ {
			case tunnel.FrameBackupRequest:
				var req tunnel.BackupRequest
				if json.Unmarshal(p, &req) == nil && req.Op == "cancel" {
					j.judge("dropped")
					cancel()
					return
				}
				if req.Op == "kept" || req.Op == "dropped" {
					j.judge(req.Op)
				}
				if req.Op == "go" && j.goOn != nil {
					select {
					case j.goOn <- struct{}{}:
					default:
					}
				}
			case tunnel.FrameBackupUpload:
				var m tunnel.BackupUpload
				if json.Unmarshal(p, &m) != nil || j.upl == nil {
					continue
				}
				if m.Op == tunnel.DownloadGet {
					// Beside this reader, which still has to see a cancel.
					fetching.Go(func() { j.fetchDirect(ctx, m, data) })
					continue
				}
				select {
				case j.upl <- m:
				case <-ctx.Done():
					return
				}
			case tunnel.FrameBackupData:
				c := make([]byte, len(p))
				copy(c, p)
				select {
				case data <- c:
				case <-ctx.Done():
					return
				}
			case tunnel.FrameBackupEnd:
				// A chain streams one archive after another, each
				// ending in its own end frame.
				select {
				case data <- nil:
				case <-ctx.Done():
					return
				}
				if ends++; ends >= wantEnds {
					return
				}
			}
		}
	}()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		t := time.NewTicker(backupProgress)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				j.flushProgress()
			case <-stop:
				return
			}
		}
	}()
	if j.b.Job == tunnel.BackupJobHash {
		return j.hashFetched(ctx, data)
	}
	if j.b.Job == tunnel.BackupJobSend {
		return j.resend(ctx)
	}
	if j.b.Job == tunnel.BackupJobRead {
		return j.read(ctx)
	}
	switch j.b.Engine {
	case tunnel.EngineMSSQL:
		return j.msRun(ctx, data)
	case tunnel.EngineMySQL:
		return j.myRun(ctx, data)
	case tunnel.EngineClickHouse:
		return j.chRun(ctx, data)
	case tunnel.EngineMongoDB:
		return j.moRun(ctx, data)
	case tunnel.EngineRedis:
		if j.b.Job == tunnel.BackupJobMaintSurvey {
			return j.rdMaintSurvey(ctx)
		}
		return j.rdMaint(ctx)
	}
	switch j.b.Job {
	case tunnel.BackupJobCatalog:
		return j.catalog(ctx)
	case tunnel.BackupJobObjects:
		res := j.cfg.Admin(ctx, PGAdminRequest{Op: "backup-objects", Database: j.b.Name, Socket: j.socket(), Port: j.b.Port,
			AdminUser: j.b.AdminUser})
		if !res.OK || res.Objects == nil {
			return j.fail("objects", errors.New(res.Error))
		}
		return tunnel.BackupResult{OK: true, Objects: res.Objects}
	case tunnel.BackupJobPrune:
		return j.prune()
	case tunnel.BackupJobDrop, tunnel.BackupJobUndo:
		return j.kept(ctx)
	case tunnel.BackupJobDump:
		return j.dump(ctx)
	case tunnel.BackupJobRestore:
		return j.restore(ctx, data)
	case tunnel.BackupJobTest:
		return j.testRestore(ctx, data)
	case tunnel.BackupJobChecks:
		return j.runChecks(ctx)
	case tunnel.BackupJobDropTest:
		return j.dropTest(ctx, j.b.Kept)
	case tunnel.BackupJobVerify:
		return j.verifyBackup(ctx, data)
	case tunnel.BackupJobIntegrity:
		return j.integrity(ctx)
	case tunnel.BackupJobReplicaPrimary:
		return j.replicaPrimary(ctx)
	case tunnel.BackupJobReplicaClone:
		return j.replicaClone(ctx)
	case tunnel.BackupJobCluster:
		return j.cluster(ctx)
	case tunnel.BackupJobCDC:
		return j.cdc(ctx)
	case tunnel.BackupJobMaint:
		return j.maint(ctx)
	case tunnel.BackupJobMaintSurvey:
		return j.maintSurvey(ctx)
	}
	return j.fail("start", errors.New("unknown job"))
}

func (j *backupJob) catalog(ctx context.Context) tunnel.BackupResult {
	var out, errb bytes.Buffer
	if err := j.cfg.Tool(ctx, PGBackupRequest{Op: "catalog", Socket: j.socket(), Port: j.b.Port, User: j.b.AdminUser}, nil, &out, &errb); err != nil {
		return j.fail("catalog", fmt.Errorf("%s", strings.TrimSpace(lastLine(errb.String())+" "+err.Error())))
	}
	var c tunnel.BackupCatalog
	if err := json.Unmarshal(out.Bytes(), &c); err != nil {
		return j.fail("catalog", errors.New("the helper's answer could not be read"))
	}
	if r := j.cfg.Admin(ctx, PGAdminRequest{Op: "list-databases", Database: "postgres", Socket: j.socket(),
		Port: j.b.Port, AdminUser: j.b.AdminUser}); r.OK {
		c.ServerVersion = r.Version
	}
	if info, err := j.physicalInfo(ctx); err == nil {
		c.ServerMajor, c.SummarizeWAL = info.Major, info.SummarizeWAL
		c.PhysicalWhy = info.Why()
		c.Physical = c.PhysicalWhy == ""
	} else {
		c.PhysicalWhy = "could not ask the server: " + err.Error()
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

// kept drops the copy a replace kept, or puts it back over the restored
// database. Both are pg-admin operations that refuse any other name.
func (j *backupJob) kept(ctx context.Context) tunnel.BackupResult {
	op := "drop-database"
	if j.b.Job == tunnel.BackupJobUndo {
		op = "rollback-replace"
	}
	res := j.cfg.Admin(ctx, PGAdminRequest{Op: op, Database: "postgres", Socket: j.socket(), Port: j.b.Port,
		AdminUser: j.b.AdminUser, Target: j.b.Name, RenameTo: j.b.Kept})
	if op == "drop-database" {
		res = j.cfg.Admin(ctx, PGAdminRequest{Op: op, Database: "postgres", Socket: j.socket(), Port: j.b.Port,
			AdminUser: j.b.AdminUser, Target: j.b.Kept})
	}
	if !res.OK {
		return j.fail(op, errors.New(res.Error))
	}
	return tunnel.BackupResult{OK: true, RenamedTo: j.b.Kept}
}

func (j *backupJob) prune() tunnel.BackupResult {
	var pruned []string
	for _, id := range j.b.Prune {
		_ = os.Remove(j.manifestPath(id))
		p := j.localPath(id)
		if err := os.Remove(p); err == nil {
			pruned = append(pruned, id)
		} else if !errors.Is(err, os.ErrNotExist) {
			return j.fail("prune", fmt.Errorf("could not delete %s: %w", p, err))
		} else {
			pruned = append(pruned, id)
		}
	}
	return tunnel.BackupResult{OK: true, Pruned: pruned}
}

// dump writes the archive, checks it reads back, and streams it up if asked:
// a physical backup of the whole server when the grant asks for one and the
// server can take it, a pg_dump of the one database otherwise.
func (j *backupJob) dump(ctx context.Context) tunnel.BackupResult {
	if j.b.Format == tunnel.BackupFormatPhysical {
		return j.physicalDump(ctx)
	}
	return j.logicalDump(ctx, "")
}

// logicalDump is pg_dump of the database; note says why it is one when a
// physical backup was asked for.
func (j *backupJob) logicalDump(ctx context.Context, note string) tunnel.BackupResult {
	method := ""
	errLines := &progressLines{job: j}
	sel := j.b.Selection
	var plan selectionPlan
	if !sel.Empty() {
		j.progress("starting", "working out what the selection holds", 0)
		res := j.cfg.Admin(ctx, PGAdminRequest{Op: "backup-plan", Database: j.b.Name, Socket: j.socket(), Port: j.b.Port,
			AdminUser: j.b.AdminUser, Selection: sel})
		if !res.OK || res.Plan == nil {
			return j.fail("selection", fmt.Errorf("the selection: %s", res.Error))
		}
		plan = *res.Plan
	}
	verify := j.verify
	var keep []int
	if !sel.Empty() {
		verify = func(ctx context.Context, path string, key []byte) error {
			toc, err := j.readTOC(ctx, path, key, true)
			if err != nil {
				return err
			}
			keep, err = keepList(toc, sel, plan)
			return err
		}
	}
	res := j.writeArchive(ctx, archiveSpec{
		format: "custom",
		compression: func() string {
			method = j.compression(ctx)
			return method
		},
		produce: func(ctx context.Context, w io.Writer) error {
			return j.cfg.Tool(ctx, PGBackupRequest{Op: "dump", Socket: j.socket(), Port: j.b.Port,
				User: j.b.AdminUser, Database: j.b.Name, Method: method, Schemas: plan.dumpSchemas(), All: plan.All, Exclude: plan.Exclude, ExcludeData: plan.ExcludeData}, nil, w, errLines)
		},
		failed: func(err error) error {
			why := strings.TrimSpace(errLines.last)
			if why == "" {
				why = err.Error()
			}
			return fmt.Errorf("pg_dump failed%s: %s", errLines.where(), why)
		},
		verify: verify,
	})
	if !res.OK {
		return res
	}
	res.DumpVersion = errLines.version
	res.Kind, res.Format, res.Note = tunnel.BackupKindFull, tunnel.BackupFormatLogical, note
	if !sel.Empty() {
		res.Selected, res.Keep = true, keep
		res.Note = joinNotes(res.Note, droppedFKNote(plan.DropFKs), alsoOutNote(plan.AlsoOut), goneNote(plan.Gone))
	}
	return j.ship(ctx, res)
}

// droppedFKNote says which foreign keys a selective backup left out.
func droppedFKNote(fks []tunnel.BackupObject) string {
	if len(fks) == 0 {
		return ""
	}
	names := make([]string, 0, len(fks))
	for _, f := range fks {
		table, con, _ := strings.Cut(f.Name, " ")
		names = append(names, con+" on "+f.Schema+"."+table)
	}
	if len(names) > 5 {
		names = append(names[:5], fmt.Sprintf("and %d more", len(fks)-5))
	}
	return "Left out foreign keys to tables or rows not in this backup: " + strings.Join(names, ", ") + "."
}

func joinNotes(notes ...string) string {
	var out []string
	for _, n := range notes {
		if n != "" {
			out = append(out, n)
		}
	}
	return strings.Join(out, " ")
}

// alsoOutNote names the views left out because a table they read was.
func alsoOutNote(objs []tunnel.BackupObject) string {
	if len(objs) == 0 {
		return ""
	}
	return "Also left out, because they read a table that was: " + fewNames(objs) + "."
}

// goneNote names tables asked to be left out that the database no longer has.
func goneNote(objs []tunnel.BackupObject) string {
	if len(objs) == 0 {
		return ""
	}
	return "Asked to leave out tables the database no longer has: " + fewNames(objs) + "."
}

func fewNames(objs []tunnel.BackupObject) string {
	names := make([]string, 0, len(objs))
	for _, o := range objs {
		names = append(names, o.String())
	}
	if len(names) > 5 {
		names = append(names[:5], fmt.Sprintf("and %d more", len(objs)-5))
	}
	return strings.Join(names, ", ")
}

// archiveSpec is how one kind of backup is written: what produces the plain
// stream, what to call a failure, and how to prove the file reads back.
type archiveSpec struct {
	format      string
	compression func() string
	produce     func(ctx context.Context, w io.Writer) error
	failed      func(err error) error
	verify      func(ctx context.Context, path string, key []byte) error
}

// writeArchive encrypts what spec produces into the backup's file, checks it
// reads back, and puts it in place. The result is not yet shipped.
func (j *backupJob) writeArchive(ctx context.Context, spec archiveSpec) tunnel.BackupResult {
	pub, err := tunnel.DecodeBackupPublicKey(j.b.PublicKey)
	if err != nil {
		return j.fail("start", err)
	}
	dir := filepath.Dir(j.localPath(j.b.BackupID))
	if err := os.MkdirAll(dir, backupDirMode); err != nil {
		return j.fail("start", fmt.Errorf("could not make the backup directory: %w", err))
	}
	_ = os.Chmod(j.cfg.Dir, backupDirMode)
	// Room for what the last backup needed, with the disk's reserve still
	// free after it (tunnel.DiskReserve): a full disk stops Postgres too.
	if free, disk := diskSpace(j.cfg.Dir); disk > 0 && tunnel.DiskRoom(free, disk) < j.b.MinFreeBytes {
		return j.fail("start", fmt.Errorf("not enough free space under %s: %s free, and a backup needs about %s while leaving %s free",
			j.cfg.Dir, humanBytes(free), humanBytes(j.b.MinFreeBytes), humanBytes(tunnel.DiskReserve(disk))))
	}
	final := j.localPath(j.b.BackupID)
	tmp := final + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return j.fail("start", fmt.Errorf("could not write under %s: %w", dir, err))
	}
	defer os.Remove(tmp)
	defer f.Close()

	j.progress("starting", "", 0)
	method := spec.compression()
	hasher := sha256.New()
	counting := &countWriter{w: io.MultiWriter(f, hasher), job: j, dir: j.cfg.Dir}
	dw, hdr, err := tunnel.NewDumpWriter(counting, pub, tunnel.DumpHeader{
		BackupID: j.b.BackupID, DatabaseID: j.b.DatabaseID, Organization: j.b.Organization,
		DBName: j.b.Name, Host: j.g.Host, Format: spec.format, Compression: method,
		StartedAt: j.started.UTC(), Reason: j.b.Reason})
	if err != nil {
		return j.fail("start", err)
	}
	// The key is needed once more, to read the file back. Unwrapping with
	// the private half is the control plane's; here it is kept in memory
	// for the length of the check and then dropped.
	key := dw.DataKey()
	dw.Forget()
	defer zero(key)

	pr, pw := io.Pipe()
	toolErr := make(chan error, 1)
	go func() {
		err := spec.produce(ctx, pw)
		_ = pw.CloseWithError(err)
		toolErr <- err
	}()
	_, copyErr := io.Copy(dw, pr)
	_ = pr.Close()
	if err := <-toolErr; err != nil || copyErr != nil {
		if ctx.Err() != nil {
			return j.fail(j.stageNow(), errors.New("cancelled"))
		}
		var full errDiskFull
		if errors.As(copyErr, &full) {
			return j.fail(j.stageNow(), full)
		}
		if err == nil {
			err = copyErr
		}
		return j.fail(j.stageNow(), spec.failed(err))
	}
	if err := dw.Close(); err != nil {
		return j.fail("finishing", err)
	}
	if err := f.Sync(); err != nil {
		return j.fail("finishing", err)
	}
	_ = f.Close()
	sum := hex.EncodeToString(hasher.Sum(nil))
	size := dw.Written

	// Readable: the tools have to parse it back. This is what "verified"
	// means in the console.
	j.progress("verifying", "", size)
	if err := spec.verify(ctx, tmp, key); err != nil {
		return j.fail("verifying", err)
	}
	if err := os.Rename(tmp, final); err != nil {
		return j.fail("finishing", err)
	}
	// The wrap and the ephemeral key travel together; the control plane
	// keeps them as one string and splits them to unwrap.
	return tunnel.BackupResult{OK: true, Bytes: size, SHA256: sum, WrappedKey: hdr.WrappedKey + "." + hdr.Ephemeral,
		KeyID: hdr.KeyID, LocalPath: final, Verified: true, Compression: method}
}

// ship uploads a written backup when its destination asks for it.
func (j *backupJob) ship(ctx context.Context, res tunnel.BackupResult) tunnel.BackupResult {
	if j.written == nil {
		j.written = j.unsentOf(res)
	}
	if j.b.Destination == tunnel.BackupDestServer {
		return res
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if j.gone != nil {
		go func() {
			select {
			case <-j.gone:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	// Straight to where it is kept when this server can reach it: the
	// control plane signs each part's link, or signs in, and keeps the key.
	var from int64
	if j.b.Direct {
		sent, had := j.uploadDirect(ctx, res)
		if sent {
			return j.shipped(res)
		}
		from = had
	}
	if ctx.Err() != nil {
		return j.fail("uploading", errors.New("cancelled"))
	}
	j.progress("uploading", "", 0)
	if err := j.upload(ctx, res.LocalPath, from, res.Bytes); err != nil {
		return j.fail("uploading", err)
	}
	return j.shipped(res)
}

// shipped is a dump whose copy off the server is where it goes.
func (j *backupJob) shipped(res tunnel.BackupResult) tunnel.BackupResult {
	if j.b.Destination == tunnel.BackupDestControl {
		if !j.b.Ack {
			_ = os.Remove(res.LocalPath)
		}
		res.LocalPath = ""
	}
	return res
}

// compression is how this server's pg_dump compresses: zstd where its
// tools can write and read it (the catalog asks them), gzip otherwise or
// when they cannot be asked. gzip at pg_dump's default level is one core
// flat out: on a 2-core server it took a dump 2.5 times as long as zstd,
// which keeps up with Postgres reading the tables.
func (j *backupJob) compression(ctx context.Context) string {
	var out, errb bytes.Buffer
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := j.cfg.Tool(cctx, PGBackupRequest{Op: "catalog", Socket: j.socket(), Port: j.b.Port, User: j.b.AdminUser}, nil, &out, &errb); err != nil {
		return tunnel.CompressionGzip
	}
	var c tunnel.BackupCatalog
	if json.Unmarshal(out.Bytes(), &c) != nil || c.Compression != tunnel.CompressionZstd {
		return tunnel.CompressionGzip
	}
	return tunnel.CompressionZstd
}

func (j *backupJob) stageNow() string {
	j.pmu.Lock()
	defer j.pmu.Unlock()
	if j.stage == "" {
		return "starting"
	}
	return j.stage
}

// verify runs pg_restore --list over the decrypted archive.
func (j *backupJob) verify(ctx context.Context, path string, key []byte) error {
	_, err := j.readTOC(ctx, path, key, false)
	return err
}

// readTOC is the archive's table of contents as pg_restore --list prints
// it, with what each entry depends on when verbose.
func (j *backupJob) readTOC(ctx context.Context, path string, key []byte, verbose bool) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	dr, err := tunnel.NewDumpReader(f, key, j.b.BackupID)
	if err != nil {
		return nil, fmt.Errorf("the file just written does not open: %w", err)
	}
	var toc, errb bytes.Buffer
	if err := j.cfg.Tool(ctx, PGBackupRequest{Op: "toc", Socket: j.socket(), Port: j.b.Port, User: j.b.AdminUser, Verbose: verbose},
		dr, &toc, &errb); err != nil {
		return nil, fmt.Errorf("pg_restore cannot read the archive back: %s", cmp.Or(lastLine(strings.TrimSpace(errb.String())), err.Error()))
	}
	if !bytes.Contains(toc.Bytes(), []byte("Archive created at")) && toc.Len() == 0 {
		return nil, errors.New("pg_restore read an empty table of contents")
	}
	return toc.Bytes(), nil
}

// upload streams the file up the tunnel in BackupDataChunk pieces.
// The first from bytes are there already.
func (j *backupJob) upload(ctx context.Context, path string, from, size int64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return err
	}
	buf := make([]byte, tunnel.BackupDataChunk)
	sent := from
	for {
		if ctx.Err() != nil {
			return errors.New("cancelled")
		}
		n, err := f.Read(buf)
		if n > 0 {
			if werr := j.send(tunnel.FrameBackupData, buf[:n]); werr != nil {
				return fmt.Errorf("the control plane stopped taking the upload: %w", werr)
			}
			sent += int64(n)
			j.progress("uploading", fmt.Sprintf("%s of %s", humanBytes(sent), humanBytes(size)), sent)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
	}
	return j.send(tunnel.FrameBackupEnd, nil)
}

// read sends a backup kept on this server as it is, encrypted. Whoever takes
// it hashes it: reading the file twice would keep a large one waiting.
func (j *backupJob) read(ctx context.Context) tunnel.BackupResult {
	path := j.localPath(j.b.BackupID)
	st, err := os.Stat(path)
	if err != nil {
		return j.fail("reading", fmt.Errorf("the backup's file is not on this server: %w", err))
	}
	if err := j.upload(ctx, path, 0, st.Size()); err != nil {
		return j.fail("reading", err)
	}
	return tunnel.BackupResult{OK: true, Bytes: st.Size()}
}

// restore applies the archive named by the grant: one pg_dump archive, or a
// physical chain put back together beside the live server.
func (j *backupJob) restore(ctx context.Context, data <-chan []byte) tunnel.BackupResult {
	r := j.b.Restore
	src, bad := j.restoreSourceFor(ctx, r.Source, data)
	if bad != nil {
		return *bad
	}
	defer src.cleanup()

	target := r.NewName
	renamed := ""
	if r.Mode == tunnel.RestoreReplace {
		target = j.b.Name
		j.progress("preparing", "ending sessions and renaming "+j.b.Name+" to "+r.RenameTo, -1)
		res := j.cfg.Admin(ctx, PGAdminRequest{Op: "prepare-replace", Database: "postgres", Socket: j.socket(),
			Port: j.b.Port, AdminUser: j.b.AdminUser, Target: j.b.Name, RenameTo: r.RenameTo})
		if !res.OK {
			return j.fail("preparing", errors.New(res.Error))
		}
		renamed = r.RenameTo
	}

	j.progress("restoring", "creating "+target, 0)
	errLines := &progressLines{job: j, restore: true}
	counting := &countReader{r: src.r, job: j}
	err := j.cfg.Tool(ctx, PGBackupRequest{Op: "restore", Socket: j.socket(), Port: j.b.Port, User: j.b.AdminUser, Database: target, Keep: j.b.Keep,
		NoPrivileges: r.NoPrivileges},
		counting, io.Discard, errLines)
	werr := src.wait()
	if ctx.Err() != nil {
		return j.rollback(ctx, renamed, j.fail("restoring", errors.New("cancelled")))
	}
	if werr != nil {
		return j.rollback(ctx, renamed, j.fail("restoring", werr))
	}
	if err != nil {
		// pg_restore exits 1 when it ignored errors it was told to ignore;
		// a database that came up with warnings is a restore, a database
		// that is not there is not.
		if errLines.warnings > 0 && errLines.ignored {
			return tunnel.BackupResult{OK: true, Warnings: errLines.warnings, RenamedTo: renamed, Bytes: counting.n,
				Note: strings.Join(errLines.errs, "; ")}
		}
		return j.rollback(ctx, renamed, j.fail("restoring",
			fmt.Errorf("pg_restore failed%s: %s", errLines.where(), lastLine(strings.TrimSpace(errLines.last)))))
	}
	return tunnel.BackupResult{OK: true, Warnings: errLines.warnings, RenamedTo: renamed, Bytes: counting.n}
}

// archive finds the ciphertext a restore or test reads: on this disk, or
// streamed into a scratch file first so its hash can be checked before a
// byte is restored. A non-nil result is the failure.
func (j *backupJob) archive(ctx context.Context, source string, data <-chan []byte) (string, func(), *tunnel.BackupResult) {
	return j.archivePart(ctx, j.b.BackupID, j.b.SHA256, source, data)
}

// archivePart is archive for one backup of a chain.
func (j *backupJob) archivePart(ctx context.Context, id, sha, source string, data <-chan []byte) (string, func(), *tunnel.BackupResult) {
	path := j.localPath(id)
	cleanup := func() {}
	fail := func(stage string, err error) (string, func(), *tunnel.BackupResult) {
		r := j.fail(stage, err)
		return "", cleanup, &r
	}
	if source == "stream" {
		if err := os.MkdirAll(filepath.Dir(path), backupDirMode); err != nil {
			return fail("start", err)
		}
		path = filepath.Join(filepath.Dir(path), "restore-"+filepath.Base(id)+".part")
		p := path
		cleanup = func() { _ = os.Remove(p) }
		j.progress("receiving", "", 0)
		if err := j.receive(ctx, path, data); err != nil {
			return fail("receiving", err)
		}
	}
	j.progress("verifying", "", -1)
	if sum, err := fileSHA256(path); err != nil {
		return fail("verifying", fmt.Errorf("the backup is not on this server: %w", err))
	} else if sum != sha {
		return fail("verifying", errors.New("the backup's hash is not what the control plane recorded; it was altered or replaced, so it will not be restored"))
	}
	return path, cleanup, nil
}

// rollback puts a replaced database back after a failed restore.
func (j *backupJob) rollback(ctx context.Context, renamed string, res tunnel.BackupResult) tunnel.BackupResult {
	if renamed == "" {
		return res
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	r := j.cfg.Admin(rctx, PGAdminRequest{Op: "rollback-replace", Database: "postgres", Socket: j.socket(),
		Port: j.b.Port, AdminUser: j.b.AdminUser, Target: j.b.Name, RenameTo: renamed})
	if !r.OK {
		res.Error += "; and putting " + renamed + " back as " + j.b.Name + " failed too: " + r.Error +
			" (the copy is still there under " + renamed + ")"
		res.RenamedTo = renamed
		return res
	}
	res.Error += "; " + j.b.Name + " was put back as it was"
	return res
}

// receive writes streamed data frames to path until the end frame.
func (j *backupJob) receive(ctx context.Context, path string, data <-chan []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	var n int64
	for {
		select {
		case <-ctx.Done():
			return errors.New("cancelled")
		case p, ok := <-data:
			if !ok {
				return errors.New("the control plane stopped sending before the end of the archive")
			}
			if p == nil {
				return f.Sync()
			}
			if _, err := f.Write(p); err != nil {
				return err
			}
			n += int64(len(p))
			j.progress("receiving", humanBytes(n), n)
		}
	}
}

// progressLines is the tool's stderr: progress to the job, the last line
// kept for the error.
type progressLines struct {
	job      *backupJob
	restore  bool
	buf      bytes.Buffer
	last     string
	version  string
	table    string
	warnings int
	ignored  bool
	// errs are the first errors pg_restore went on past, for the record.
	errs []string
}

// maxRestoreErrs and maxRestoreErr bound what of pg_restore's errors is kept.
const (
	maxRestoreErrs = 3
	maxRestoreErr  = 300
)

func (p *progressLines) Write(b []byte) (int, error) {
	p.buf.Write(b)
	for {
		i := bytes.IndexByte(p.buf.Bytes(), '\n')
		if i < 0 {
			break
		}
		line := string(p.buf.Next(i + 1))
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		p.last = line
		if p.restore {
			if _, why, ok := strings.Cut(line, "pg_restore: error: "); ok && len(p.errs) < maxRestoreErrs {
				why = strings.TrimPrefix(why, "could not execute query: ")
				p.errs = append(p.errs, strings.ToValidUTF8(why[:min(len(why), maxRestoreErr)], ""))
			}
			if strings.Contains(line, "errors ignored on restore") {
				p.warnings = restoreWarnings(line)
				p.ignored = true
			} else if strings.Contains(line, "processing data for table") || strings.Contains(line, "creating ") {
				if st, det, ok := dumpProgress(strings.TrimPrefix(line, "pg_restore: ")); ok {
					p.job.progress("restoring", det, -1)
					_ = st
				}
			}
			continue
		}
		if st, det, ok := dumpProgress(line); ok {
			if st == "data" {
				p.table = det
			}
			p.job.progress(st, det, -1)
		}
	}
	return len(b), nil
}

func (p *progressLines) where() string {
	if p.table != "" {
		return " while dumping " + p.table
	}
	return ""
}

type countWriter struct {
	w   io.Writer
	n   int64
	job *backupJob
	// dir, when set, is the disk the file is written to: every
	// diskCheckEvery bytes the writer stops if the disk's reserve
	// (tunnel.DiskReserve) is all that is left.
	dir     string
	checked int64
}

// diskSpace is diskSpaceOS; a test stands in a disk.
var diskSpace = diskSpaceOS

// diskCheckEvery is how often a backup looks at the free space it writes to.
const diskCheckEvery = 64 << 20

// errDiskFull stops a backup before it fills its disk.
type errDiskFull struct{ dir, free, reserve string }

func (e errDiskFull) Error() string {
	return "stopped before the disk under " + e.dir + " filled up: " + e.free + " free, and Argus leaves " + e.reserve +
		" free. Free some space, or keep backups elsewhere, then try again"
}

func (c *countWriter) Write(p []byte) (int, error) {
	if c.dir != "" && c.n-c.checked >= diskCheckEvery {
		c.checked = c.n
		if free, disk := diskSpace(c.dir); disk > 0 && free-int64(len(p)) < tunnel.DiskReserve(disk) {
			return 0, errDiskFull{c.dir, humanBytes(free), humanBytes(tunnel.DiskReserve(disk))}
		}
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	c.job.progress("", "", c.n)
	return n, err
}

type countReader struct {
	r   io.Reader
	n   int64
	job *backupJob
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	c.job.progress("", "", c.n)
	return n, err
}

func zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GB", float64(n)/float64(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/float64(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/float64(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
