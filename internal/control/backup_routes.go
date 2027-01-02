package control

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Routes for backups and restores. Reading is open to anyone who may open the
database; backing up is Owner and above; the schedule is an admin's; a
restore into a new database is Owner's; replacing a database, deleting a
backup and downloading one are DBA's, and replacing needs an approver too.
*/

// dbLevelOf is the level email holds on db, "" when none; admins are dba.
func (a *API) dbLevelOf(ctx context.Context, email, role, dbID string) (string, error) {
	level, _, err := a.databaseLevelFor(ctx, email, role, dbID, "")
	return level, err
}

// withDatabase loads the database and the caller's level, refusing below
// min. The handler gets both.
func (a *API) withDatabase(min string, next func(w http.ResponseWriter, r *http.Request, email string, db Database, level string)) http.HandlerFunc {
	return a.withEngines("backups", min, backupEngines, next)
}

// engineProduct is the engine's product name, as in "Postgres databases".
func engineProduct(engine string) string {
	switch engine {
	case tunnel.EnginePostgres, "":
		return "Postgres"
	case tunnel.EngineMSSQL:
		return "SQL Server"
	case tunnel.EngineMySQL:
		return "MySQL"
	case tunnel.EngineClickHouse:
		return "ClickHouse"
	case tunnel.EngineMongoDB:
		return "MongoDB"
	}
	return strings.TrimSuffix(engineName(engine), " database")
}

// backupEngines are the engines Argus backs up: Postgres with pg_dump, SQL
// Server with BACKUP DATABASE, MySQL and MariaDB with mysqldump, ClickHouse
// with its own BACKUP DATABASE, MongoDB with mongodump. Each has verifies,
// test restores and corruption checks (backup_verify.go); ClickHouse and
// MongoDB restore into a new database only.
var backupEngines = []string{tunnel.EnginePostgres, tunnel.EngineMSSQL, tunnel.EngineMySQL, tunnel.EngineClickHouse, tunnel.EngineMongoDB}

// withPostgres is withDatabase for a feature named what, which only a
// Postgres database has.
func (a *API) withPostgres(what, min string, next func(w http.ResponseWriter, r *http.Request, email string, db Database, level string)) http.HandlerFunc {
	return a.withEngines(what, min, []string{tunnel.EnginePostgres}, next)
}

// withEngines is withPostgres for a feature the given engines have.
func (a *API) withEngines(what, min string, engines []string, next func(w http.ResponseWriter, r *http.Request, email string, db Database, level string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, ok := a.authenticate(r)
		if !ok {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		db, err := a.store.Database(r.Context(), r.PathValue("id"))
		if err != nil {
			a.dbErr(w, "database", err)
			return
		}
		if !slices.Contains(engines, db.Engine) {
			names := make([]string, len(engines))
			for i, e := range engines {
				names[i] = engineProduct(e)
			}
			writeErr(w, http.StatusBadRequest, what+" are for "+strings.Join(names, " and ")+" databases; "+db.Name+" is "+engineName(db.Engine))
			return
		}
		level := tunnel.LevelDBA
		if sess.Role == "auditor" {
			level = tunnel.LevelRead
		} else {
			level, err = a.dbLevelOf(r.Context(), sess.Email, sess.Role, db.ID)
			if err != nil {
				a.fail(w, "database access", err)
				return
			}
		}
		if level == "" {
			writeErr(w, http.StatusForbidden, "you are not assigned this database")
			return
		}
		if tunnel.LevelRank(level) < tunnel.LevelRank(min) {
			writeErr(w, http.StatusForbidden, fmt.Sprintf("this needs %s access to %s; you have %s", min, db.Name, level))
			return
		}
		next(w, r, sess.Email, db, level)
	}
}

// GET /api/v1/databases/{id}/backups
func (a *API) getBackups(w http.ResponseWriter, r *http.Request, _ string, db Database, level string) {
	list, err := a.store.Backups(r.Context(), db.ID, 100)
	if err != nil {
		a.fail(w, "backups", err)
		return
	}
	sched, err := a.store.BackupSchedule(r.Context(), db.ID)
	if err != nil {
		a.fail(w, "backup schedule", err)
		return
	}
	restores, err := a.store.Restores(r.Context(), db.ID)
	if err != nil {
		a.fail(w, "restores", err)
		return
	}
	tests, err := a.store.BackupTests(r.Context(), db.ID, 50)
	if err != nil {
		a.fail(w, "test restores", err)
		return
	}
	lastGood, err := a.store.LastGoodTest(r.Context(), db.ID)
	if err != nil {
		a.fail(w, "test restores", err)
		return
	}
	integrity, err := a.store.IntegrityChecks(r.Context(), db.ID, 10)
	if err != nil {
		a.fail(w, "corruption checks", err)
		return
	}
	targets, err := a.targetChoices(r.Context())
	if err != nil {
		a.fail(w, "backup destinations", err)
		return
	}
	var running *DatabaseBackup
	for i := range list {
		if list[i].State == "running" {
			running = &list[i]
			break
		}
	}
	var testing, verifying *BackupTest
	for i := range tests {
		// The list is for the table: the per-table counts are in the one
		// test's own route.
		tests[i].Report.Tables = nil
		if tests[i].State != "running" {
			continue
		}
		if tests[i].Kind == "verify" && verifying == nil {
			verifying = &tests[i]
		} else if tests[i].Kind != "verify" && testing == nil {
			testing = &tests[i]
		}
	}
	if lastGood != nil {
		lastGood.Report.Tables = nil
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"backups": list, "running": running, "schedule": sched, "restores": restores, "level": level,
		"tests": tests, "testing": testing, "lastGood": lastGood, "verifying": verifying, "integrity": integrity,
		"checksRun":   checksRun(db.Engine),
		"storage":     a.backupStore(r.Context()) != nil,
		"targets":     targets,
		"staleAfterS": 60,
		"clock":       controlClock(time.Now()),
	})
}

// BackupClock is the time zone a schedule's times are in: the control
// plane's own, which is where schedules fire. Zone is its IANA name when
// the process was given one (TZ), else the zone's abbreviation.
type BackupClock struct {
	Zone    string `json:"zone"`
	OffsetS int    `json:"offsetS"`
}

