package control

import (
	"context"
	"crypto/ecdh"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gsoultan/argus/internal/storage"
	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Running a backup or a restore: open a "backup" stream to the database's
agent on a grant signed for exactly that job, follow its progress onto the
row, store what it streams up, and write the audit events.

	RunBackup ──▶ grant {dump, public key} ──▶ agent ──▶ 'p' progress, 'd' chunks, 'z' result
	RunRestore ─▶ grant {restore, data key, hash} ──▶ agent ──▶ ('d' chunks down, when streamed) ──▶ 'z'

The organization's backup key pair is derived from the grant key's seed, so
nothing new is stored or configured; the public half goes in every dump
grant, the private half unwraps a backup's data key for a restore grant and
nowhere else.
*/

const (
	// backupOpenWait is how long an agent gets to accept a job.
	backupOpenWait = 20 * time.Second
	// backupStaleAfter marks a running job the agent stopped reporting.
	backupStaleAfter = 10 * time.Minute
	// backupKeepReplaced is how long a replaced database is kept.
	backupKeepReplaced = 24 * time.Hour
	// backupMissedWindow: a schedule more than this late is a miss, not a
	// late run.
	backupMissedWindow = 6 * time.Hour
	backupMissAlertAt  = 3
	restoreApprovalMin = 30
)

// backupJobs tracks running jobs so they can be cancelled.
type backupJobs struct {
	mu   sync.Mutex
	stop map[string]context.CancelFunc
	// lost are the ones the sweep gave up on rather than a person.
	lost map[string]bool
	// clearing is held while unfinished copies are removed.
	clearing sync.Mutex
}

func (j *backupJobs) add(id string, cancel context.CancelFunc) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.stop == nil {
		j.stop = map[string]context.CancelFunc{}
	}
	j.stop[id] = cancel
}

func (j *backupJobs) remove(id string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	delete(j.stop, id)
	delete(j.lost, id)
}

// lose ends a job whose agent stopped reporting; false is no such job here.
func (j *backupJobs) lose(id string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	c, ok := j.stop[id]
	if ok {
		if j.lost == nil {
			j.lost = map[string]bool{}
		}
		j.lost[id] = true
		c()
	}
	return ok
}

// why is what a job that was stopped says of it.
func (j *backupJobs) why(id string) string {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.lost[id] {
		return "the agent stopped reporting on this backup"
	}
	return "cancelled"
}

func (j *backupJobs) cancel(id string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	c, ok := j.stop[id]
	if ok {
		c()
	}
	return ok
}

// backupKeyFor is the organization's backup key pair.
func (a *API) backupKeyFor(ctx context.Context) (*ecdh.PrivateKey, error) {
	if a.Tunnels == nil || a.Tunnels.GrantKey == nil {
		return nil, errors.New("this control plane cannot run backups through agents: set signing_secret")
	}
	return tunnel.DeriveBackupKey(hex.EncodeToString(a.Tunnels.GrantKey.Seed()), tenantIDOf(ctx))
}

// backupGrant signs a grant for one job on db's server.
func (a *API) backupGrant(ctx context.Context, email string, db Database, b tunnel.GrantBackup) (string, tunnel.Grant, error) {
	b.DatabaseID, b.Name, b.Host, b.Port, b.AdminUser = db.ID, db.Name, db.Host, db.Port, db.AdminUser
	switch db.Engine {
	case tunnel.EngineMSSQL, tunnel.EngineMySQL, tunnel.EngineMongoDB, tunnel.EngineClickHouse, tunnel.EngineRedis:
		// SQL Server, MySQL, MongoDB, ClickHouse and Redis sign in with an admin, option or
		// config file (or MySQL's root over its socket), not as an OS account.
		b.Engine, b.ConfigPath, b.AdminUser = db.Engine, db.ConfigPath, ""
	}
	b.Organization = tenantIDOf(ctx)
	g := tunnel.NewGrant(email, db.agent(), "backup", "")
	g.Service = tunnel.BackupService
	g.Backup = &b
	tok, err := tunnel.SignGrant(a.Tunnels.grantKeyFor(ctx), g)
	return tok, g, err
}

// openBackupStream opens the job on the agent.
func (a *API) openBackupStream(ctx context.Context, db Database, grant string) (tunnel.Stream, tunnel.Answer, error) {
	octx, cancel := context.WithTimeout(ctx, backupOpenWait)
	defer cancel()
	st, ans, err := a.agentOpener()(octx, db.agent(), tunnel.Header{Service: tunnel.BackupService, Grant: grant})
	switch {
	case errors.Is(err, ErrNoTunnel):
		return nil, ans, fmt.Errorf("the agent on %s is not connected, so nothing can run there", db.Hostname)
	case tunnel.IsRefused(err):
		return nil, ans, fmt.Errorf("the agent on %s refused the job: %s", db.Hostname, ans.Error)
	case err != nil:
		return nil, ans, agentUnreachableErr(db.Hostname, err)
	}
	if ans.Direct {
		st = directStream{st, ans.Shares, db.Hostname}
	}
	return st, ans, nil
}

// backupFrames reads a job's stream until its result. onProgress and onData
// see what arrives; a nil onData refuses data.
func backupFrames(st tunnel.Stream, onProgress func(tunnel.BackupProgress), onData func([]byte) error) (tunnel.BackupResult, error) {
	return backupFramesWith(st, onProgress, onData, nil)
}

