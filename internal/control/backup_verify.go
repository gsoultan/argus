package control

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/gsoultan/caduceus"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Verifying backups and checking databases for corruption, for every engine
Argus backs up. The agent's half is internal/agent/backup_verify.go and
backup_integrity.go.

A verify is the quick check of one backup, from quick to thorough:

	copy in the destination ─▶ SHA-256 here, against what the agent reported when it was taken
	the archive             ─▶ the agent: SHA-256 again, then the engine's own reader to the end

When the backup has a copy on its server, that copy is the one the agent
reads, and the control plane hashes the destination's copy itself; when it
has only the destination's, it is streamed down and the agent's hash is the
destination's. When the agent is not connected the destination's copy is
still hashed, and the verify says what was not checked.

A corruption check runs the engine's checker over the live database. Its
rows are database_integrity_checks.

Both run on their own from the console, and with each scheduled test when
the schedule says so (VerifyAll, Integrity): every kept backup not verified
within the test interval is verified, so every backup is checked and a bad
one is flagged, not only the newest.
*/

const (
	// verifyBatch bounds how many backups one scheduled run verifies.
	verifyBatch = 20
	// integrityStaleAfter marks a running corruption check the agent
	// stopped reporting on.
	integrityStaleAfter = 15 * time.Minute
)

// ErrVerifyRunning means a verify of this database is already going.
var ErrVerifyRunning = errors.New("a verify of a backup of this database is already running")

// ErrIntegrityRunning means a corruption check of this database is going.
var ErrIntegrityRunning = errors.New("a corruption check of this database is already running")

/* ── Verify ─────────────────────────────────────────────────────────────── */