func controlClock(now time.Time) BackupClock {
	now = now.Local()
	abbr, off := now.Zone()
	if name := now.Location().String(); name != "Local" && name != "" {
		abbr = name
	}
	return BackupClock{Zone: abbr, OffsetS: off}
}

// GET /api/v1/databases/{id}/backup-tests/{test}: one test, with its report.
func (a *API) getBackupTest(w http.ResponseWriter, r *http.Request, _ string, db Database, _ string) {
	t, err := a.store.BackupTest(r.Context(), r.PathValue("test"))
	if err != nil || t.DatabaseID != db.ID {
		writeErr(w, http.StatusNotFound, "no such test restore")
		return
	}
	writeJSON(w, http.StatusOK, t)
}

// POST /api/v1/databases/{id}/backups/{backup}/test: test-restore it now.
func (a *API) postBackupTest(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	b, err := a.store.Backup(r.Context(), r.PathValue("backup"))
	if err != nil || b.DatabaseID != db.ID {
		writeErr(w, http.StatusNotFound, "no such backup")
		return
	}
	if b.State != "done" {
		writeErr(w, http.StatusConflict, "only a finished backup can be tested")
		return
	}
	if !b.Selection.Testable() {
		writeErr(w, http.StatusConflict, errSelectiveTest.Error())
		return
	}
	if b.UploadedName != "" {
		writeErr(w, http.StatusConflict, errUploadedTest.Error())
		return
	}
	if !db.TunnelConnected {
		writeErr(w, http.StatusConflict, "the agent on "+db.Hostname+" is not connected, so nothing can run there")
		return
	}
	if busy, err := a.store.HostBusy(r.Context(), db.AssetID); err != nil {
		a.fail(w, "test restore", err)
		return
	} else if busy {
		writeErr(w, http.StatusConflict, ErrHostBusy.Error())
		return
	}
	go func() {
		if _, err := a.RunBackupTest(context.WithoutCancel(r.Context()), db, b, email); err != nil {
			a.log.Warn("test restore did not pass", "database", db.ID, "by", email, "error", err)
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if list, err := a.store.BackupTests(r.Context(), db.ID, 1); err == nil && len(list) > 0 &&
			list[0].State == "running" && list[0].BackupID == b.ID {
			writeJSON(w, http.StatusAccepted, list[0])
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"state": "starting"})
}

// POST /api/v1/databases/{id}/backups/{backup}/verify: verify it now.
func (a *API) postBackupVerify(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	b, err := a.store.Backup(r.Context(), r.PathValue("backup"))
	if err != nil || b.DatabaseID != db.ID {
		writeErr(w, http.StatusNotFound, "no such backup")
		return
	}
	if b.State != "done" {
		writeErr(w, http.StatusConflict, "only a finished backup can be verified")
		return
	}
	if !db.TunnelConnected && b.StorageKey() == "" {
		writeErr(w, http.StatusConflict, "this backup is only on "+db.Hostname+", and its agent is not connected")
		return
	}
	started := make(chan BackupTest, 1)
	go func() {
		t, err := a.RunBackupVerify(context.WithoutCancel(r.Context()), db, b, email)
		if errors.Is(err, ErrVerifyRunning) {
			started <- BackupTest{State: "busy"}
			return
		}
		if err != nil {
			a.log.Warn("backup verify did not pass", "database", db.ID, "by", email, "error", err)
		}
		_ = t
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case t := <-started:
			if t.State == "busy" {
				writeErr(w, http.StatusConflict, ErrVerifyRunning.Error())
				return
			}
		default:
		}
		if list, err := a.store.BackupTests(r.Context(), db.ID, 5); err == nil {
			for _, t := range list {
				if t.Kind == "verify" && t.BackupID == b.ID && time.Since(t.StartedAt) < 10*time.Second {
					writeJSON(w, http.StatusAccepted, t)
					return
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"state": "starting"})
}

// POST /api/v1/databases/{id}/integrity-checks: check the live database for
// corruption now.
func (a *API) postIntegrityCheck(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	if !db.TunnelConnected {
		writeErr(w, http.StatusConflict, "the agent on "+db.Hostname+" is not connected, so nothing can run there")
		return
	}
	if list, err := a.store.IntegrityChecks(r.Context(), db.ID, 1); err == nil && len(list) > 0 && list[0].State == "running" {
		writeErr(w, http.StatusConflict, ErrIntegrityRunning.Error())
		return
	}
	go func() {
		if _, err := a.RunIntegrityCheck(context.WithoutCancel(r.Context()), db, email); err != nil {
			a.log.Warn("corruption check did not run", "database", db.ID, "by", email, "error", err)
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if list, err := a.store.IntegrityChecks(r.Context(), db.ID, 1); err == nil && len(list) > 0 &&
			time.Since(list[0].StartedAt) < 10*time.Second {
			writeJSON(w, http.StatusAccepted, list[0])
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"state": "starting"})
}

// GET /api/v1/databases/{id}/integrity-checks/{check}
func (a *API) getIntegrityCheck(w http.ResponseWriter, r *http.Request, _ string, db Database, _ string) {
	c, err := a.store.IntegrityCheckByID(r.Context(), r.PathValue("check"))
	if err != nil || c.DatabaseID != db.ID {
		writeErr(w, http.StatusNotFound, "no such corruption check")
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// POST /api/v1/databases/{id}/integrity-checks/{check}/cancel
func (a *API) postIntegrityCancel(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	c, err := a.store.IntegrityCheckByID(r.Context(), r.PathValue("check"))
	if err != nil || c.DatabaseID != db.ID {
		writeErr(w, http.StatusNotFound, "no such corruption check")
		return
	}
	if !a.jobs.cancel(c.ID) {
		writeErr(w, http.StatusConflict, "this corruption check is not running on this control plane")
		return
	}
	a.auditDB(r.Context(), "db.integrity_check_cancelled", "notice", email, db.Hostname,
		"Corruption check "+c.ID+" of "+db.Name+" cancelled.")
	writeJSON(w, http.StatusOK, map[string]string{"state": "cancelling"})
}

// POST /api/v1/databases/{id}/backup-tests/{test}/cancel
func (a *API) postBackupTestCancel(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	t, err := a.store.BackupTest(r.Context(), r.PathValue("test"))
	if err != nil || t.DatabaseID != db.ID {
		writeErr(w, http.StatusNotFound, "no such test restore")
		return
	}
	what := "test restore"
	if t.Kind == "verify" {
		what = "verify"
	}
	if !a.jobs.cancel(t.ID) {
		writeErr(w, http.StatusConflict, "this "+what+" is not running on this control plane")
		return
	}
	if t.Kind == "verify" {
		a.auditDB(r.Context(), "db.backup_verify_cancelled", "notice", email, db.Hostname,
			"Verify "+t.ID+" of a backup of "+db.Name+" cancelled.")
	} else {
		a.auditDB(r.Context(), "db.backup_test_cancelled", "notice", email, db.Hostname,
			"Test restore "+t.ID+" of "+db.Name+" cancelled; its copy is dropped.")
	}
	writeJSON(w, http.StatusOK, map[string]string{"state": "cancelling"})
}

// POST /api/v1/databases/{id}/backup-checks (admin): run checks against the
// live database, read only, so a typo shows when the check is saved.
func (a *API) postBackupChecks(w http.ResponseWriter, r *http.Request, actor string) {
	db, err := a.store.Database(r.Context(), r.PathValue("id"))
	if err != nil {
		a.dbErr(w, "database", err)
		return
	}
	if !checksRun(db.Engine) {
		writeErr(w, http.StatusBadRequest, "checks of your own are for Postgres, MySQL and ClickHouse databases; "+db.Name+" is "+engineName(db.Engine))
		return
	}
	var in struct {
		Checks []tunnel.TestCheck `json:"checks"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(in.Checks) == 0 {
		writeErr(w, http.StatusBadRequest, "there are no checks to run")
		return
	}
	if err := tunnel.ValidateTestChecks(in.Checks); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !db.TunnelConnected {
		writeErr(w, http.StatusConflict, "the agent on "+db.Hostname+" is not connected, so the checks cannot be tried")
		return
	}
	names := make([]string, len(in.Checks))
	for i, c := range in.Checks {
		names[i] = fmt.Sprintf("%q: %s", c.Name, c.SQL)
	}
	a.auditDB(r.Context(), "db.backup_checks_tried", "notice", actor, db.Hostname,
		fmt.Sprintf("Tried test restore checks on %s, read only: %s.", db.Name, strings.Join(names, "; ")))
	res, err := a.runChecks(r.Context(), actor, db, in.Checks)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"checks": res})
}

// GET /api/v1/databases/{id}/backups/catalog: what the server can do.
func (a *API) getBackupCatalog(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	c, err := a.backupCatalog(r.Context(), email, db)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	priv, kerr := a.backupKeyFor(r.Context())
	keyID := ""
	if kerr == nil {
		keyID = tunnel.BackupKeyID(priv.PublicKey())
	}
	writeJSON(w, http.StatusOK, map[string]any{"catalog": c, "keyId": keyID})
}

// POST /api/v1/databases/{id}/backups: back up now.
func (a *API) postBackup(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	var in struct {
		Reason      string `json:"reason"`
		Destination string `json:"destination"`
		// Kind is full (the default), differential or incremental; Format
		// is logical (this database, the default for a full) or physical
		// (the whole server). Differentials and incrementals are physical.
		Kind   string `json:"kind"`
		Format string `json:"format"`
		// Target is the backup destination the copy off the server goes
		// to; nil is the schedule's, "" the control plane's storage.
		Target *string `json:"target"`
		// Selection backs up only these schemas, tables and functions,
		// or everything but some tables (a Postgres logical full); nil is
		// the whole database.
		Selection *tunnel.BackupSelection `json:"selection"`
		// NamePattern names the copy off the server for this backup; nil
		// is the schedule's pattern, "" Argus's own naming.
		NamePattern *string `json:"namePattern"`
	}
	if r.ContentLength != 0 {
		if err := decode(r, &in); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if len(in.Reason) > 200 {
		writeErr(w, http.StatusBadRequest, "keep the reason under 200 characters")
		return
	}
	if !tunnel.ValidBackupKind(in.Kind) || !tunnel.ValidBackupFormat(in.Format) {
		writeErr(w, http.StatusBadRequest, "a backup is a full, differential or incremental one, logical or physical")
		return
	}
	plan := BackupPlan{Kind: in.Kind, Format: in.Format}.normalFor(db.Engine)
	chains := engineChains(db.Engine)
	if (!chains && (plan.Kind != tunnel.BackupKindFull || plan.Format != tunnel.BackupFormatLogical)) ||
		(chains && plan.Format != tunnel.BackupFormatLogical && plan.Format != tunnel.ChainFormat(db.Engine)) {
		writeErr(w, http.StatusBadRequest, "differential and incremental backups are for Postgres 17 or later, SQL Server, MySQL and MariaDB, for now; this database takes full backups")
		return
	}
	sched, _ := a.store.BackupSchedule(r.Context(), db.ID)
	if in.Destination == "" {
		in.Destination = tunnel.BackupDestServer
		if sched.Exists {
			in.Destination = sched.Destination
		}
	}
	if in.Target == nil {
		in.Target = &sched.TargetID
	}
	if err := a.checkBackupWhere(r.Context(), in.Destination, *in.Target); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	plan.Target = *in.Target
	if in.NamePattern != nil {
		p := strings.TrimSpace(*in.NamePattern)
		if err := ValidBackupNamePattern(p); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		plan.NamePattern = &p
	}
	if !in.Selection.Empty() {
		if !selectable(db.Engine, plan) {
			writeErr(w, http.StatusBadRequest, errNotSelectable)
			return
		}
		if err := in.Selection.Validate(); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		plan.Selection = in.Selection.Normal()
	}
	if !db.TunnelConnected {
		writeErr(w, http.StatusConflict, "the agent on "+db.Hostname+" is not connected, so nothing can run there")
		return
	}
	if list, err := a.store.Backups(r.Context(), db.ID, 1); err == nil && len(list) > 0 && list[0].State == "running" {
		writeErr(w, http.StatusConflict, ErrBackupRunning.Error())
		return
	}
	go func() {
		ctx := context.WithoutCancel(r.Context())
		if _, err := a.RunBackupPlan(ctx, db, email, in.Reason, in.Destination, plan); err != nil {
			a.log.Warn("backup failed", "database", db.ID, "by", email, "error", err)
		}
	}()
	// Give the run a moment to create its row so the console's first poll
	// sees it.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if list, err := a.store.Backups(r.Context(), db.ID, 1); err == nil && len(list) > 0 && list[0].State == "running" {
			writeJSON(w, http.StatusAccepted, list[0])
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"state": "starting"})
}

// POST /api/v1/databases/{id}/backups/{backup}/cancel
func (a *API) postBackupCancel(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	b, err := a.store.Backup(r.Context(), r.PathValue("backup"))
	if err != nil || b.DatabaseID != db.ID {
		writeErr(w, http.StatusNotFound, "no such backup")
		return
	}
	if !a.jobs.cancel(b.ID) {
		writeErr(w, http.StatusConflict, "this backup is not running on this control plane")
		return
	}
	a.auditDB(r.Context(), "db.backup_cancelled", "notice", email, db.Hostname, "Backup "+b.ID+" of "+db.Name+" cancelled.")
	writeJSON(w, http.StatusOK, map[string]string{"state": "cancelling"})
}

// DELETE /api/v1/databases/{id}/backups/{backup}
func (a *API) deleteBackupRoute(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	b, err := a.store.Backup(r.Context(), r.PathValue("backup"))
	if err != nil || b.DatabaseID != db.ID {
		writeErr(w, http.StatusNotFound, "no such backup")
		return
	}
	if b.Pinned {
		writeErr(w, http.StatusConflict, "this backup is pinned; unpin it first")
		return
	}
	// What builds on it goes with it: without it they cannot be restored.
	deps, err := a.store.BackupDependents(r.Context(), b.ID)
	if err != nil {
		a.fail(w, "backup dependents", err)
		return
	}
	for _, d := range deps {
		switch {
		case d.State == "running":
			writeErr(w, http.StatusConflict, "a backup that builds on this one is still running")
			return
		case d.Pinned:
			writeErr(w, http.StatusConflict, "a backup that builds on this one is pinned; unpin it first")
			return
		}
	}
	for _, d := range deps {
		if err := a.deleteBackup(r.Context(), db, d, email, "deleted by "+email+" with backup "+b.ID+", which it builds on"); err != nil {
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
	}
	if err := a.deleteBackup(r.Context(), db, b, email, "deleted by "+email); err != nil {
		if errors.Is(err, ErrBackupRunning) {
			writeErr(w, http.StatusConflict, "this backup is still running")
			return
		}
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/v1/databases/{id}/backups/{backup}/pin {pinned}
func (a *API) postBackupPin(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	var in struct {
		Pinned bool `json:"pinned"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	b, err := a.store.Backup(r.Context(), r.PathValue("backup"))
	if err != nil || b.DatabaseID != db.ID {
		writeErr(w, http.StatusNotFound, "no such backup")
		return
	}
	out, err := a.store.PinBackup(r.Context(), b.ID, in.Pinned)
	if err != nil {
		writeErr(w, http.StatusConflict, "only a finished backup can be pinned")
		return
	}
	verb := "unpinned"
	if in.Pinned {
		verb = "pinned"
	}
	a.auditDB(r.Context(), "db.backup_"+verb, "notice", email, db.Hostname,
		fmt.Sprintf("Backup %s of %s %s; retention %s it.", b.ID, db.Name, verb, map[bool]string{true: "skips", false: "may delete"}[in.Pinned]))
	writeJSON(w, http.StatusOK, out)
}

// GET /api/v1/databases/{id}/backups/{backup}/download: the encrypted file.
func (a *API) getBackupDownload(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	b, err := a.store.Backup(r.Context(), r.PathValue("backup"))
	if err != nil || b.DatabaseID != db.ID {
		writeErr(w, http.StatusNotFound, "no such backup")
		return
	}
	if b.State != "done" || (b.storageKey == "" && b.localPath == "") {
		writeErr(w, http.StatusConflict, "this backup has no file to download")
		return
	}
	if r.URL.Query().Get("check") == "1" {
		a.checkDownload(w, r, email, db, b)
		return
	}
	if r.URL.Query().Get("plain") == "1" {
		a.plainDownload(w, r, email, db, b)
		return
	}
	rc, err := a.openBackupFile(r.Context(), db, b, email, "download")
	if err != nil {
		a.downloadErr(w, b, err)
		return
	}
	defer rc.Close()
	// The first bytes before the headers: an agent that no longer has the
	// file says so then.
	br := bufio.NewReaderSize(rc, 1<<20)
	if _, err := br.Peek(1); err != nil {
		a.downloadErr(w, b, err)
		return
	}
	a.auditDB(r.Context(), "db.backup_downloaded", "notice", email, db.Hostname,
		fmt.Sprintf("Backup %s of %s (%d bytes, encrypted) downloaded.", b.ID, db.Name, b.Bytes))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, downloadName(db, b)))
	w.Header().Set("Cache-Control", "no-store")
	if b.Bytes > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(b.Bytes, 10))
	}
	if _, err := io.Copy(w, br); err != nil {
		a.log.Warn("backup download stopped", "backup", b.ID, "error", err)
		panic(http.ErrAbortHandler)
	}
}

// checkDownload says whether b's file can be read now, and why not if it cannot. The
// console asks first for one kept only on its server: a download link that
// fails leaves the person on a page of JSON.
func (a *API) checkDownload(w http.ResponseWriter, r *http.Request, email string, db Database, b DatabaseBackup) {
	rc, err := a.openBackupFile(r.Context(), db, b, email, "check a download")
	if err != nil {
		a.downloadErr(w, b, err)
		return
	}
	defer rc.Close()
	if _, err := io.ReadFull(rc, make([]byte, 1)); err != nil {
		a.downloadErr(w, b, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ready": true})
}

// GET /api/v1/databases/{id}/backup-schedule
func (a *API) getBackupSchedule(w http.ResponseWriter, r *http.Request, _ string, db Database, _ string) {
	s, err := a.store.BackupSchedule(r.Context(), db.ID)
	if err != nil {
		a.fail(w, "backup schedule", err)
		return
	}
	writeJSON(w, http.StatusOK, s)
}

// PUT /api/v1/databases/{id}/backup-schedule (admin)
func (a *API) putBackupSchedule(w http.ResponseWriter, r *http.Request, actor string) {
	db, err := a.store.Database(r.Context(), r.PathValue("id"))
	if err != nil {
		a.dbErr(w, "database", err)
		return
	}
	if !slices.Contains(backupEngines, db.Engine) {
		writeErr(w, http.StatusBadRequest, "backups are for Postgres, SQL Server, MySQL, MariaDB and ClickHouse databases; "+db.Name+" is "+engineName(db.Engine))
		return
	}
	var in struct {
		Enabled     bool   `json:"enabled"`
		Every       string `json:"every"`
		AtHour      int    `json:"atHour"`
		AtMinute    int    `json:"atMinute"`
		Weekday     int    `json:"weekday"`
		Destination string `json:"destination"`
		// TargetID is the backup destination; left out, it stays as it
		// was, "" is the control plane's storage.
		TargetID *string `json:"targetId"`
		KeepLast int     `json:"keepLast"`
		KeepDays int     `json:"keepDays"`
		// The test restore schedule; left out, it stays as it was.
		TestEvery   *string             `json:"testEvery"`
		TestHour    *int                `json:"testHour"`
		TestMinute  *int                `json:"testMinute"`
		TestWeekday *int                `json:"testWeekday"`
		TestChecks  *[]tunnel.TestCheck `json:"testChecks"`
		// With each scheduled test, verify every kept backup and check the
		// live database for corruption; left out, they stay as they were.
		VerifyAll *bool `json:"verifyAll"`
		Integrity *bool `json:"integrity"`
		// The differential and incremental rhythms; left out, they stay
		// as they were (off, for a schedule saved by an older console).
		DiffEvery   *string `json:"diffEvery"`
		DiffHour    *int    `json:"diffHour"`
		DiffMinute  *int    `json:"diffMinute"`
		DiffWeekday *int    `json:"diffWeekday"`
		IncrEvery   *string `json:"incrEvery"`
		IncrHour    *int    `json:"incrHour"`
		IncrMinute  *int    `json:"incrMinute"`
		IncrWeekday *int    `json:"incrWeekday"`
		// Selection makes the scheduled fulls selective; left out, it
		// stays as it was, null or empty backs up the whole database.
		Selection json.RawMessage `json:"selection"`
		// NamePattern names the copy off the server; left out, it stays
		// as it was, "" is Argus's own naming.
		NamePattern *string `json:"namePattern"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	before, _ := a.store.BackupSchedule(r.Context(), db.ID)
	target := before.TargetID
	if in.TargetID != nil {
		target = *in.TargetID
	}
	if in.Destination == tunnel.BackupDestServer {
		target = ""
	}
	if err := a.checkBackupWhere(r.Context(), in.Destination, target); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	next := BackupSchedule{DatabaseID: db.ID, Enabled: in.Enabled, Every: in.Every,
		AtHour: in.AtHour, AtMinute: in.AtMinute, Weekday: in.Weekday, Destination: in.Destination,
		TargetID: target, KeepLast: in.KeepLast, KeepDays: in.KeepDays,
		TestEvery: before.TestEvery, TestHour: before.TestHour, TestMinute: before.TestMinute,
		TestWeekday: before.TestWeekday, TestChecks: before.TestChecks, VerifyAll: before.VerifyAll, Integrity: before.Integrity,
		DiffEvery: before.DiffEvery, DiffHour: before.DiffHour, DiffMinute: before.DiffMinute, DiffWeekday: before.DiffWeekday,
		IncrEvery: before.IncrEvery, IncrHour: before.IncrHour, IncrMinute: before.IncrMinute, IncrWeekday: before.IncrWeekday,
		Selection: before.Selection, NamePattern: before.NamePattern}
	if in.NamePattern != nil {
		next.NamePattern = strings.TrimSpace(*in.NamePattern)
	}
	if len(in.Selection) > 0 {
		var sel *tunnel.BackupSelection
		if err := json.Unmarshal(in.Selection, &sel); err != nil {
			writeErr(w, http.StatusBadRequest, "selection: "+err.Error())
			return
		}
		next.Selection = sel
	}
	if !next.Selection.Empty() && db.Engine != tunnel.EnginePostgres {
		writeErr(w, http.StatusBadRequest, "picking or leaving out tables is for Postgres databases, for now; "+db.Name+" is "+engineName(db.Engine))
		return
	}
	for _, f := range []struct {
		in  *int
		out *int
	}{{in.DiffHour, &next.DiffHour}, {in.DiffMinute, &next.DiffMinute}, {in.DiffWeekday, &next.DiffWeekday},
		{in.IncrHour, &next.IncrHour}, {in.IncrMinute, &next.IncrMinute}, {in.IncrWeekday, &next.IncrWeekday}} {
		if f.in != nil {
			*f.out = *f.in
		}
	}
	if in.DiffEvery != nil {
		next.DiffEvery = *in.DiffEvery
	}
	if in.IncrEvery != nil {
		next.IncrEvery = *in.IncrEvery
	}
	if next.Chains() && !engineChains(db.Engine) {
		writeErr(w, http.StatusBadRequest, "differential and incremental backups are for Postgres 17 or later, SQL Server, MySQL and MariaDB, for now; "+db.Name+" is "+engineName(db.Engine))
		return
	}
	if !before.Exists && in.TestEvery == nil {
		// An older console saving a first schedule: tests stay off until
		// someone turns them on.
		next.TestEvery = "off"
	}
	if in.TestEvery != nil {
		next.TestEvery = *in.TestEvery
	}
	if in.VerifyAll != nil {
		next.VerifyAll = *in.VerifyAll
	}
	if in.Integrity != nil {
		next.Integrity = *in.Integrity
	}
	if in.TestHour != nil {
		next.TestHour = *in.TestHour
	}
	if in.TestMinute != nil {
		next.TestMinute = *in.TestMinute
	}
	if in.TestWeekday != nil {
		next.TestWeekday = *in.TestWeekday
	}
	if in.TestChecks != nil {
		next.TestChecks = *in.TestChecks
	}
	if !checksRun(db.Engine) && len(next.TestChecks) > 0 {
		// SQL Server has no read-only transaction to run one in; its tests
		// are Argus's own checks and DBCC CHECKDB over the copy.
		writeErr(w, http.StatusBadRequest, "checks of your own are for Postgres, MySQL and ClickHouse test restores; "+
			db.Name+" is "+engineName(db.Engine)+", whose test restores run DBCC CHECKDB over the copy instead")
		return
	}
	out, err := a.store.SetBackupSchedule(r.Context(), next, actor)
	if err != nil {
		a.dbErr(w, "backup schedule", err)
		return
	}
	a.auditDB(r.Context(), "db.backup_schedule_changed", "notice", actor, db.Hostname,
		fmt.Sprintf("Backup schedule of %s changed: was %s (keep %d, %s), now %s (keep %d%s, %s).", db.Name,
			before.Describe(), before.KeepLast, a.describeDest(r.Context(), before.Destination, before.TargetID), out.Describe(), out.KeepLast,
			map[bool]string{true: fmt.Sprintf(" and %d days", out.KeepDays), false: ""}[out.KeepDays > 0],
			a.describeDest(r.Context(), out.Destination, out.TargetID)))
	if before.NamePattern != out.NamePattern {
		a.auditDB(r.Context(), "db.backup_schedule_changed", "notice", actor, db.Hostname,
			fmt.Sprintf("Backups of %s that leave the server are now named %s (were %s).", db.Name,
				describeNamePattern(out.NamePattern), describeNamePattern(before.NamePattern)))
	}
	if !sameSelection(before.Selection, out.Selection) {
		a.auditDB(r.Context(), "db.backup_schedule_changed", "notice", actor, db.Hostname,
			fmt.Sprintf("Scheduled backups of %s now hold %s (were %s).", db.Name, describeSelection(out.Selection), describeSelection(before.Selection)))
	}
	if before.TestEvery != out.TestEvery || before.TestHour != out.TestHour || before.TestMinute != out.TestMinute ||
		before.TestWeekday != out.TestWeekday || !sameChecks(before.TestChecks, out.TestChecks) {
		a.auditDB(r.Context(), "db.backup_test_schedule_changed", "notice", actor, db.Hostname,
			fmt.Sprintf("Test restores of %s changed: were %s with checks %s, now %s with checks %s.", db.Name,
				describeTestsOf(before), describeChecks(before.TestChecks), out.DescribeTests(), describeChecks(out.TestChecks)))
	}
	if before.VerifyAll != out.VerifyAll || before.Integrity != out.Integrity {
		onOff := map[bool]string{true: "on", false: "off"}
		a.auditDB(r.Context(), "db.backup_test_schedule_changed", "notice", actor, db.Hostname,
			fmt.Sprintf("With each scheduled test of %s: verifying every kept backup is %s (was %s), the corruption check of the live database is %s (was %s).",
				db.Name, onOff[out.VerifyAll], onOff[before.VerifyAll], onOff[out.Integrity], onOff[before.Integrity]))
	}
	writeJSON(w, http.StatusOK, out)
}

// describeTestsOf is "off" for a schedule never saved: its tests are a
// default the console offers, not something that ran.
func describeTestsOf(s BackupSchedule) string {
	if !s.Exists {
		return "off"
	}
	return s.DescribeTests()
}

func sameChecks(a, b []tunnel.TestCheck) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func describeChecks(c []tunnel.TestCheck) string {
	if len(c) == 0 {
		return "none of the admins'"
	}
	parts := make([]string, len(c))
	for i, x := range c {
		parts[i] = fmt.Sprintf("%q: %s", x.Name, x.SQL)
	}
	return "[" + strings.Join(parts, "; ") + "]"
}

// stopAtRule says why a restore cannot stop at t inside backup b, or "".
// SQL Server stops a log backup's restore at a moment (STOPAT); the moment
// must be inside this log backup, after the backup it builds on. The agent
// checks again against the log itself.
func (a *API) stopAtRule(ctx context.Context, db Database, b DatabaseBackup, t time.Time) string {
	if db.Engine != tunnel.EngineMSSQL && db.Engine != tunnel.EngineMySQL {
		return "only SQL Server, MySQL and MariaDB restore to a moment between backups"
	}
	if b.Kind != tunnel.BackupKindIncremental || b.BaseID == "" {
		return "a restore to a moment starts from the log backup taken after it"
	}
	base, err := a.store.Backup(ctx, b.BaseID)
	if err != nil {
		return "the backup this one builds on is gone, so it cannot be restored to a moment"
	}
	end := b.StartedAt
	if b.FinishedAt != nil {
		end = *b.FinishedAt
	}
	if !t.After(base.StartedAt) || t.After(end) {
		return fmt.Sprintf("this log backup covers %s to %s (UTC); pick a moment in between",
			base.StartedAt.UTC().Format(time.DateTime), end.UTC().Format(time.DateTime))
	}
	return ""
}

func stopAtWords(t *time.Time) string {
	if t == nil {
		return ""
	}
	return ", as it was at " + t.Local().Format("Jan 2, 15:04:05")
}

// POST /api/v1/databases/{id}/backups/{backup}/restore
func (a *API) postRestore(w http.ResponseWriter, r *http.Request, email string, db Database, level string) {
	b, err := a.store.Backup(r.Context(), r.PathValue("backup"))
	if err != nil || b.DatabaseID != db.ID {
		writeErr(w, http.StatusNotFound, "no such backup")
		return
	}
	var in struct {
		Mode    string `json:"mode"`
		NewName string `json:"newName"`
		Reason  string `json:"reason"`
		// Confirm is the database's name, typed, for a replace.
		Confirm string `json:"confirm"`
		// StopAt stops a SQL Server restore at a moment inside this log
		// backup.
		StopAt *time.Time `json:"stopAt"`
		// TargetDatabaseID restores into a new database on that
		// database's server instead of this one's (backup_elsewhere.go).
		TargetDatabaseID string `json:"targetDatabaseId"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if b.State != "done" {
		writeErr(w, http.StatusConflict, "only a finished backup can be restored")
		return
	}
	if in.StopAt != nil {
		if why := a.stopAtRule(r.Context(), db, b, *in.StopAt); why != "" {
			writeErr(w, http.StatusBadRequest, why)
			return
		}
	}
	if in.Mode == tunnel.RestoreReplace && b.Selection != nil {
		writeErr(w, http.StatusBadRequest, "this backup holds only "+b.Selection.Describe()+
			", so it restores into a new database; copy what you need from there")
		return
	}
	if in.Mode == tunnel.RestoreReplace && db.Engine == tunnel.EngineClickHouse {
		writeErr(w, http.StatusBadRequest, "a ClickHouse restore goes into a new database for now; restore into a new one, then EXCHANGE TABLES or point the application at it")
		return
	}
	if in.Mode == tunnel.RestoreReplace && db.Engine == tunnel.EngineMongoDB {
		writeErr(w, http.StatusBadRequest, "a MongoDB restore goes into a new database for now; restore into a new one, check it, then point the application at it")
		return
	}
	// Onto another server: a new database there, beside one the person
	// holds Owner on; the agent there is the one that must be connected.
	on, target := db, (*string)(nil)
	if in.TargetDatabaseID != "" && in.TargetDatabaseID != db.ID {
		if in.Mode != tunnel.RestoreNew {
			writeErr(w, http.StatusBadRequest, "a restore onto another server goes into a new database")
			return
		}
		if why := remoteRestoreRule(db, b); why != "" {
			writeErr(w, http.StatusConflict, why)
			return
		}
		sess, _ := a.authenticate(r)
		t, code, why := a.restoreTarget(r.Context(), email, sess.Role, db, in.TargetDatabaseID)
		if code != 0 {
			writeErr(w, code, why)
			return
		}
		if !sameServer(t, db) {
			on, target = t, &t.ID
		}
	}
	if !on.TunnelConnected {
		writeErr(w, http.StatusConflict, "the agent on "+on.Hostname+" is not connected, so nothing can run there")
		return
	}
	switch in.Mode {
	case tunnel.RestoreNew:
		if tunnel.LevelRank(level) < tunnel.LevelRank(tunnel.LevelOwner) {
			writeErr(w, http.StatusForbidden, "restoring into a new database needs Owner access to "+db.Name)
			return
		}
		in.NewName = strings.TrimSpace(in.NewName)
		if !tunnel.ValidBackupDBName(db.Engine, in.NewName) || strings.HasPrefix(in.NewName, tunnel.TestDBPrefix) {
			writeErr(w, http.StatusBadRequest, restoreNameRule(db.Engine))
			return
		}
		if in.NewName == on.Name {
			writeErr(w, http.StatusBadRequest, "that is the existing database's name; pick another, or replace it")
			return
		}
		row, err := a.store.CreateRestore(r.Context(), DatabaseRestore{BackupID: b.ID, DatabaseID: db.ID, Mode: in.Mode,
			NewName: in.NewName, RequestedBy: email, Reason: in.Reason, State: "running", StopAt: in.StopAt, TargetDatabaseID: target})
		if err != nil {
			a.dbErr(w, "restore", err)
			return
		}
		go func() {
			if _, err := a.RunRestore(context.WithoutCancel(r.Context()), db, b, row, ""); err != nil {
				a.log.Warn("restore failed", "restore", row.ID, "error", err)
			}
		}()
		writeJSON(w, http.StatusAccepted, row)
	case tunnel.RestoreReplace:
		if level != tunnel.LevelDBA {
			writeErr(w, http.StatusForbidden, "replacing "+db.Name+" needs DBA access")
			return
		}
		if in.Confirm != db.Name {
			writeErr(w, http.StatusBadRequest, "type the database's name, "+db.Name+", to confirm")
			return
		}
		if len(strings.TrimSpace(in.Reason)) < 10 {
			writeErr(w, http.StatusBadRequest, "say why, in at least 10 characters; approvers see it")
			return
		}
		row, err := a.store.CreateRestore(r.Context(), DatabaseRestore{BackupID: b.ID, DatabaseID: db.ID, Mode: in.Mode,
			RequestedBy: email, Reason: in.Reason, State: "pending", StopAt: in.StopAt})
		if err != nil {
			a.dbErr(w, "restore", err)
			return
		}
		req, err := a.store.CreateRequest(r.Context(), AccessRequest{RequesterEmail: email, AssetHostnames: []string{db.Hostname},
			Principal: "db:restore", Justification: "Replace " + db.Name + " from the backup of " +
				b.StartedAt.Local().Format("Jan 2, 15:04") + stopAtWords(in.StopAt) + ": " + in.Reason, DurationMinutes: restoreApprovalMin})
		if err != nil {
			a.fail(w, "restore request", err)
			return
		}
		if err := a.store.LinkRestoreRequest(r.Context(), row.ID, req.ID); err != nil {
			a.fail(w, "restore request", err)
			return
		}
		a.auditDB(r.Context(), "db.restore_requested", "notice", email, db.Hostname,
			fmt.Sprintf("Asked to replace %s from backup %s (taken %s): %s. Waiting for an approver (request %s).",
				db.Name, b.ID, b.StartedAt.UTC().Format(time.RFC3339), in.Reason, req.ID))
		if _, ok := a.approveByPolicy(r.Context(), req, db.Label, "Replaced "+db.Name+" from backup "+b.ID); !ok {
			a.alertRequestWaiting(r.Context(), req)
		}
		row, _ = a.store.Restore(r.Context(), row.ID)
		writeJSON(w, http.StatusAccepted, row)
	default:
		writeErr(w, http.StatusBadRequest, "mode must be new or replace")
	}
}

// POST /api/v1/databases/{id}/restores/{restore}/undo: put the kept copy back.
func (a *API) postRestoreUndo(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	rs, err := a.store.Restore(r.Context(), r.PathValue("restore"))
	if err != nil || rs.DatabaseID != db.ID {
		writeErr(w, http.StatusNotFound, "no such restore")
		return
	}
	if rs.State != "done" || rs.RenamedTo == "" || rs.KeptDropped {
		writeErr(w, http.StatusConflict, "there is no kept copy to put back")
		return
	}
	var in struct {
		Confirm string `json:"confirm"`
	}
	if err := decode(r, &in); err != nil || in.Confirm != db.Name {
		writeErr(w, http.StatusBadRequest, "type the database's name, "+db.Name+", to confirm")
		return
	}
	if err := a.keptCopy(r.Context(), email, db, rs, true); err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	out, _ := a.store.Restore(r.Context(), rs.ID)
	writeJSON(w, http.StatusOK, out)
}

// POST /api/v1/databases/{id}/restores/{restore}/cancel
func (a *API) postRestoreCancel(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	rs, err := a.store.Restore(r.Context(), r.PathValue("restore"))
	if err != nil || rs.DatabaseID != db.ID {
		writeErr(w, http.StatusNotFound, "no such restore")
		return
	}
	if !a.jobs.cancel(rs.ID) {
		writeErr(w, http.StatusConflict, "this restore is not running on this control plane")
		return
	}
	a.auditDB(r.Context(), "db.restore_cancelled", "notice", email, db.Hostname, "Restore "+rs.ID+" of "+db.Name+" cancelled.")
	writeJSON(w, http.StatusOK, map[string]string{"state": "cancelling"})
}

// restoreApproved runs a replace once its request is approved. Called from
// the decision route.
func (a *API) restoreApproved(ctx context.Context, requestID, decidedBy string) {
	rs, err := a.store.RestoreByRequest(ctx, requestID)
	if err != nil {
		return
	}
	if rs.State != "pending" {
		return
	}
	db, err := a.store.Database(ctx, rs.DatabaseID)
	if err != nil {
		return
	}
	b, err := a.store.Backup(ctx, rs.BackupID)
	if err != nil {
		return
	}
	a.auditDB(ctx, "db.restore_approved", "notice", decidedBy, db.Hostname,
		fmt.Sprintf("Approved replacing %s from backup %s, asked by %s.", db.Name, b.ID, rs.RequestedBy))
	go func() {
		if _, err := a.RunRestore(context.WithoutCancel(ctx), db, b, rs, requestID); err != nil {
			a.log.Warn("approved restore failed", "restore", rs.ID, "error", err)
		}
	}()
}

// restoreDenied records the denial on the restore row.
// restoreCancelled ends the restore a cancelled request stood for.
func (a *API) restoreCancelled(ctx context.Context, requestID, by string) {
	rs, err := a.store.RestoreByRequest(ctx, requestID)
	if err != nil || rs.State != "pending" {
		return
	}
	_, _ = a.store.FinishRestore(ctx, rs.ID, tunnel.BackupResult{Stage: "approval", Error: "cancelled by " + by + " before it was decided"}, 0, "")
	_ = a.store.SetRestoreState(ctx, rs.ID, "cancelled", "approval", "")
	a.auditDB(ctx, "db.restore_cancelled", "info", by, rs.Hostname,
		fmt.Sprintf("Cancelled replacing %s from backup %s before it was decided.", rs.DBName, rs.BackupID))
}

func (a *API) restoreDenied(ctx context.Context, requestID, decidedBy, note string) {
	rs, err := a.store.RestoreByRequest(ctx, requestID)
	if err != nil || rs.State != "pending" {
		return
	}
	_, _ = a.store.FinishRestore(ctx, rs.ID, tunnel.BackupResult{Stage: "approval", Error: "denied by " + decidedBy + ": " + note}, 0, "")
	_ = a.store.SetRestoreState(ctx, rs.ID, "denied", "approval", "")
	a.auditDB(ctx, "db.restore_denied", "notice", decidedBy, rs.Hostname,
		fmt.Sprintf("Denied replacing %s from backup %s, asked by %s: %s", rs.DBName, rs.BackupID, rs.RequestedBy, note))
}

// engineChains says whether an engine takes differential and incremental
// backups that build on a full.
func engineChains(engine string) bool {
	switch engine {
	case tunnel.EnginePostgres, tunnel.EngineMSSQL, tunnel.EngineMySQL:
		return true
	}
	return false
}

// describeSelection is what a backup holds, for the audit log: the whole
// database, or the schemas, tables and functions by name.
func describeSelection(sel *tunnel.BackupSelection) string {
	if sel.Empty() {
		return "the whole database"
	}
	var parts []string
	if len(sel.Schemas) > 0 {
		parts = append(parts, "schemas "+strings.Join(sel.Schemas, ", "))
	}
	names := func(os []tunnel.BackupObject) string {
		out := make([]string, len(os))
		for i, o := range os {
			out[i] = o.String()
		}
		return strings.Join(out, ", ")
	}
	if len(sel.Tables) > 0 {
		parts = append(parts, "tables "+names(sel.Tables))
	}
	if len(sel.Functions) > 0 {
		parts = append(parts, "functions "+names(sel.Functions))
	}
	if sel.Except() {
		parts = append(parts, "everything")
	}
	if len(sel.ExcludeTables) > 0 {
		parts = append(parts, "but tables "+names(sel.ExcludeTables))
	}
	if len(sel.ExcludeData) > 0 {
		parts = append(parts, "without the rows of "+names(sel.ExcludeData))
	}
	return strings.Join(parts, "; ")
}

func sameSelection(a, b *tunnel.BackupSelection) bool {
	return describeSelection(a.Normal()) == describeSelection(b.Normal())
}

// GET /api/v1/databases/{id}/backups/objects: the schemas, tables and
// functions a selective backup can pick from.
func (a *API) getBackupObjects(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	if !db.TunnelConnected {
		writeErr(w, http.StatusConflict, "the agent on "+db.Hostname+" is not connected, so it cannot say what "+db.Name+" holds")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	objs, err := a.backupObjects(ctx, email, db)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, objs)
}