// backupFramesWith is backupFrames with onUpload answering a direct
// upload's messages (backup_direct.go); nil ignores them, as an agent that
// was not offered one never sends them.
func backupFramesWith(st tunnel.Stream, onProgress func(tunnel.BackupProgress), onData func([]byte) error,
	onUpload func([]byte) error) (tunnel.BackupResult, error) {
	fr := tunnel.NewFrameReader(st)
	for {
		typ, p, err := fr.Next()
		if err != nil {
			return tunnel.BackupResult{}, agentLost{err}
		}
		switch typ {
		case tunnel.FrameBackupProgress:
			var pr tunnel.BackupProgress
			if json.Unmarshal(p, &pr) == nil && onProgress != nil {
				onProgress(pr)
			}
		case tunnel.FrameBackupUpload:
			if onUpload != nil {
				if err := onUpload(p); err != nil {
					return tunnel.BackupResult{}, err
				}
			}
		case tunnel.FrameBackupData:
			if onData == nil {
				return tunnel.BackupResult{}, errors.New("the agent sent data this job did not ask for")
			}
			if err := onData(p); err != nil {
				return tunnel.BackupResult{}, err
			}
		case tunnel.FrameBackupEnd:
			if onData != nil {
				if err := onData(nil); err != nil {
					return tunnel.BackupResult{}, err
				}
			}
		case tunnel.FrameBackupResult:
			var res tunnel.BackupResult
			if err := json.Unmarshal(p, &res); err != nil {
				return res, errors.New("the agent's result could not be read")
			}
			return res, nil
		}
	}
}

// cancelOnDone sends a cancel to the agent when ctx ends before the job.
func cancelOnDone(ctx context.Context, st tunnel.Stream, wmu *sync.Mutex) func() {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			wmu.Lock()
			_ = tunnel.WriteFrame(st, tunnel.FrameBackupRequest, tunnel.EncodeBackupMessage(tunnel.BackupRequest{Op: "cancel"}))
			wmu.Unlock()
		case <-done:
		}
	}()
	return func() { close(done) }
}

// RunBackup takes a backup of db now, as by (an email or schedule:<id>).
// It returns when the job has ended; callers that do not want to wait run
// it in a goroutine. The row is created before it returns an error, so the
// console always sees why.
func (a *API) RunBackup(ctx context.Context, db Database, by, reason, destination string) (DatabaseBackup, error) {
	return a.RunBackupPlan(ctx, db, by, reason, destination, BackupPlan{})
}

// planBackup settles what a backup will be before it starts: what an
// incremental or differential builds on, or a full when there is nothing
// to build on yet. Postgres, SQL Server, MySQL and MariaDB have chains;
// anything else takes full backups only.
func (a *API) planBackup(ctx context.Context, db Database, plan BackupPlan) BackupPlan {
	if !engineChains(db.Engine) {
		return BackupPlan{Kind: tunnel.BackupKindFull, Format: tunnel.BackupFormatLogical}
	}
	plan = plan.normalFor(db.Engine)
	if plan.Kind == tunnel.BackupKindFull {
		plan.BaseID = ""
		return plan
	}
	chain := tunnel.ChainFormat(db.Engine)
	base, err := a.store.BackupBase(ctx, db.ID, plan.Kind, chain)
	if err != nil || base == "" {
		note := "There was no whole-server full backup to build on yet, so this is a full backup"
		if db.Engine == tunnel.EngineMSSQL {
			note = "There was no full backup in SQL Server's backup chain to build on yet, so this is a full backup"
		}
		if db.Engine == tunnel.EngineMySQL {
			note = "There was no full backup with a binary log position to build on yet, so this is a full backup"
		}
		return BackupPlan{Kind: tunnel.BackupKindFull, Format: chain, Note: note}
	}
	plan.BaseID = base
	return plan
}

