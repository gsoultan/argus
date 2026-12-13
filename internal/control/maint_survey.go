package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus"
)

/*
The maintenance survey: what each Postgres database's statistics say about
its tables, indexes, sequences and transaction ID age, read by its agent
(tunnel.PGMaintSurvey) every six hours, or when someone asks, and kept in
db_maint_survey, one row per database. maint_due.go turns the latest into
the Due list; the alerts below ring for the two things that stop writes:
transaction ID wraparound and a sequence running out.

A survey that fails keeps the last good one and says why beside it.
*/

const (
	// MaintSurveyInterval is how often the loop looks for databases due a
	// survey.
	MaintSurveyInterval = 10 * time.Minute
	// maintSurveyEvery is how old a survey gets before the next.
	maintSurveyEvery = 6 * time.Hour
	// maintSurveyRetry is how soon a failed survey is tried again.
	maintSurveyRetry = time.Hour
	// maintSurveyAskGap is how soon after one survey someone may ask for
	// another.
	maintSurveyAskGap = 15 * time.Minute
	// maintSurveyWait bounds one survey; the agent gives its helper two
	// minutes.
	maintSurveyWait = 3 * time.Minute
)

// Transaction ID age at which the database's alert rings. Postgres stops
// accepting writes at about 2.1 billion.
const (
	maintWrapWarn     = 1_200_000_000
	maintWrapCritical = 1_600_000_000
)

// maintSurvey is the stored survey of one database: Facts for Postgres,
// MS for SQL Server, My for MySQL and MariaDB, Mo for MongoDB with the
// validate runs Argus made on it, Ch for ClickHouse, Rd for Redis and Valkey.
type maintSurvey struct {
	ReadAt *time.Time
	Facts  *tunnel.PGMaintSurvey
	MS     *tunnel.MSMaintSurvey
	My     *tunnel.MyMaintSurvey
	Mo     *tunnel.MoMaintSurvey
	Ch     *tunnel.ChMaintSurvey
	Rd     *tunnel.RdMaintSurvey
	// MoValidated is MongoDB's last validate run on each collection.
	MoValidated map[string]moValidated
	Error       string
	TriedAt     time.Time
	Alerted     []string
}

// has says the survey holds facts to work from.
func (m maintSurvey) has() bool {
	return (m.Facts != nil || m.MS != nil || m.My != nil || m.Mo != nil || m.Ch != nil || m.Rd != nil) && m.ReadAt != nil
}

// due is the Due list of the stored facts.
func (m maintSurvey) due() []MaintDue {
	switch {
	case m.ReadAt == nil:
	case m.Facts != nil:
		return maintDue(m.Facts, *m.ReadAt)
	case m.MS != nil:
		return msMaintDue(m.MS, *m.ReadAt)
	case m.My != nil:
		return myMaintDue(m.My, *m.ReadAt)
	case m.Mo != nil:
		return moMaintDue(m.Mo, m.MoValidated, time.Now())
	case m.Ch != nil:
		return chMaintDue(m.Ch, *m.ReadAt)
	case m.Rd != nil:
		return rdMaintDue(m.Rd)
	}
	return []MaintDue{}
}

// surveying says a survey was started and has not ended.
func (m maintSurvey) surveying(now time.Time) bool {
	return m.Error == "" && (m.ReadAt == nil || m.TriedAt.After(*m.ReadAt)) && now.Sub(m.TriedAt) < maintSurveyWait+time.Minute
}

/* ── Store ──────────────────────────────────────────────────────────────── */