// RunBackupVerify verifies backup b of db, as by. It returns when the
// verify has ended.
func (a *API) RunBackupVerify(ctx context.Context, db Database, b DatabaseBackup, by string) (BackupTest, error) {
	if b.State != "done" || (b.storageKey == "" && b.localPath == "") {
		return BackupTest{}, errors.New("this backup is not available to verify")
	}
	row, err := a.store.StartBackupVerify(ctx, db.ID, b.ID, by)
	if err != nil {
		return row, err
	}
	jctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a.jobs.add(row.ID, cancel)
	defer a.jobs.remove(row.ID)

	rep := TestReport{Steps: []tunnel.TestStep{}, Checks: []TestCheckOutcome{}, Tables: []TestTableRows{}}
	step := func(name string, st time.Time, ok bool, detail string) {
		rep.Steps = append(rep.Steps, tunnel.TestStep{Name: name, OK: ok, Detail: detail, MS: time.Since(st).Milliseconds()})
	}
	where := a.targetName(ctx, b.TargetID)
	tables := -1
	agentRan := false
	streamed := b.localPath == "" && db.TunnelConnected

	// The destination's copy, when the agent is not about to be sent it.
	if b.storageKey != "" && !streamed {
		st := time.Now()
		_ = a.store.BackupTestProgress(ctx, row.ID, "fetching", where)
		onRead := func(n int64) {
			_ = a.store.BackupTestProgress(ctx, row.ID, "fetching", humanSize(n)+" of "+humanSize(b.Bytes))
		}
		// By the server when it can fetch it from its bucket, else here.
		var n int64
		sum, err := "", errNotDirect
		if db.TunnelConnected {
			n, sum, err = a.hashDirect(jctx, db, b, by, onRead)
		}
		if err != nil {
			n, sum, err = a.hashStored(jctx, b, onRead)
		}
		switch {
		case err != nil:
			step("Copy in "+where, st, false, "could not read it: "+err.Error())
		case sum != b.SHA256:
			step("Copy in "+where, st, false, fmt.Sprintf("SHA-256 is %s…, recorded %s…: the copy was altered, replaced or cut short (%s, recorded %s)",
				shortSum(sum), shortSum(b.SHA256), humanSize(n), humanSize(b.Bytes)))
		default:
			step("Copy in "+where, st, true, fmt.Sprintf("%s fetched; SHA-256 matches what was recorded when it was taken", humanSize(n)))
		}
	}

	// The agent: hash and the engine's reader, on its copy or the one sent.
	if db.TunnelConnected && jctx.Err() == nil {
		st := time.Now()
		res, err := a.verifyOnAgent(jctx, db, b, by, row.ID)
		agentRan = true
		if err != nil {
			res = tunnel.BackupResult{Stage: "start", Error: err.Error()}
		}
		if v := res.Verify; v != nil {
			tables = v.Tables
			for _, s := range v.Steps {
				if streamed && s.Name == "Hash" {
					s.Name = "Copy in " + where
				}
				rep.Steps = append(rep.Steps, s)
			}
		} else if !res.OK {
			step("Readable", st, false, res.Error)
		}
	} else if jctx.Err() == nil {
		why := "the agent on " + db.Hostname + " is not connected, so the archive was not opened"
		if b.storageKey == "" {
			why = "the agent on " + db.Hostname + " is not connected, and the only copy is on that server"
		}
		rep.Steps = append(rep.Steps, tunnel.TestStep{Name: "Readable", OK: false, Detail: why})
	}

	state, why := judgeVerify(rep, agentRan, jctx.Err() != nil)
	row.State, row.Error, row.Report, row.Tables = state, why, rep, max(tables, 0)
	row.ScratchDropped = true
	out, err := a.store.FinishBackupTest(ctx, row)
	if err != nil {
		a.log.Error("backup verify: could not record the outcome", "verify", row.ID, "error", err)
		return row, err
	}
	taken := b.StartedAt.UTC().Format(time.RFC3339)
	switch state {
	case "passed":
		a.auditDB(ctx, "db.backup_verified", "notice", by, db.Hostname,
			fmt.Sprintf("Backup %s of %s (taken %s) verified: %s.", b.ID, db.Name, taken, stepWords(rep.Steps)))
	case "warned", "skipped":
		a.auditDB(ctx, "db.backup_verify_partial", "notice", by, db.Hostname,
			fmt.Sprintf("Backup %s of %s (taken %s) verified in part: %s.", b.ID, db.Name, taken, why))
	default:
		a.auditDB(ctx, "db.backup_verify_failed", "warn", by, db.Hostname,
			fmt.Sprintf("Backup %s of %s (taken %s) failed verification: %s.", b.ID, db.Name, taken, why))
		a.alertBackup(ctx, db, "critical", "A backup of "+db.Name+" on "+db.Hostname+" failed verification",
			"The backup of "+b.StartedAt.Local().Format("Jan 2, 15:04")+": "+why+". Do not count on it for a restore.")
	}
	if state == "failed" {
		return out, errors.New(why)
	}
	return out, nil
}

// judgeVerify is a verify's state from its steps: any step that ran and
// failed fails it; steps that could not run make it a partial pass.
func judgeVerify(rep TestReport, agentRan, cancelled bool) (string, string) {
	if cancelled {
		return "skipped", "cancelled"
	}
	var bad []string
	for _, s := range rep.Steps {
		if !s.OK {
			bad = append(bad, strings.ToLower(s.Name[:1])+s.Name[1:]+": "+s.Detail)
		}
	}
	switch {
	case len(bad) == 0 && len(rep.Steps) > 0:
		return "passed", ""
	case !agentRan && len(bad) == 1 && len(rep.Steps) > 1:
		// The destination's copy hashed fine; only the agent was away.
		return "warned", bad[0]
	case !agentRan && len(rep.Steps) == 1:
		return "skipped", bad[0]
	}
	return "failed", strings.Join(bad, "; ")
}

func stepWords(steps []tunnel.TestStep) string {
	var w []string
	for _, s := range steps {
		w = append(w, s.Name+" — "+s.Detail)
	}
	return strings.Join(w, "; ")
}

func shortSum(sum string) string {
	if len(sum) > 12 {
		return sum[:12]
	}
	return sum
}