// RunBackupPlan is RunBackup of the kind plan asks for.
func (a *API) RunBackupPlan(ctx context.Context, db Database, by, reason, destination string, plan BackupPlan) (DatabaseBackup, error) {
	priv, err := a.backupKeyFor(ctx)
	if err != nil {
		return DatabaseBackup{}, err
	}
	if destination == "" {
		destination = tunnel.BackupDestServer
	}
	if destination == tunnel.BackupDestServer {
		plan.Target = ""
	}
	// A backup never waits behind a test restore.
	a.makeWayForBackup(ctx, db)
	target, sel, name := plan.Target, plan.Selection, plan.NamePattern
	plan = a.planBackup(ctx, db, plan)
	plan.Target, plan.NamePattern = target, name
	if !sel.Empty() {
		if !selectable(db.Engine, plan) {
			return DatabaseBackup{}, ErrInvalidDatabase{errNotSelectable}
		}
		if err := sel.Validate(); err != nil {
			return DatabaseBackup{}, ErrInvalidDatabase{err.Error()}
		}
		plan.Selection = sel.Normal()
	}
	row, err := a.store.StartBackupPlan(ctx, db.ID, by, reason, destination, plan)
	if err != nil {
		return row, err
	}
	a.auditDB(ctx, "db.backup_started", "notice", by, db.Hostname,
		fmt.Sprintf("Backup %s of %s started (%s)%s.", row.ID, db.Name, a.describeWhere(ctx, plan, destination), reasonSuffix(reason)))

	// Where the copy off the server goes is opened before anything runs,
	// so a destination that is gone or unreadable fails the backup at the
	// start rather than after the dump, with the row saying why.
	var files backupFiles
	var direct *directUpload
	if destination != tunnel.BackupDestServer {
		f, done, err := a.backupFilesFor(ctx, plan.Target)
		if err != nil {
			return a.finishBackup(ctx, db, row, tunnel.BackupResult{Stage: "start", Error: err.Error()}, "", "")
		}
		defer done()
		files = f
		up, _ := canSendDirect(f)
		direct = &directUpload{a: a, ctx: ctx, up: up, share: a.shareSignIns(ctx, f, db.Hostname, by, row.ID), files: f, db: db, row: row}
	}

	// What came before sizes the free-space check: the last of the same
	// kind, or the last of any when there is none.
	var minFree, anyFree int64
	if last, err := a.store.Backups(ctx, db.ID, 50); err == nil {
		for _, b := range last {
			if b.State != "done" || b.Bytes <= 0 {
				continue
			}
			if anyFree == 0 {
				anyFree = b.Bytes + b.Bytes/5
			}
			if b.Kind == plan.Kind && b.Format == plan.Format {
				minFree = b.Bytes + b.Bytes/5
				break
			}
		}
	}
	if minFree == 0 {
		minFree = anyFree
	}
	if minFree == 0 {
		minFree = 1 << 30
	}
	gb := tunnel.GrantBackup{Job: tunnel.BackupJobDump, BackupID: row.ID,
		Destination: destination, PublicKey: tunnel.EncodeBackupPublicKey(priv.PublicKey()), Reason: reason,
		MinFreeBytes: minFree, Selection: plan.Selection, Direct: direct != nil, Ack: true}
	if tunnel.Chained(plan.Format) || plan.Kind != tunnel.BackupKindFull {
		gb.Kind, gb.Format, gb.BaseID, gb.Summaries = plan.Kind, plan.Format, plan.BaseID, true
		if db.Engine == tunnel.EngineMSSQL {
			// The FULL recovery model is a bigger change than a reload:
			// only when log backups are wanted.
			s, _ := a.store.BackupSchedule(ctx, db.ID)
			gb.Summaries = plan.Kind == tunnel.BackupKindIncremental || (s.Enabled && s.TakesLog())
		}
	}
	grant, _, err := a.backupGrant(ctx, by, db, gb)
	if err != nil {
		return a.finishBackup(ctx, db, row, tunnel.BackupResult{Stage: "start", Error: "could not sign the job's grant"}, "", "")
	}
	jctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a.jobs.add(row.ID, cancel)
	defer a.jobs.remove(row.ID)

	st, ans, err := a.openBackupStream(jctx, db, grant)
	if err != nil {
		return a.finishBackup(ctx, db, row, tunnel.BackupResult{Stage: "start", Error: err.Error()}, "", "")
	}
	var wmu sync.Mutex
	stop := cancelOnDone(jctx, st, &wmu)
	defer func() {
		stop()
		_ = st.Close()
	}()
	// The agent keeps the file it wrote until it hears what became of it.
	row.told = func(kept bool) {
		op := "dropped"
		if kept {
			op = "kept"
		}
		wmu.Lock()
		defer wmu.Unlock()
		_ = st.SetDeadline(time.Now().Add(30 * time.Second))
		_ = tunnel.WriteFrame(st, tunnel.FrameBackupRequest, tunnel.EncodeBackupMessage(tunnel.BackupRequest{Op: op}))
	}

	// The copy, when there is one: straight from the server to the bucket
	// when it can reach it (backup_direct.go), else passed on to where it
	// is kept as it arrives (backup_stream.go).
	copied := &streamedCopy{a: a, ctx: jctx, files: files, db: db, row: row}
	defer copied.drop()
	storageKey := ""
	onUpload := func([]byte) error { return errors.New("the agent sent an upload message this job did not ask for") }
	if direct != nil {
		direct.st, direct.wmu, direct.ctx, direct.copied = st, &wmu, jctx, copied
		defer direct.abandon()
		onUpload = direct.handle
	}
	onProgress := func(p tunnel.BackupProgress) {
		_ = a.store.BackupProgress(ctx, row.ID, p.Stage, p.Detail, p.Bytes)
	}
	onData := func(p []byte) error {
		if destination == tunnel.BackupDestServer {
			return errors.New("the agent sent data for a backup that stays on the server")
		}
		if copied.up == nil {
			copied.key, copied.size, copied.row.Kind = direct.key, direct.size, direct.row.Kind
			// Said while it runs, not only once it is over.
			if why := copied.relayNote(direct); why != "" {
				if err := a.store.SetBackupNote(ctx, row.ID, why); err != nil {
					a.log.Warn("backup: could not say why it goes through the control plane", "backup", row.ID, "error", err)
				}
			}
		}
		return copied.write(p)
	}
	res, err := backupFramesWith(st, onProgress, onData, onUpload)
	for range maxResends {
		if _, lost := errors.AsType[agentLost](err); !lost || !ans.Shares || jctx.Err() != nil {
			break
		}
		a.log.Warn("backup: the agent's connection dropped; waiting for it to be back", "backup", row.ID, "error", err)
		if direct != nil && !direct.stored {
			direct.abandon()
		}
		stop()
		stop = func() {}
		_ = st.Close()
		again, rerr := a.reopenForSend(jctx, db, by, gb, copied.n)
		if rerr != nil {
			err = fmt.Errorf("%w; %w", err, rerr)
			break
		}
		st, stop = again, cancelOnDone(jctx, again, &wmu)
		if direct != nil {
			direct.st = again
		}
		res, err = backupFramesWith(st, onProgress, onData, onUpload)
	}
	if err != nil {
		res = tunnel.BackupResult{Stage: "uploading", Error: err.Error()}
		if jctx.Err() != nil {
			res.Error = a.jobs.why(row.ID)
		}
	}
	// An agent from before selective backups dumps the whole database
	// and does not say it honoured the selection: that is not the backup
	// that was asked for.
	if res.OK && !plan.Selection.Empty() && !res.Selected {
		res = tunnel.BackupResult{Stage: "selection", Error: "the agent on " + db.Hostname +
			" cannot back up part of a database; update it to the latest agent and try again"}
	}
	sentFrom := ""
	if res.OK && direct != nil && direct.stored {
		if !direct.matches(res) {
			res = tunnel.BackupResult{Stage: "uploading", Error: "the file the server uploaded is not the one it reports writing"}
		} else {
			storageKey, sentFrom, direct.kept = direct.key, sentFromServer, true
		}
	} else if res.OK && destination != tunnel.BackupDestServer {
		if err := copied.keep(res); err != nil {
			res = tunnel.BackupResult{Stage: "uploading", Error: err.Error()}
			if jctx.Err() != nil {
				res.Error = a.jobs.why(row.ID)
			}
		} else {
			storageKey, sentFrom, copied.kept = copied.up.Key(), sentFromControl, true
			for _, note := range []string{copied.relayNote(direct), copied.kindNote(res.Kind)} {
				if note != "" {
					res.Note = joinNote(res.Note, note)
				}
			}
		}
	}
	if res.OK && sentFrom != "" {
		if err := a.store.SetBackupSentFrom(ctx, row.ID, sentFrom); err != nil {
			a.log.Warn("backup: could not record how the copy was sent", "backup", row.ID, "error", err)
		}
	}
	out, err := a.finishBackup(ctx, db, row, res, storageKey, res.ServerVersion)
	if storageKey != "" && out.State == "done" {
		_ = a.store.SetBackupUnfinished(context.WithoutCancel(ctx), row.ID, "")
	}
	return out, err
}