// MaintSurvey reads a database's latest survey; false when it has none.
func (s *Store) MaintSurvey(ctx context.Context, dbID string) (maintSurvey, bool, error) {
	var (
		m     maintSurvey
		facts []byte
	)
	err := s.db(ctx).QueryRow(ctx, `SELECT read_at, facts, error, tried_at, alerted
		FROM db_maint_survey WHERE database_id = $1::uuid`, dbID).Scan(&m.ReadAt, &facts, &m.Error, &m.TriedAt, &m.Alerted)
	if errors.Is(err, caduceus.ErrNoRows) {
		return m, false, nil
	}
	if err != nil {
		return m, false, err
	}
	if len(facts) > 0 && string(facts) != "null" {
		// Postgres's facts carry versionNum, SQL Server's an edition,
		// MongoDB's ttlMonitor, ClickHouse's partsToThrow, Redis's
		// autoRewritePct, and MySQL's none of them.
		var probe struct {
			VersionNum   *int    `json:"versionNum"`
			Edition      *string `json:"edition"`
			TTLMonitor   *bool   `json:"ttlMonitor"`
			PartsToThrow *int64  `json:"partsToThrow"`
			AutoRewrite  *int64  `json:"autoRewritePct"`
		}
		_ = json.Unmarshal(facts, &probe)
		switch {
		case probe.VersionNum != nil:
			var f tunnel.PGMaintSurvey
			if json.Unmarshal(facts, &f) == nil {
				m.Facts = &f
			}
		case probe.TTLMonitor != nil:
			var f tunnel.MoMaintSurvey
			if json.Unmarshal(facts, &f) == nil {
				m.Mo = &f
				if m.MoValidated, err = s.MoValidated(ctx, dbID); err != nil {
					return m, false, err
				}
			}
		case probe.PartsToThrow != nil:
			var f tunnel.ChMaintSurvey
			if json.Unmarshal(facts, &f) == nil {
				m.Ch = &f
			}
		case probe.AutoRewrite != nil:
			var f tunnel.RdMaintSurvey
			if json.Unmarshal(facts, &f) == nil {
				m.Rd = &f
			}
		case probe.Edition == nil:
			var f tunnel.MyMaintSurvey
			if json.Unmarshal(facts, &f) == nil {
				m.My = &f
			}
		default:
			var f tunnel.MSMaintSurvey
			if json.Unmarshal(facts, &f) == nil {
				m.MS = &f
			}
		}
	}
	return m, true, nil
}