// hashStored reads the control-side copy of b from wherever it is kept
// and hashes it.
func (a *API) hashStored(ctx context.Context, b DatabaseBackup, onRead func(int64)) (int64, string, error) {
	files, done, err := a.backupFilesFor(ctx, b.TargetID)
	if err != nil {
		return 0, "", err
	}
	defer done()
	rc, err := files.Get(ctx, b.storageKey)
	if err != nil {
		return 0, "", err
	}
	defer rc.Close()
	h := sha256.New()
	n, err := io.Copy(h, &progressReader{r: rc, ctx: ctx, every: 2 * time.Second, on: onRead})
	if err != nil {
		return n, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

// progressReader reports how much was read every so often, and stops when
// ctx is done.
type progressReader struct {
	r     io.Reader
	ctx   context.Context
	every time.Duration
	on    func(int64)
	n     int64
	last  time.Time
}

func (p *progressReader) Read(b []byte) (int, error) {
	if err := p.ctx.Err(); err != nil {
		return 0, errors.New("cancelled")
	}
	n, err := p.r.Read(b)
	p.n += int64(n)
	if p.on != nil && time.Since(p.last) > p.every {
		p.on(p.n)
		p.last = time.Now()
	}
	return n, err
}

// verifyOnAgent runs the agent's verify job on b: its own copy, or the
// destination's sent down.
func (a *API) verifyOnAgent(ctx context.Context, db Database, b DatabaseBackup, by, rowID string) (tunnel.BackupResult, error) {
	key, err := unwrapDataKey(ctx, a, b)
	if err != nil {
		return tunnel.BackupResult{}, err
	}
	gb := tunnel.GrantBackup{Job: tunnel.BackupJobVerify, BackupID: b.ID, Reason: "verify a backup",
		DataKey: base64.StdEncoding.EncodeToString(key), SHA256: b.SHA256, Verify: &tunnel.GrantVerify{Source: "local"}}
	clear(key)
	if b.localPath == "" {
		gb.Verify.Source = "stream"
	}
	grant, _, err := a.backupGrant(ctx, by, db, gb)
	if err != nil {
		return tunnel.BackupResult{}, errors.New("could not sign the job's grant")
	}
	st, _, err := a.openBackupStream(ctx, db, grant)
	if err != nil {
		return tunnel.BackupResult{}, err
	}
	defer st.Close()
	var wmu sync.Mutex
	defer cancelOnDone(ctx, st, &wmu)()
	if gb.Verify.Source == "stream" {
		if err := a.streamDown(ctx, st, &wmu, b, func(n int64) {
			_ = a.store.BackupTestProgress(ctx, rowID, "sending", humanSize(n)+" of "+humanSize(b.Bytes))
		}); err != nil {
			return tunnel.BackupResult{Stage: "receiving", Error: err.Error(),
				Verify: &tunnel.BackupVerifyResult{Tables: -1, Steps: []tunnel.TestStep{{Name: "Hash", Detail: "could not fetch the copy: " + err.Error()}}}}, nil
		}
	}
	res, err := backupFrames(st, func(p tunnel.BackupProgress) {
		_ = a.store.BackupTestProgress(ctx, rowID, p.Stage, p.Detail)
	}, nil)
	if err != nil {
		if ctx.Err() != nil {
			return tunnel.BackupResult{Stage: "reading", Error: "cancelled"}, nil
		}
		return tunnel.BackupResult{}, err
	}
	return res, nil
}

// StartBackupVerify records a running verify. One per database at a time.
func (s *Store) StartBackupVerify(ctx context.Context, dbID, backupID, by string) (BackupTest, error) {
	var id string
	err := s.db(ctx).QueryRow(ctx, `INSERT INTO database_backup_tests (backup_id, database_id, started_by, kind, stage,
		scratch_dropped) VALUES ($1::uuid, $2::uuid, $3, 'verify', 'starting', true) RETURNING id::text`, backupID, dbID, by).Scan(&id)
	if err != nil {
		if strings.Contains(err.Error(), "database_backup_tests_one_running") {
			return BackupTest{}, ErrVerifyRunning
		}
		if notUUID(err) || strings.Contains(err.Error(), "foreign key") {
			return BackupTest{}, ErrBackupNotFound
		}
		return BackupTest{}, err
	}
	return s.BackupTest(ctx, id)
}

// BackupsToVerify are the database's kept backups, oldest first, whose last
// verify is older than since (or that were never verified), at most limit.
func (s *Store) BackupsToVerify(ctx context.Context, dbID string, since time.Time, limit int) ([]DatabaseBackup, error) {
	rows, err := s.db(ctx).Query(ctx, `SELECT `+backupCols+` FROM database_backups b
		WHERE b.database_id = $1::uuid AND b.state = 'done'
		  AND NOT EXISTS (SELECT 1 FROM database_backup_tests t WHERE t.backup_id = b.id AND t.kind = 'verify'
		                  AND t.state <> 'skipped' AND t.started_at >= $2)
		ORDER BY b.started_at LIMIT $3`, dbID, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DatabaseBackup
	for rows.Next() {
		b, err := scanBackup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

/* ── Corruption checks ──────────────────────────────────────────────────── */

// IntegrityCheck is one corruption check of a live database.
type IntegrityCheck struct {
	ID         string     `json:"id"`
	DatabaseID string     `json:"databaseId"`
	StartedBy  string     `json:"startedBy"`
	State      string     `json:"state"`
	Stage      string     `json:"stage"`
	Detail     string     `json:"detail"`
	Error      string     `json:"error"`
	Tool       string     `json:"tool"`
	What       string     `json:"what"`
	Checked    int        `json:"checked"`
	Problems   []string   `json:"problems"`
	Skipped    []string   `json:"skipped"`
	MS         int64      `json:"ms"`
	StartedAt  time.Time  `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
}

const integrityCols = `id::text, database_id::text, started_by, state, stage, detail, error, tool, what, checked,
	problems, skipped, ms, started_at, finished_at`

func scanIntegrity(row rowScanner) (IntegrityCheck, error) {
	var c IntegrityCheck
	var probs, skipped []byte
	err := row.Scan(&c.ID, &c.DatabaseID, &c.StartedBy, &c.State, &c.Stage, &c.Detail, &c.Error, &c.Tool, &c.What,
		&c.Checked, &probs, &skipped, &c.MS, &c.StartedAt, &c.FinishedAt)
	c.Problems, c.Skipped = []string{}, []string{}
	_ = json.Unmarshal(probs, &c.Problems)
	_ = json.Unmarshal(skipped, &c.Skipped)
	return c, err
}

// StartIntegrityCheck records a running corruption check.
func (s *Store) StartIntegrityCheck(ctx context.Context, dbID, by string) (IntegrityCheck, error) {
	c, err := scanIntegrity(s.db(ctx).QueryRow(ctx, `INSERT INTO database_integrity_checks (database_id, started_by, stage)
		VALUES ($1::uuid, $2, 'starting') RETURNING `+integrityCols, dbID, by))
	if err != nil && strings.Contains(err.Error(), "database_integrity_checks_one_running") {
		return c, ErrIntegrityRunning
	}
	if err != nil && (notUUID(err) || strings.Contains(err.Error(), "foreign key")) {
		return c, ErrDatabaseNotFound
	}
	return c, err
}

// IntegrityProgress updates a running check's stage.
func (s *Store) IntegrityProgress(ctx context.Context, id, stage, detail string) error {
	_, err := s.db(ctx).Exec(ctx, `UPDATE database_integrity_checks SET stage = $2, detail = $3, reported_at = now()
		WHERE id = $1::uuid AND state = 'running'`, id, stage, detail)
	return err
}

// FinishIntegrityCheck records how a check ended.
func (s *Store) FinishIntegrityCheck(ctx context.Context, c IntegrityCheck) (IntegrityCheck, error) {
	probs, _ := json.Marshal(orEmpty(c.Problems))
	skipped, _ := json.Marshal(orEmpty(c.Skipped))
	return scanIntegrity(s.db(ctx).QueryRow(ctx, `UPDATE database_integrity_checks SET state = $2, error = $3, tool = $4,
		what = $5, checked = $6, problems = $7::jsonb, skipped = $8::jsonb, ms = $9, stage = '', detail = '',
		finished_at = now(), reported_at = now() WHERE id = $1::uuid RETURNING `+integrityCols,
		c.ID, c.State, c.Error, c.Tool, c.What, c.Checked, string(probs), string(skipped), c.MS))
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// IntegrityChecks lists a database's corruption checks, newest first.
func (s *Store) IntegrityChecks(ctx context.Context, dbID string, limit int) ([]IntegrityCheck, error) {
	rows, err := s.db(ctx).Query(ctx, `SELECT `+integrityCols+` FROM database_integrity_checks
		WHERE database_id = $1::uuid ORDER BY started_at DESC LIMIT $2`, dbID, limit)
	if err != nil {
		if notUUID(err) {
			return nil, ErrDatabaseNotFound
		}
		return nil, err
	}
	defer rows.Close()
	out := []IntegrityCheck{}
	for rows.Next() {
		c, err := scanIntegrity(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// IntegrityCheckByID is one check.
func (s *Store) IntegrityCheckByID(ctx context.Context, id string) (IntegrityCheck, error) {
	c, err := scanIntegrity(s.db(ctx).QueryRow(ctx, `SELECT `+integrityCols+` FROM database_integrity_checks WHERE id = $1::uuid`, id))
	if errors.Is(err, caduceus.ErrNoRows) || notUUID(err) {
		return c, errors.New("no such corruption check")
	}
	return c, err
}

// FailStaleIntegrity marks running checks nothing has reported on.
func (s *Store) FailStaleIntegrity(ctx context.Context, after time.Duration) (int64, error) {
	tag, err := s.db(ctx).Exec(ctx, `UPDATE database_integrity_checks
		SET state = 'failed', error = 'the agent stopped reporting on this check', finished_at = now()
		WHERE state = 'running' AND reported_at < now() - $1::interval`, fmt.Sprintf("%d seconds", int(after.Seconds())))
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// RunIntegrityCheck checks db's live database for corruption, as by.
func (a *API) RunIntegrityCheck(ctx context.Context, db Database, by string) (IntegrityCheck, error) {
	row, err := a.store.StartIntegrityCheck(ctx, db.ID, by)
	if err != nil {
		return row, err
	}
	a.auditDB(ctx, "db.integrity_check_started", "notice", by, db.Hostname,
		fmt.Sprintf("Corruption check %s of %s started with %s.", row.ID, db.Name, integrityTool(db.Engine)))
	jctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a.jobs.add(row.ID, cancel)
	defer a.jobs.remove(row.ID)
	res, err := a.integrityOnAgent(jctx, db, by, row.ID)
	if err != nil {
		res = tunnel.BackupResult{Stage: "start", Error: err.Error()}
	}
	row.Tool = integrityTool(db.Engine)
	if ir := res.Integrity; ir != nil {
		row.Tool, row.What, row.Checked, row.Problems, row.Skipped, row.MS = ir.Tool, ir.What, ir.Checked, ir.Problems, ir.Skipped, ir.MS
	}
	switch {
	case jctx.Err() != nil:
		row.State, row.Error = "skipped", "cancelled"
	case !res.OK:
		row.State, row.Error = "failed", res.Error
	case len(row.Problems) > 0:
		row.State, row.Error = "failed", fmt.Sprintf("%s reported %d problems", row.Tool, len(row.Problems))
	default:
		row.State = "passed"
	}
	out, err := a.store.FinishIntegrityCheck(ctx, row)
	if err != nil {
		a.log.Error("corruption check: could not record the outcome", "check", row.ID, "error", err)
		return row, err
	}
	switch {
	case row.State == "passed":
		a.auditDB(ctx, "db.integrity_check_passed", "notice", by, db.Hostname,
			fmt.Sprintf("Corruption check %s of %s passed: %s checked %d objects (%s), no problems.", row.ID, db.Name, row.Tool, row.Checked, row.What))
	case row.State == "skipped":
		a.auditDB(ctx, "db.integrity_check_skipped", "notice", by, db.Hostname,
			fmt.Sprintf("Corruption check %s of %s stopped: %s.", row.ID, db.Name, row.Error))
	case len(row.Problems) > 0:
		a.auditDB(ctx, "db.integrity_check_failed", "warn", by, db.Hostname,
			fmt.Sprintf("Corruption check %s of %s found %d problems with %s: %s.", row.ID, db.Name, len(row.Problems), row.Tool,
				firstFew(row.Problems)))
		a.alertBackup(ctx, db, "critical", row.Tool+" found corruption in "+db.Name+" on "+db.Hostname,
			fmt.Sprintf("%d problems, first: %s. Backups taken since it began may carry it; restore from one that passed a test restore before.",
				len(row.Problems), row.Problems[0]))
	default:
		a.auditDB(ctx, "db.integrity_check_failed", "warn", by, db.Hostname,
			fmt.Sprintf("Corruption check %s of %s could not run: %s.", row.ID, db.Name, row.Error))
		a.alertBackup(ctx, db, "warning", "The corruption check of "+db.Name+" on "+db.Hostname+" could not run", row.Error)
	}
	return out, nil
}

// integrityTool is what checks an engine's databases.
func integrityTool(engine string) string {
	switch engine {
	case tunnel.EngineMySQL, tunnel.EngineClickHouse:
		return "CHECK TABLE"
	case tunnel.EngineMSSQL:
		return "DBCC CHECKDB"
	case tunnel.EngineMongoDB:
		return "validate"
	}
	return "pg_amcheck"
}

func (a *API) integrityOnAgent(ctx context.Context, db Database, by, rowID string) (tunnel.BackupResult, error) {
	if !db.TunnelConnected {
		return tunnel.BackupResult{}, errors.New("the agent on " + db.Hostname + " is not connected")
	}
	grant, _, err := a.backupGrant(ctx, by, db, tunnel.GrantBackup{Job: tunnel.BackupJobIntegrity, Reason: "corruption check"})
	if err != nil {
		return tunnel.BackupResult{}, errors.New("could not sign the job's grant")
	}
	st, _, err := a.openBackupStream(ctx, db, grant)
	if err != nil {
		return tunnel.BackupResult{}, err
	}
	defer st.Close()
	var wmu sync.Mutex
	defer cancelOnDone(ctx, st, &wmu)()
	res, err := backupFrames(st, func(p tunnel.BackupProgress) {
		_ = a.store.IntegrityProgress(ctx, rowID, p.Stage, p.Detail)
	}, nil)
	if err != nil {
		if ctx.Err() != nil {
			return tunnel.BackupResult{Stage: "checking", Error: "cancelled"}, nil
		}
		return tunnel.BackupResult{}, err
	}
	return res, nil
}

/* ── With each scheduled test ───────────────────────────────────────────── */

// scheduledChecks are what a due test brings with it, after the test
// restore if there is one: every backup not verified within the interval,
// then the corruption check. They run one after the other, so a server is
// never asked for two at once.
func (a *API) scheduledChecks(ctx context.Context, s BackupSchedule, db Database, now time.Time) {
	by := "schedule:" + db.ID
	if s.VerifyAll {
		list, err := a.store.BackupsToVerify(ctx, db.ID, now.Add(-s.TestInterval()+time.Hour), verifyBatch)
		if err == nil {
			for _, b := range list {
				if ctx.Err() != nil {
					return
				}
				if _, err := a.RunBackupVerify(ctx, db, b, by); err != nil && !errors.Is(err, ErrVerifyRunning) {
					a.log.Warn("scheduled verify did not pass", "database", db.ID, "backup", b.ID, "error", err)
				}
			}
		}
	}
	if s.Integrity && db.TunnelConnected {
		if _, err := a.RunIntegrityCheck(ctx, db, by); err != nil && !errors.Is(err, ErrIntegrityRunning) {
			a.log.Warn("scheduled corruption check did not run", "database", db.ID, "error", err)
		}
	}
}