// spoolCheckEvery is how often an upload looks at the free space it spools to.
const spoolCheckEvery = 64 << 20

// spoolRoom refuses the next n bytes of an upload when they would leave the
// spool's disk with less than Argus's reserve (tunnel.DiskReserve) free.
func spoolRoom(dir string, n int64) error {
	size, free, ok := statfs(dir)
	if !ok || size == 0 {
		return nil
	}
	reserve := tunnel.DiskReserve(int64(size))
	if int64(free)-n < reserve {
		return fmt.Errorf("stopped before the control plane's disk under %s filled up: %s free, and Argus leaves %s free. Free some space there, then try again",
			dir, humanSize(int64(free)), humanSize(reserve))
	}
	return nil
}

// joinNote adds more to a backup's note.
func joinNote(note, more string) string {
	if note == "" {
		return more
	}
	return strings.TrimRight(note, ". ") + ". " + more
}

// describeWhere is describePlan with a destination named.
func (a *API) describeWhere(ctx context.Context, p BackupPlan, destination string) string {
	out := describePlan(p, destination)
	switch {
	case p.Selection.Except():
		out += ", " + p.Selection.Describe()
	case !p.Selection.Empty():
		out += ", only " + p.Selection.Describe()
	}
	if destination != tunnel.BackupDestServer && p.Target != "" {
		out += " to " + a.targetName(ctx, p.Target)
	}
	if p.NamePattern != nil && destination != tunnel.BackupDestServer {
		out += ", named " + describeNamePattern(*p.NamePattern)
	}
	return out
}

// describePlan is a backup's kind in the audit log's words.
func describePlan(p BackupPlan, destination string) string {
	p = p.normal()
	out := p.Kind
	switch p.Format {
	case tunnel.BackupFormatPhysical:
		out += ", whole server"
	case tunnel.BackupFormatNative:
		out += ", in SQL Server's backup chain"
	}
	if tunnel.Chained(p.Format) && p.BaseID != "" {
		out += ", on backup " + p.BaseID
	}
	if destination != "" {
		out += ", " + destination
	}
	return out
}

func reasonSuffix(reason string) string {
	if reason == "" {
		return ""
	}
	return ": " + reason
}

// finishBackup writes the outcome, the audit event, and applies retention
// after a success.
func (a *API) finishBackup(ctx context.Context, db Database, row DatabaseBackup, res tunnel.BackupResult, storageKey, serverVersion string) (DatabaseBackup, error) {
	out, err := a.store.FinishBackup(ctx, row.ID, res, storageKey, serverVersion)
	if err != nil {
		a.log.Error("backup: could not record the outcome", "backup", row.ID, "error", err)
		return row, err
	}
	if row.told != nil {
		row.told(res.OK)
	}
	if res.OK {
		where := map[string]string{tunnel.BackupDestServer: "on the server", tunnel.BackupDestControl: "in " + a.targetName(ctx, row.TargetID),
			tunnel.BackupDestBoth: "on the server and in " + a.targetName(ctx, row.TargetID)}[row.Destination]
		switch out.SentFrom {
		case sentFromServer:
			where += ", uploaded straight from " + db.Hostname
		case sentFromControl:
			if row.TargetID != "" {
				where += ", uploaded by the control plane"
			}
		}
		switch {
		case res.SummariesOn && db.Engine == tunnel.EngineMSSQL:
			a.auditDB(ctx, "db.backup_recovery_full", "notice", row.StartedBy, db.Hostname,
				fmt.Sprintf("%s on %s put in the FULL recovery model (it was SIMPLE), so its log can be backed up as incremental backups from backup %s on.",
					db.Name, db.Hostname, row.ID))
		case res.SummariesOn:
			a.auditDB(ctx, "db.backup_summaries_on", "notice", row.StartedBy, db.Hostname,
				fmt.Sprintf("WAL summaries turned on for the Postgres on %s (summarize_wal = on, a reload, no restart), so incremental and differential backups can build on backup %s.",
					db.Hostname, row.ID))
		}
		what := ""
		if out.Kind != tunnel.BackupKindFull || tunnel.Chained(out.Format) {
			what = " (" + describePlan(BackupPlan{Kind: out.Kind, Format: out.Format}, "") + ")"
		}
		if out.Note != "" {
			what += " " + out.Note + "."
		}
		a.auditDB(ctx, "db.backup_finished", "notice", row.StartedBy, db.Hostname,
			fmt.Sprintf("Backup %s of %s finished%s: %d bytes, sha256 %s, %s, encrypted to key %s, readable: %v.",
				row.ID, db.Name, what, res.Bytes, res.SHA256, where, res.KeyID, res.Verified))
		a.applyRetention(ctx, db)
		a.afterScheduledBackup(ctx, db, row, true, "")
		return out, nil
	}
	a.auditDB(ctx, "db.backup_failed", "warn", row.StartedBy, db.Hostname,
		fmt.Sprintf("Backup %s of %s failed while %s: %s", row.ID, db.Name, res.Stage, res.Error))
	a.afterFailedBackup(ctx, db, row, res)
	return out, errors.New(res.Error)
}