// ClaimMaintSurvey marks a survey of dbID started, unless one was tried
// within gap (retry, after a failed one): false then. Being one statement,
// it also keeps two control planes from surveying the same database.
func (s *Store) ClaimMaintSurvey(ctx context.Context, dbID string, gap, retry time.Duration) (bool, error) {
	var one int
	err := s.db(ctx).QueryRow(ctx, `INSERT INTO db_maint_survey (database_id) VALUES ($1::uuid)
		ON CONFLICT (database_id) DO UPDATE SET tried_at = now(), error = ''
		WHERE db_maint_survey.tried_at < now() - CASE WHEN db_maint_survey.error = '' THEN $2::interval ELSE $3::interval END
		RETURNING 1`, dbID, gap.String(), retry.String()).Scan(&one)
	if errors.Is(err, caduceus.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// PutMaintSurvey records how a survey ended: its facts (a
// *tunnel.PGMaintSurvey, *tunnel.MSMaintSurvey, *tunnel.MyMaintSurvey,
// *tunnel.MoMaintSurvey, *tunnel.ChMaintSurvey or *tunnel.RdMaintSurvey), or why there are none,
// which keeps the last good facts.
func (s *Store) PutMaintSurvey(ctx context.Context, dbID string, facts any, errText string) error {
	var f *string
	if facts != nil && !reflect.ValueOf(facts).IsNil() {
		b, err := json.Marshal(facts)
		if err != nil {
			return err
		}
		v := string(b)
		f = &v
	}
	_, err := s.db(ctx).Exec(ctx, `UPDATE db_maint_survey SET
		read_at = CASE WHEN $2::jsonb IS NULL THEN read_at ELSE now() END,
		facts = coalesce($2::jsonb, facts), error = $3
		WHERE database_id = $1::uuid`, dbID, f, errText)
	return err
}

// SetMaintAlerted records which survey alerts are open for dbID.
func (s *Store) SetMaintAlerted(ctx context.Context, dbID string, keys []string) error {
	if keys == nil {
		keys = []string{}
	}
	_, err := s.db(ctx).Exec(ctx, `UPDATE db_maint_survey SET alerted = $2 WHERE database_id = $1::uuid`, dbID, keys)
	return err
}

/* ── Survey ─────────────────────────────────────────────────────────────── */

// RunMaintSurveys surveys every organization's Postgres databases as they
// fall due, until ctx ends.
func (a *API) RunMaintSurveys(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		err := a.store.ForEachTenant(ctx, func(tctx context.Context, _ *Tenant) {
			a.SurveyDueMaint(tctx)
		})
		if err != nil {
			a.log.Error("maintenance survey", "error", err)
		}
	}
}

// SurveyDueMaint surveys the databases of the organization on ctx whose
// survey is due, one at a time.
func (a *API) SurveyDueMaint(ctx context.Context) {
	dbs, err := a.store.Databases(ctx, "")
	if err != nil {
		a.log.Error("maintenance survey: cannot list databases", "error", err)
		return
	}
	for _, db := range dbs {
		if ctx.Err() != nil {
			return
		}
		if !maintSurveys(db) {
			continue
		}
		ok, err := a.store.ClaimMaintSurvey(ctx, db.ID, maintSurveyEvery, maintSurveyRetry)
		if err != nil || !ok {
			continue
		}
		a.SurveyMaint(ctx, db)
	}
}

// maintSurveys says db is one the survey reads: Postgres or SQL Server,
// with its agent connected.
func maintSurveys(db Database) bool {
	return maintEngine(db.Engine) && db.TunnelConnected
}

// maintEngines are the engines with a Maintenance panel.
var maintEngines = []string{tunnel.EnginePostgres, tunnel.EngineMSSQL, tunnel.EngineMySQL, tunnel.EngineMongoDB, tunnel.EngineClickHouse,
	tunnel.EngineRedis}

// maintEngine says engine has a Maintenance panel.
func maintEngine(engine string) bool {
	return engine == "" || slices.Contains(maintEngines, engine)
}

// SurveyMaint reads db's survey through its agent, stores it and rings or
// closes its alerts. The survey must have been claimed.
func (a *API) SurveyMaint(ctx context.Context, db Database) {
	octx, cancel := context.WithTimeout(ctx, maintSurveyWait)
	defer cancel()
	res, err := a.replicaJob(octx, "system", db, tunnel.GrantBackup{Job: tunnel.BackupJobMaintSurvey, Reason: "maintenance survey"}, nil)
	if err == nil && !res.OK {
		err = errors.New(res.Error)
	}
	if err == nil && res.MaintSurvey == nil && res.MSMaintSurvey == nil && res.MyMaintSurvey == nil && res.MoMaintSurvey == nil && res.ChMaintSurvey == nil &&
		res.RdMaintSurvey == nil {
		err = errors.New("the agent sent no survey")
	}
	if err != nil {
		if perr := a.store.PutMaintSurvey(ctx, db.ID, nil, maintAgentError(db, err)); perr != nil {
			a.log.Error("maintenance survey: could not record it", "database", db.ID, "error", perr)
		}
		return
	}
	// The alerts first: recording the survey is what tells the console it
	// has ended, and by then its alerts should be in the bell.
	var facts any = res.MaintSurvey
	wants := maintAlertsFor(db, res.MaintSurvey)
	switch {
	case res.MSMaintSurvey != nil:
		facts, wants = res.MSMaintSurvey, msMaintAlertsFor(db, res.MSMaintSurvey, time.Now())
	case res.MyMaintSurvey != nil:
		// MySQL's Due list rings no alert: nothing it finds stops the
		// server or loses data.
		facts, wants = res.MyMaintSurvey, nil
	case res.MoMaintSurvey != nil:
		// Nor MongoDB's: a validate that finds damage fails its run,
		// which is where that is told.
		facts, wants = res.MoMaintSurvey, nil
	case res.ChMaintSurvey != nil:
		facts, wants = res.ChMaintSurvey, chMaintAlertsFor(db, res.ChMaintSurvey)
	case res.RdMaintSurvey != nil:
		// Nor Redis's: its own alerts watch memory and persistence.
		facts, wants = res.RdMaintSurvey, nil
	}
	a.maintSurveyAlerts(ctx, db, wants)
	if err := a.store.PutMaintSurvey(ctx, db.ID, facts, ""); err != nil {
		a.log.Error("maintenance survey: could not record it", "database", db.ID, "error", err)
	}
}

/* ── Alerts ─────────────────────────────────────────────────────────────── */

// maintAlertWant is one alert a survey calls for.
type maintAlertWant struct {
	// Key is what is stored in alerted: it changes when the alert should
	// ring again, as a wraparound warning becoming critical.
	Key, Subject, Severity, Title, Detail string
}

// maintAlertsFor works out the alerts a survey calls for.
func maintAlertsFor(db Database, s *tunnel.PGMaintSurvey) []maintAlertWant {
	var out []maintAlertWant
	if s == nil || s.InRecovery {
		return out
	}
	if age := s.DatabaseXIDAge; age >= maintWrapWarn {
		sev := "warning"
		if age >= maintWrapCritical {
			sev = "critical"
		}
		out = append(out, maintAlertWant{Key: "wrap:" + sev, Subject: "maint-wrap:" + db.ID, Severity: sev,
			Title: fmt.Sprintf("%s is %s transactions from wraparound", db.Name, millions(dueWrapStop-age)),
			Detail: fmt.Sprintf("Its oldest unfrozen transaction is %s old. Postgres stops accepting writes at about %s to protect itself. "+
				"Freeze the oldest tables from Maintenance (Due lists them), and end any transaction left open for hours.",
				millions(age), millions(dueWrapStop))})
	}
	for _, q := range s.Sequences {
		if q.Max <= 0 || float64(q.Last) < dueSeqWarn*float64(q.Max) {
			continue
		}
		name := q.Schema + "." + q.Name
		out = append(out, maintAlertWant{Key: "seq:" + name, Subject: "maint-seq:" + db.ID + ":" + name, Severity: "warning",
			Title: fmt.Sprintf("Sequence %s on %s is %s used", name, db.Name, duePct(float64(q.Last)/float64(q.Max))),
			Detail: fmt.Sprintf("It is at %s of %s. When it runs out, every insert that needs a new value fails; "+
				"change it, and the column it fills, to bigint before then.", dueCount(q.Last), dueCount(q.Max))})
	}
	return out
}

// maintSurveyAlerts rings the alerts a new survey calls for that are not
// open yet, and closes the open ones it no longer calls for.
func (a *API) maintSurveyAlerts(ctx context.Context, db Database, wants []maintAlertWant) {
	m, _, err := a.store.MaintSurvey(ctx, db.ID)
	if err != nil {
		a.log.Error("maintenance survey: cannot read its alerts", "database", db.ID, "error", err)
		return
	}
	now := make([]string, 0, len(wants))
	subjects := map[string]bool{}
	for _, w := range wants {
		now = append(now, w.Key)
		subjects[w.Subject] = true
		if slices.Contains(m.Alerted, w.Key) {
			continue
		}
		// A warning that became critical: one alert, the newer.
		a.closeAlerts(ctx, w.Subject, "Superseded by a newer reading")
		a.maintAlert(ctx, db, w)
	}
	for _, k := range m.Alerted {
		if slices.ContainsFunc(wants, func(w maintAlertWant) bool { return w.Key == k }) {
			continue
		}
		subject := maintAlertSubject(db.ID, k)
		if subjects[subject] {
			continue
		}
		a.closeAlerts(ctx, subject, "Cleared: the latest survey no longer finds it")
		a.auditDB(ctx, "db.maint_alert_cleared", "info", "system", db.Hostname,
			fmt.Sprintf("Maintenance alert on %s cleared by the latest survey (%s).", db.Name, k))
	}
	if err := a.store.SetMaintAlerted(ctx, db.ID, now); err != nil {
		a.log.Error("maintenance survey: cannot record its alerts", "database", db.ID, "error", err)
	}
}

// maintAlertSubject is the subject an alert key was raised under.
func maintAlertSubject(dbID, key string) string {
	if name, ok := strings.CutPrefix(key, "seq:"); ok {
		return "maint-seq:" + dbID + ":" + name
	}
	for _, k := range []string{"checkdb", "suspect", "chparts"} {
		if strings.HasPrefix(key, k+":") {
			return "maint-" + k + ":" + dbID
		}
	}
	return "maint-wrap:" + dbID
}

// maintAlert rings one survey alert: in the bell for administrators and,
// like a backup that needs them, on the organization's channels.
func (a *API) maintAlert(ctx context.Context, db Database, w maintAlertWant) {
	a.raiseAlert(ctx, ConsoleAlert{Kind: AlertBackup, Severity: w.Severity, Audience: AudienceAdmins,
		Title: w.Title, Detail: w.Detail, Link: "/databases/" + db.ID + "?panel=maintenance", Subject: w.Subject})
	a.auditDB(ctx, "db.maint_alert", w.Severity, "system", db.Hostname, w.Title+". "+w.Detail)
	if a.Alerts != nil {
		a.Alerts.SecurityEvent("Argus: "+w.Title, w.Detail)
	}
	if t, _ := a.telegramForKind(ctx, TelegramRouteBackup); t.bot != nil {
		icon := "⚠️"
		if w.Severity == "critical" {
			icon = "🚨"
		}
		a.queueTelegram(ctx, t, telegramText(icon, w.Title, w.Detail), "Open in Argus",
			a.consoleLinkTo("/databases/"+db.ID+"?panel=maintenance"), "maint "+w.Subject)
	}
}

/* ── API ────────────────────────────────────────────────────────────────── */

// POST /api/v1/databases/{id}/maintenance/survey: survey now, at most once
// every 15 minutes. It answers at once; the survey takes up to a few
// minutes, and the panel's read says when it has ended.
func (a *API) postMaintSurvey(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	if !db.TunnelConnected {
		writeErr(w, http.StatusConflict, "the agent on "+db.Hostname+" is not connected, so nothing can be read there")
		return
	}
	ok, err := a.store.ClaimMaintSurvey(r.Context(), db.ID, maintSurveyAskGap, 0)
	if err != nil {
		a.fail(w, "maintenance survey", err)
		return
	}
	if !ok {
		writeErr(w, http.StatusTooManyRequests, "this database was surveyed less than 15 minutes ago, or is being surveyed now")
		return
	}
	a.auditDB(r.Context(), "db.maint_survey", "info", email, db.Hostname, "Asked for a maintenance survey of "+db.Name+".")
	go a.SurveyMaint(context.WithoutCancel(r.Context()), db)
	writeJSON(w, http.StatusAccepted, map[string]bool{"surveying": true})
}