// afterFailedBackup puts a scheduled backup that was lost on the way up for
// another try, or counts it as one that produced nothing.
func (a *API) afterFailedBackup(ctx context.Context, db Database, row DatabaseBackup, res tunnel.BackupResult) {
	if row.StartedBy == "schedule:"+db.ID && worthRetrying(res) {
		at, err := a.store.RetryBackup(ctx, db.ID, row.Kind)
		if err != nil {
			a.log.Warn("backup: could not plan another try", "database", db.ID, "error", err)
		}
		if err == nil && !at.IsZero() {
			a.auditDB(ctx, "db.backup_retry", "notice", row.StartedBy, db.Hostname,
				fmt.Sprintf("The scheduled backup of %s will be tried again at %s.", db.Name, at.UTC().Format("15:04 UTC")))
			return
		}
	}
	a.afterScheduledBackup(ctx, db, row, false, res.Error)
}

// afterScheduledBackup counts a scheduled run's outcome toward the "in a
// row" alert, which a run that starts and fails reaches as surely as one
// that never starts; and queues the test restore that follows each
// backup, when the schedule says so.
func (a *API) afterScheduledBackup(ctx context.Context, db Database, row DatabaseBackup, ok bool, why string) {
	if row.StartedBy != "schedule:"+db.ID {
		return
	}
	misses, err := a.store.CountScheduledOutcome(ctx, db.ID, ok)
	if err != nil {
		return
	}
	if !ok && misses == backupMissAlertAt {
		a.alertBackup(ctx, db, "critical", fmt.Sprintf("%d scheduled backups of %s failed in a row", misses, db.Name),
			"The last on "+db.Hostname+": "+why)
	}
	if ok {
		if s, err := a.store.BackupSchedule(ctx, db.ID); err == nil && s.TestEvery == "after" {
			// A minute on, so the agent has freed the database's slot;
			// the sweep starts it.
			t := time.Now().Add(time.Minute)
			_ = a.store.SetTestNext(ctx, db.ID, &t)
		}
	}
}

// applyRetention deletes what the schedule no longer keeps, each deletion
// its own audit event.
func (a *API) applyRetention(ctx context.Context, db Database) {
	sched, err := a.store.BackupSchedule(ctx, db.ID)
	if err != nil || !sched.Exists {
		return
	}
	old, err := a.store.RetentionCandidates(ctx, db.ID, sched.KeepLast, sched.KeepDays)
	if err != nil {
		a.log.Error("backup: retention query failed", "database", db.ID, "error", err)
		return
	}
	for _, b := range old {
		if err := a.deleteBackup(ctx, db, b, "schedule:"+db.ID, "retention"); err != nil {
			a.log.Warn("backup: retention could not delete", "backup", b.ID, "error", err)
		}
	}
}

// deleteBackup removes a backup's files wherever they are and marks the row.
func (a *API) deleteBackup(ctx context.Context, db Database, b DatabaseBackup, by, why string) error {
	if b.State == "running" {
		return ErrBackupRunning
	}
	if b.storageKey != "" {
		files, done, err := a.backupFilesFor(ctx, b.TargetID)
		if err != nil {
			return fmt.Errorf("could not delete the stored copy: %w", err)
		}
		err = files.Delete(ctx, b.storageKey)
		done()
		if err != nil {
			return fmt.Errorf("could not delete the stored copy: %w", err)
		}
	}
	if b.localPath != "" {
		grant, _, err := a.backupGrant(ctx, by, db, tunnel.GrantBackup{Job: tunnel.BackupJobPrune, Prune: []string{b.ID}})
		if err != nil {
			return err
		}
		st, _, err := a.openBackupStream(ctx, db, grant)
		if err != nil {
			return fmt.Errorf("the server's copy could not be deleted: %w", err)
		}
		res, err := backupFrames(st, nil, nil)
		_ = st.Close()
		if err != nil {
			return err
		}
		if !res.OK {
			return errors.New(res.Error)
		}
	}
	if err := a.store.MarkBackupDeleted(ctx, b.ID); err != nil {
		return err
	}
	a.auditDB(ctx, "db.backup_deleted", "notice", by, db.Hostname,
		fmt.Sprintf("Backup %s of %s (%d bytes, taken %s) deleted: %s.", b.ID, db.Name, b.Bytes,
			b.StartedAt.UTC().Format(time.RFC3339), why))
	return nil
}

// Catalog asks the server what it can do.
func (a *API) backupCatalog(ctx context.Context, email string, db Database) (*tunnel.BackupCatalog, error) {
	grant, _, err := a.backupGrant(ctx, email, db, tunnel.GrantBackup{Job: tunnel.BackupJobCatalog})
	if err != nil {
		return nil, err
	}
	st, _, err := a.openBackupStream(ctx, db, grant)
	if err != nil {
		return nil, err
	}
	defer st.Close()
	res, err := backupFrames(st, nil, nil)
	if err != nil {
		return nil, err
	}
	if !res.OK {
		return nil, errors.New(res.Error)
	}
	return res.Catalog, nil
}

// RunRestore applies backup b to db as restore r describes. The restore row
// exists already (pending or running); this moves it to running and on.
func (a *API) RunRestore(ctx context.Context, db Database, b DatabaseBackup, r DatabaseRestore, approvalID string) (DatabaseRestore, error) {
	if _, err := a.backupKeyFor(ctx); err != nil {
		return r, err
	}
	// on is the server it runs on: the backup's own, or the one asked for.
	on := db
	fail := func(stage, why string) (DatabaseRestore, error) {
		out, _ := a.store.FinishRestore(ctx, r.ID, tunnel.BackupResult{Stage: stage, Error: why}, 0, "")
		a.auditDB(ctx, "db.restore_failed", "warn", r.RequestedBy, on.Hostname,
			fmt.Sprintf("Restore %s of %s from backup %s failed while %s: %s", r.ID, db.Name, b.ID, stage, why))
		return out, errors.New(why)
	}
	if b.State != "done" || (b.storageKey == "" && b.localPath == "") {
		return fail("start", "this backup is not available to restore from")
	}
	// A restore onto another server runs there, and reads the backup from
	// the control plane: its own server's copy is not on that disk.
	if r.TargetDatabaseID != nil {
		t, err := a.store.Database(ctx, *r.TargetDatabaseID)
		if err != nil {
			return fail("start", "the database the restore was to go beside is no longer in Argus")
		}
		if why := remoteRestoreRule(db, b); why != "" {
			return fail("start", why)
		}
		on = t
	}
	_ = a.store.SetRestoreState(ctx, r.ID, "running", "starting", "")
	a.auditDB(ctx, "db.restore_started", "notice", r.RequestedBy, on.Hostname,
		fmt.Sprintf("Restore %s of %s from backup %s (taken %s) started: %s%s.", r.ID, db.Name, b.ID,
			b.StartedAt.UTC().Format(time.RFC3339), describeRestore(r, on), reasonSuffix(r.Reason)))

	gb := tunnel.GrantBackup{Job: tunnel.BackupJobRestore, BackupID: b.ID, Reason: r.Reason}
	source, stream, err := a.readGrantFor(ctx, b, &gb, !sameServer(on, db))
	if err != nil {
		return fail("start", err.Error())
	}
	gr := tunnel.GrantRestore{Mode: r.Mode, NewName: r.NewName, Source: source, ApprovalID: approvalID}
	// Roles are the server's, not the database's: a dump made on another
	// server has GRANTs to roles that need not be here. A replace keeps
	// them, since the database's applications may rest on them.
	gr.NoPrivileges = r.Mode == tunnel.RestoreNew && (on.ID != db.ID || b.UploadedName != "")
	if r.StopAt != nil {
		gr.StopAt = r.StopAt.UTC().Format(time.RFC3339)
	}
	if r.Mode == tunnel.RestoreReplace {
		gr.RenameTo = fmt.Sprintf("%s%s%s", db.Name, tunnel.KeptMarker, time.Now().UTC().Format("20060102t1504"))
		if len(gr.RenameTo) > 63 {
			gr.RenameTo = gr.RenameTo[len(gr.RenameTo)-63:]
			gr.RenameTo = strings.TrimLeft(gr.RenameTo, "0123456789")
		}
	}
	if b.Selection != nil {
		// A selective backup restores what it holds, into a new database
		// only (a replace would drop everything it does not hold).
		if r.Mode != tunnel.RestoreNew {
			return fail("start", "a backup of part of a database restores into a new database only")
		}
		gb.Keep = b.keep
	}
	gb.Restore = &gr
	grant, _, err := a.backupGrant(ctx, r.RequestedBy, on, gb)
	if err != nil {
		return fail("start", "could not sign the job's grant")
	}
	jctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a.jobs.add(r.ID, cancel)
	defer a.jobs.remove(r.ID)
	st, _, err := a.openBackupStream(jctx, on, grant)
	if err != nil {
		return fail("start", err.Error())
	}
	defer st.Close()
	var wmu sync.Mutex
	defer cancelOnDone(jctx, st, &wmu)()

	// What is held only here streams down first.
	if len(stream) > 0 {
		if err := a.streamParts(jctx, st, &wmu, stream, func(n int64) {
			_ = a.store.SetRestoreState(ctx, r.ID, "running", "sending", fmt.Sprintf("%d bytes", n))
		}); err != nil {
			return fail("sending", err.Error())
		}
	}
	res, err := backupFrames(st, func(p tunnel.BackupProgress) {
		_ = a.store.SetRestoreState(ctx, r.ID, "running", p.Stage, p.Detail)
	}, nil)
	if err != nil {
		if jctx.Err() != nil {
			return fail("restoring", "cancelled")
		}
		return fail("restoring", err.Error())
	}
	if !res.OK {
		return fail(res.Stage, res.Error)
	}
	created := ""
	if r.Mode == tunnel.RestoreNew {
		nd := Database{AssetID: on.AssetID, Engine: on.Engine, Host: on.Host, Port: on.Port, Name: r.NewName,
			ConfigPath: on.ConfigPath, AdminUser: on.AdminUser, Label: on.Label, Policy: on.Policy, PoolerHost: on.PoolerHost, PoolerPort: on.PoolerPort}
		if made, err := a.store.CreateDatabase(ctx, nd, r.RequestedBy); err == nil {
			created = made.ID
			a.applyRulesTo(ctx, made, r.RequestedBy)
		} else {
			a.log.Warn("restore: the new database was restored but could not be added to Argus", "name", r.NewName, "error", err)
		}
	}
	out, err := a.store.FinishRestore(ctx, r.ID, res, backupKeepReplaced, created)
	if err != nil {
		return out, err
	}
	what := fmt.Sprintf("Restore %s of %s from backup %s finished: %s", r.ID, db.Name, b.ID, describeRestore(r, on))
	if res.RenamedTo != "" {
		what += fmt.Sprintf("; the previous database is kept as %s until %s", res.RenamedTo,
			out.KeepUntil.UTC().Format(time.RFC3339))
	}
	if res.Warnings > 0 {
		what += fmt.Sprintf("; pg_restore ignored %d errors", res.Warnings)
		if res.Note != "" {
			what += ": " + res.Note
		}
	}
	a.auditDB(ctx, "db.restore_finished", "notice", r.RequestedBy, on.Hostname, what+".")
	return out, nil
}

func describeRestore(r DatabaseRestore, db Database) string {
	at := ""
	if r.StopAt != nil {
		at = ", as it was at " + r.StopAt.UTC().Format(time.RFC3339)
	}
	if r.Mode == tunnel.RestoreNew {
		return "into a new database " + r.NewName + " on " + db.Hostname + at
	}
	return "replacing " + db.Name + " on " + db.Hostname + at
}

// openForAgent is b's file as an agent still needs it: what it did not fetch
// from the bucket itself, and how much it did. A nil file is one it fetched
// whole. One kept only on its own server is read from the agent there.
func (a *API) openForAgent(ctx context.Context, st tunnel.Stream, wmu *sync.Mutex, b DatabaseBackup, onSent func(int64)) (io.ReadCloser, int64, error) {
	if b.storageKey == "" {
		src, err := a.store.Database(ctx, b.DatabaseID)
		if err != nil {
			return nil, 0, errors.New("the database the backup was taken of is no longer in Argus")
		}
		rc, err := a.readFromServer(ctx, src, b, "system", "restore onto another server")
		return rc, 0, err
	}
	files, done, err := a.backupFilesFor(ctx, b.TargetID)
	if err != nil {
		return nil, 0, fmt.Errorf("the stored backup could not be read: %w", err)
	}
	// Straight from the bucket when the agent can fetch it there; what it
	// could not get, from here.
	sent, all, err := a.offerDirect(ctx, st, wmu, files, b, onSent)
	if err != nil || all {
		done()
		return nil, 0, err
	}
	rc, err := files.Get(ctx, b.storageKey)
	if err != nil {
		done()
		return nil, 0, fmt.Errorf("the stored backup could not be read: %w", err)
	}
	f := &closeBoth{rc, done}
	if sent > 0 {
		if err := skipTo(rc, sent); err != nil {
			_ = f.Close()
			return nil, 0, fmt.Errorf("the stored backup could not be read: %w", err)
		}
	}
	return f, sent, nil
}

// streamDown sends a stored backup to the agent in chunks.
func (a *API) streamDown(ctx context.Context, st tunnel.Stream, wmu *sync.Mutex, b DatabaseBackup, onSent func(int64)) error {
	rc, sent, err := a.openForAgent(ctx, st, wmu, b, onSent)
	if err != nil || rc == nil {
		return err
	}
	defer rc.Close()
	buf := make([]byte, tunnel.BackupDataChunk)
	last := time.Now()
	for {
		if ctx.Err() != nil {
			return errors.New("cancelled")
		}
		n, err := rc.Read(buf)
		if n > 0 {
			wmu.Lock()
			werr := tunnel.WriteFrame(st, tunnel.FrameBackupData, buf[:n])
			wmu.Unlock()
			if werr != nil {
				return fmt.Errorf("the agent stopped taking the backup: %w", werr)
			}
			sent += int64(n)
			if time.Since(last) > 2*time.Second {
				onSent(sent)
				last = time.Now()
			}
		}
		if errors.Is(err, os.ErrClosed) || err != nil && err.Error() == "EOF" {
			break
		}
		if err != nil {
			return err
		}
	}
	wmu.Lock()
	defer wmu.Unlock()
	return tunnel.WriteFrame(st, tunnel.FrameBackupEnd, nil)
}

// keptCopy drops or puts back the database a replace kept.
func (a *API) keptCopy(ctx context.Context, by string, db Database, r DatabaseRestore, undo bool) error {
	job := tunnel.BackupJobDrop
	if undo {
		job = tunnel.BackupJobUndo
	}
	grant, _, err := a.backupGrant(ctx, by, db, tunnel.GrantBackup{Job: job, Kept: r.RenamedTo})
	if err != nil {
		return err
	}
	st, _, err := a.openBackupStream(ctx, db, grant)
	if err != nil {
		return err
	}
	defer st.Close()
	res, err := backupFrames(st, nil, nil)
	if err != nil {
		return err
	}
	if !res.OK {
		return errors.New(res.Error)
	}
	if err := a.store.MarkKeptDropped(ctx, r.ID, undo); err != nil {
		return err
	}
	if undo {
		a.auditDB(ctx, "db.restore_undone", "notice", by, db.Hostname,
			fmt.Sprintf("Restore %s of %s undone: %s is back in place of the restored database.", r.ID, db.Name, r.RenamedTo))
	} else {
		a.auditDB(ctx, "db.restore_kept_dropped", "notice", by, db.Hostname,
			fmt.Sprintf("The copy %s kept from restore %s of %s was dropped after its keep window.", r.RenamedTo, r.ID, db.Name))
	}
	return nil
}

// BackupSweep is what the control plane's sweep runs per organization:
// due schedules, stale jobs, test restores, and kept copies whose day is up.
func (a *API) BackupSweep(ctx context.Context) {
	now := time.Now()
	a.failLostBackups(ctx)
	due, err := a.store.DueBackupSchedules(ctx, now)
	if err != nil {
		a.log.Error("backup: cannot list schedules", "error", err)
		return
	}
	for _, s := range due {
		a.runDueBackup(ctx, now, s)
	}
	a.backupTestSweep(ctx, now)
	go a.sweepLeftovers(ctx)
	kept, err := a.store.KeptCopiesDue(ctx)
	if err == nil {
		for _, r := range kept {
			db, err := a.store.Database(ctx, r.DatabaseID)
			if err != nil || !db.TunnelConnected {
				continue
			}
			if err := a.keptCopy(ctx, "system", db, r, false); err != nil {
				a.log.Warn("backup: could not drop a kept copy", "restore", r.ID, "kept", r.RenamedTo, "error", err)
			}
		}
	}
}

// failLostBackups ends the backups nothing has reported on for a while.
func (a *API) failLostBackups(ctx context.Context) {
	if stale, err := a.store.FailStaleBackups(ctx, backupStaleAfter); err == nil {
		for _, b := range stale {
			a.log.Warn("backup: the agent stopped reporting", "backup", b.ID, "database", b.DatabaseID)
			if a.jobs.lose(b.ID) {
				continue // its own end counts it
			}
			// Nobody runs it any more: the control plane was restarted.
			if db, err := a.store.Database(ctx, b.DatabaseID); err == nil {
				a.afterFailedBackup(ctx, db, b, tunnel.BackupResult{Stage: "uploading", Error: b.Error})
			}
		}
	}
}

// runDueBackup starts what s has due, or records that it was missed.
func (a *API) runDueBackup(ctx context.Context, now time.Time, s BackupSchedule) {
	db, err := a.store.Database(ctx, s.DatabaseID)
	if err != nil || !slices.Contains(backupEngines, db.Engine) {
		return
	}
	by := "schedule:" + db.ID
	kind, at := s.DueKind(now)
	retry := s.dueRetry(now, kind, at)
	if retry {
		if !db.TunnelConnected {
			return // as soon as its agent is back
		}
		kind, at = s.retryKind, &now
	}
	if at == nil {
		return
	}
	late := now.Sub(*at)
	switch {
	case late > backupMissedWindow || !db.TunnelConnected:
		if late > backupMissedWindow || late > backupMissedWindow/2 {
			// Past the window: a miss, counted and audited.
			misses, _ := a.store.AdvanceBackupSchedule(ctx, s, true)
			why := "the agent on " + db.Hostname + " was not connected at the scheduled time"
			if kind != tunnel.BackupKindFull {
				why = "the " + kind + " backup was missed: " + why
			}
			_ = a.store.RecordBackupOutcome(ctx, db.ID, by, "missed", why)
			a.auditDB(ctx, "db.backup_missed", "warn", by, db.Hostname,
				fmt.Sprintf("The scheduled backup of %s was missed: %s (%d in a row).", db.Name, why, misses))
			if misses == backupMissAlertAt {
				a.alertBackup(ctx, db, "critical", "Backups of "+db.Name+" on "+db.Hostname+" are being missed",
					fmt.Sprintf("%d scheduled backups in a row produced no backup; the last: %s.", misses, why))
			}
		}
		// Else: wait for the agent, within the window.
	default:
		if _, err := a.store.AdvanceBackupSchedule(ctx, s, false); err != nil {
			return
		}
		if err := a.store.startedScheduled(ctx, s, kind, !retry); err != nil {
			return
		}
		plan := s.FullPlan(db.Engine)
		if kind != tunnel.BackupKindFull {
			plan = BackupPlan{Kind: kind, Format: tunnel.ChainFormat(db.Engine)}
		}
		plan.Target = s.TargetID
		if kind == tunnel.BackupKindFull {
			plan.Selection = s.Selection
		}
		go func(db Database, s BackupSchedule) {
			if _, err := a.RunBackupPlan(context.WithoutCancel(ctx), db, by, "", s.Destination, plan); err != nil {
				var invalid ErrInvalidDatabase
				switch {
				case errors.Is(err, ErrBackupRunning) && retry:
					_ = a.store.postponeRetry(ctx, db.ID, kind)
				case errors.Is(err, ErrBackupRunning):
					_ = a.store.RecordBackupOutcome(ctx, db.ID, by, "skipped", "the previous run was still going")
				case errors.As(err, &invalid):
					_ = a.store.RecordBackupOutcome(ctx, db.ID, by, "failed", invalid.Reason)
				}
			}
		}(db, s)
	}
}

// backupStore is where control-plane copies go: the recordings store,
// scoped to the organization. Nil when the install has none.
func (a *API) backupStore(ctx context.Context) *storage.Scoped {
	return a.scopedRecordings(ctx)
}

// errNotSelectable is why a selection was refused.
const errNotSelectable = "picking what to back up is for full backups of one Postgres database, for now"

// selectable says a backup of this kind can hold a selection: a Postgres
// logical full.
func selectable(engine string, p BackupPlan) bool {
	p = p.normal()
	return (engine == "" || engine == tunnel.EnginePostgres) && p.Kind == tunnel.BackupKindFull && p.Format == tunnel.BackupFormatLogical
}

// backupObjects asks the agent what the database holds, for the picker of a
// selective backup.
func (a *API) backupObjects(ctx context.Context, email string, db Database) (*tunnel.DatabaseObjects, error) {
	grant, _, err := a.backupGrant(ctx, email, db, tunnel.GrantBackup{Job: tunnel.BackupJobObjects})
	if err != nil {
		return nil, err
	}
	st, _, err := a.openBackupStream(ctx, db, grant)
	if err != nil {
		return nil, err
	}
	defer st.Close()
	res, err := backupFrames(st, nil, nil)
	if err != nil {
		return nil, err
	}
	if !res.OK {
		return nil, errors.New(res.Error)
	}
	if res.Objects == nil {
		return nil, errors.New("the agent on " + db.Hostname + " cannot list what a database holds; update it to the latest agent")
	}
	return res.Objects, nil
}
