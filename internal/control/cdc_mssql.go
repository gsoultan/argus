package control

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The change capture watch on SQL Server (plans/cdc-watch/design.md, picture
03). Change data capture is per database: each SQL Server database in Argus
is read every round, through its agent's admin login. What can stop and
lose nothing comes back by itself when the server's "fix what loses nothing"
setting is on, as it is by default: a capture job that stopped, a cleanup
job whose last run failed, and SQL Server Agent on Windows. Argus starts
only what is there and turned on, never more than three times in an hour
for one thing; then it stops trying and rings the bell. Everything else is a
person's: the panel says what, and how.
*/

const (
	// cdcMSRestartLimit is how many times in cdcMSRestartWindow Argus starts
	// one job by itself before it stops and asks a person.
	cdcMSRestartLimit  = 3
	cdcMSRestartWindow = time.Hour
	// cdcMSReaderKeep is how long a reader that went away is remembered.
	cdcMSReaderKeep = 30 * 24 * time.Hour
	// cdcMSRestartsKept bounds the restart history kept per database.
	cdcMSRestartsKept = 50
)

// CDCMSReader is a reader Argus has seen, remembered after it goes.
type CDCMSReader struct {
	App       string    `json:"app,omitempty"`
	Host      string    `json:"host,omitempty"`
	Login     string    `json:"login,omitempty"`
	FirstSeen time.Time `json:"firstSeen"`
	LastSeen  time.Time `json:"lastSeen"`
	// Here says it was reading at the last reading.
	Here bool `json:"here"`
}

func (r CDCMSReader) key() string { return r.App + "|" + r.Host + "|" + r.Login }

// words names the reader.
func (r CDCMSReader) words() string {
	parts := []string{}
	if r.App != "" {
		parts = append(parts, r.App)
	}
	if r.Host != "" {
		parts = append(parts, "on "+r.Host)
	}
	if len(parts) == 0 {
		return r.Login
	}
	return strings.Join(parts, " ")
}

// CDCMSRestart is one thing Argus started by itself, or gave up on.
type CDCMSRestart struct {
	At   time.Time `json:"at"`
	What string    `json:"what"`
	// Job is capture, cleanup or agent.
	Job string `json:"job"`
	OK  bool   `json:"ok"`
	// GaveUp marks the round Argus stopped trying.
	GaveUp bool   `json:"gaveUp,omitempty"`
	Error  string `json:"error,omitempty"`
}

// CDCMSDatabase is one SQL Server database's change capture, as the panel
// reads it.
type CDCMSDatabase struct {
	WatchedAt  *time.Time          `json:"watchedAt,omitempty"`
	WatchError string              `json:"watchError,omitempty"`
	Reading    *tunnel.MSCDCStatus `json:"reading,omitempty"`
	Readers    []CDCMSReader       `json:"readers"`
	Restarts   []CDCMSRestart      `json:"restarts"`
	Alerted    []string            `json:"alerted"`
}

// cdcProblem is something wrong that rings the bell while it lasts.
type cdcProblem struct {
	Kind     string `json:"kind"`
	Severity string `json:"severity"`
	Title    string `json:"title"`
	Detail   string `json:"detail"`
	// Fix is who fixes it: "argus" starts it by itself, "approval" is a
	// statement a person runs through the database's approval, "you" is
	// outside the server. Filled in for the panel only.
	Fix string `json:"fix,omitempty"`
	// SQL is the statement for an "approval" fix.
	SQL string `json:"sql,omitempty"`
}

func newCDCProblem(kind, severity, title, detail string) cdcProblem {
	return cdcProblem{Kind: kind, Severity: severity, Title: title, Detail: detail}
}

// cdcMSJob finds a job of the reading.
func cdcMSJob(st *tunnel.MSCDCStatus, kind string) *tunnel.MSCDCJob {
	for i := range st.Jobs {
		if st.Jobs[i].Type == kind {
			return &st.Jobs[i]
		}
	}
	return nil
}

// cdcMSMergeReaders folds the readers seen now into those remembered.
func cdcMSMergeReaders(known []CDCMSReader, seen []tunnel.MSCDCReader, now time.Time) []CDCMSReader {
	by := map[string]int{}
	out := make([]CDCMSReader, 0, len(known)+len(seen))
	for _, r := range known {
		if now.Sub(r.LastSeen) > cdcMSReaderKeep {
			continue
		}
		r.Here = false
		by[r.key()] = len(out)
		out = append(out, r)
	}
	for _, s := range seen {
		r := CDCMSReader{App: s.App, Host: s.Host, Login: s.Login, FirstSeen: now, LastSeen: now, Here: true}
		if i, ok := by[r.key()]; ok {
			out[i].LastSeen, out[i].Here = now, true
			continue
		}
		by[r.key()] = len(out)
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen.After(out[j].LastSeen) })
	return out
}

// cdcMSRecent counts the starts of job within the window, and says whether
// Argus already gave up on it in that window.
func cdcMSRecent(restarts []CDCMSRestart, job string, now time.Time) (n int, gaveUp bool) {
	for _, r := range restarts {
		if r.Job != job || now.Sub(r.At) > cdcMSRestartWindow {
			continue
		}
		if r.GaveUp {
			gaveUp = true
			continue
		}
		n++
	}
	return n, gaveUp
}

// cdcMSFixes is what Argus would start by itself now: agent, capture,
// cleanup, in the order they depend on one another.
func cdcMSFixes(st *tunnel.MSCDCStatus) []string {
	if st == nil || !st.Enabled {
		return nil
	}
	if st.AgentState == "Stopped" {
		if strings.EqualFold(st.Platform, "Windows") {
			return []string{"agent"}
		}
		return nil
	}
	var out []string
	if j := cdcMSJob(st, "capture"); j != nil && j.Enabled && !j.Running {
		out = append(out, "capture")
	}
	if j := cdcMSJob(st, "cleanup"); j != nil && j.Enabled && !j.Running && j.LastOutcome == "failed" {
		out = append(out, "cleanup")
	}
	return out
}

// cdcProblems is what is wrong with a reading, given the readers Argus
// remembers and the server's settings.
func cdcProblems(db Database, st *tunnel.MSCDCStatus, readers []CDCMSReader, set CDCSettings, now time.Time) []cdcProblem {
	if st == nil || !st.Enabled {
		return nil
	}
	var out []cdcProblem
	agentDown := st.AgentState == "Stopped"
	if agentDown {
		how := "Start the SQL Server Agent service."
		if !strings.EqualFold(st.Platform, "Windows") {
			how = "On Linux, run mssql-conf set sqlagent.enabled true and restart SQL Server."
		}
		out = append(out, newCDCProblem("agent", "critical",
			fmt.Sprintf("SQL Server Agent is stopped on %s, so change data capture is not running", db.Hostname),
			"The capture job runs under Agent. Until it runs again no change is captured, and the log of every database with change data capture keeps growing. "+how))
	}
	if j := cdcMSJob(st, "capture"); j != nil && !agentDown {
		switch {
		case !j.Enabled:
			out = append(out, newCDCProblem("capture-off", "warning",
				fmt.Sprintf("The capture job of %s is turned off", db.Name),
				fmt.Sprintf("%s is disabled, so no change is captured and the log cannot be reused. Argus does not turn a job on; enable it in SQL Server Agent, or run sys.sp_cdc_start_job.", j.Name)))
		case !j.Running:
			out = append(out, newCDCProblem("capture", "warning",
				fmt.Sprintf("The capture job of %s is not running", db.Name),
				fmt.Sprintf("%s stopped. No change is captured until it runs again, and the log keeps growing.", j.Name)))
		}
	}
	if j := cdcMSJob(st, "cleanup"); j != nil && !agentDown && j.LastOutcome == "failed" && !j.Running {
		out = append(out, newCDCProblem("cleanup", "warning",
			fmt.Sprintf("The cleanup job of %s failed", db.Name),
			fmt.Sprintf("%s's last run failed, so change tables keep growing past their retention. Its history in SQL Server Agent says why.", j.Name)))
	}
	if st.LogReuseWait == "REPLICATION" && st.LogUsedPct >= 80 {
		out = append(out, newCDCProblem("log", "critical",
			fmt.Sprintf("The log of %s is %.0f%% full and waits for change data capture", db.Name, st.LogUsedPct),
			"SQL Server cannot reuse the log until the capture job has read it. When the log cannot grow, the database stops taking writes."))
	}
	if ret := cdcMSRetention(st); ret > 0 {
		limit := time.Duration(ret) * time.Minute * time.Duration(set.AwayPct) / 100
		for _, r := range readers {
			away := now.Sub(r.LastSeen)
			if r.Here || away < limit {
				continue
			}
			left := time.Duration(ret)*time.Minute - away
			leftWords := "Changes it has not read are already being deleted"
			if left > 0 {
				leftWords = fmt.Sprintf("In about %s the cleanup job deletes changes it has not read yet", durationWords(left))
			}
			out = append(out, newCDCProblem("away:"+r.key(), "warning",
				fmt.Sprintf("%s has not read changes from %s for %s", r.words(), db.Name, durationWords(away)),
				fmt.Sprintf("%s, and it must then take a new snapshot. The retention is %s. Bring the reader back, or keep changes longer.", leftWords, durationWords(time.Duration(ret)*time.Minute))))
		}
	}
	return out
}

// cdcMSRetention is the cleanup job's retention in minutes, or 0.
func cdcMSRetention(st *tunnel.MSCDCStatus) int {
	if j := cdcMSJob(st, "cleanup"); j != nil {
		return j.RetentionMin
	}
	return 0
}

// cdcMSPanelProblems is the problems as the panel shows them: each with
// who fixes it, and the statement where one does.
func cdcMSPanelProblems(db Database, st *tunnel.MSCDCStatus, d CDCMSDatabase, set CDCSettings, now time.Time) []cdcProblem {
	ps := cdcProblems(db, st, d.Readers, set, now)
	auto := map[string]bool{}
	if set.Autofix {
		for _, k := range cdcMSFixes(st) {
			// Once Argus gave up on a job within the hour, it is a person's.
			if _, gaveUp := cdcMSRecent(d.Restarts, k, now); !gaveUp {
				auto[k] = true
			}
		}
	}
	for i := range ps {
		p := &ps[i]
		switch {
		case auto[p.Kind]:
			p.Fix = "argus"
		case p.Kind == "capture-off":
			p.Fix, p.SQL = "approval", "EXEC sys.sp_cdc_start_job @job_type = N'capture';"
		case p.Kind == "capture" || p.Kind == "cleanup":
			p.Fix, p.SQL = "approval", fmt.Sprintf("EXEC sys.sp_cdc_start_job @job_type = N'%s';", p.Kind)
		case strings.HasPrefix(p.Kind, "away:"):
			// Keep changes twice as long, at most the 100 days SQL Server allows.
			ret := min(cdcMSRetention(st)*2, 144000)
			p.Fix, p.SQL = "approval", fmt.Sprintf("EXEC sys.sp_cdc_change_job @job_type = N'cleanup', @retention = %d;", ret)
		default:
			p.Fix = "you"
		}
	}
	if ps == nil {
		ps = []cdcProblem{}
	}
	return ps
}

func cdcMSSubject(db Database, kind string) string { return "cdc-ms:" + db.ID + ":" + kind }

// cdcMSJobOf runs one change capture step on a SQL Server database.
func (a *API) cdcMSJobOf(ctx context.Context, db Database, g tunnel.GrantCDC) (*tunnel.MSCDCStatus, error) {
	octx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	res, err := a.replicaJob(octx, "system", db, tunnel.GrantBackup{Job: tunnel.BackupJobCDC, CDC: &g, Reason: "cdc " + g.Op}, nil)
	if err != nil {
		return nil, err
	}
	if !res.OK {
		return nil, fmt.Errorf("%s", res.Error)
	}
	if res.MSCDC == nil {
		return nil, fmt.Errorf("the agent on %s did not answer the change capture step; it may be older than this console", db.Hostname)
	}
	return res.MSCDC, nil
}

// watchCDCMS reads one SQL Server database, starts what stopped when it
// may, and rings or quiets the bell.
func (a *API) watchCDCMS(ctx context.Context, db Database, now time.Time) {
	key := cdcKey{db.AssetID, db.Port}
	if err := a.store.ensureCDCServer(ctx, key); err != nil {
		a.log.Error("cdc watch: cannot record the server", "asset", db.AssetID, "error", err)
		return
	}
	if !db.TunnelConnected {
		_ = a.store.setCDCMSError(ctx, db.ID, "the agent on "+db.Hostname+" is not connected")
		return
	}
	st, err := a.cdcMSJobOf(ctx, db, tunnel.GrantCDC{Op: tunnel.CDCStatus})
	if err != nil {
		_ = a.store.setCDCMSError(ctx, db.ID, err.Error())
		return
	}
	srv, err := a.store.cdcServer(ctx, key)
	if err != nil {
		a.log.Error("cdc watch: cannot read the server", "asset", db.AssetID, "error", err)
		return
	}
	prev, err := a.store.cdcMSDatabase(ctx, db.ID)
	if err != nil {
		a.log.Error("cdc watch: cannot read the database", "database", db.ID, "error", err)
		return
	}
	link := "/databases/" + db.ID + "?panel=cdc"
	restarts := prev.Restarts

	// What stopped and loses nothing, started again.
	if srv.Settings.Autofix {
		started := false
		for _, job := range cdcMSFixes(st) {
			n, gaveUp := cdcMSRecent(restarts, job, now)
			if gaveUp {
				continue
			}
			if n >= cdcMSRestartLimit {
				restarts = append([]CDCMSRestart{{At: now, Job: job, What: cdcMSJobWords(st, job), GaveUp: true}}, restarts...)
				title := fmt.Sprintf("%s on %s stopped %d times in an hour; Argus stopped restarting it", cdcMSJobWords(st, job), db.Hostname, n)
				a.raiseAlert(ctx, ConsoleAlert{Kind: AlertData, Severity: "critical", Audience: AudienceAdmins, Title: title,
					Detail: "Something stops it again each time, so starting it more would only hide that. Its history in SQL Server Agent says why. Argus tries again after an hour.",
					Link:   link, Subject: cdcMSSubject(db, "gaveup:"+job)})
				a.auditDB(ctx, "db.cdc_gave_up", "warning", "system", db.Hostname, title+".")
				continue
			}
			op := tunnel.GrantCDC{Op: tunnel.CDCStartJob, Job: job}
			if job == "agent" {
				op = tunnel.GrantCDC{Op: tunnel.CDCStartAgent}
			}
			r := CDCMSRestart{At: now, Job: job, What: cdcMSJobWords(st, job)}
			if _, err := a.cdcMSJobOf(ctx, db, op); err != nil {
				r.Error = clip(err.Error(), 300)
				a.auditDB(ctx, "db.cdc_restart_failed", "warning", "system", db.Hostname,
					fmt.Sprintf("Argus could not start %s on %s: %s", r.What, db.Hostname, r.Error))
			} else {
				r.OK, started = true, true
				title := fmt.Sprintf("Argus started %s on %s again", r.What, db.Hostname)
				a.raiseAlert(ctx, ConsoleAlert{Kind: AlertData, Severity: "info", Audience: AudienceAdmins, Title: title,
					Detail: "It had stopped. Starting it loses nothing: it carries on from where it was. Argus does this by itself while \"Fix what loses nothing\" is on in Change capture settings.",
					Link:   link})
				a.auditDB(ctx, "db.cdc_restarted", "notice", "system", db.Hostname, title+".")
			}
			restarts = append([]CDCMSRestart{r}, restarts...)
		}
		if started {
			// Read again, so the bell answers what is true now.
			if again, err := a.cdcMSJobOf(ctx, db, tunnel.GrantCDC{Op: tunnel.CDCStatus}); err == nil {
				st = again
			}
		}
	}
	if len(restarts) > cdcMSRestartsKept {
		restarts = restarts[:cdcMSRestartsKept]
	}

	readers := cdcMSMergeReaders(prev.Readers, st.Readers, now)
	problems := cdcProblems(db, st, readers, srv.Settings, now)
	open := map[string]bool{}
	for _, k := range prev.Alerted {
		open[k] = true
	}
	var alerted []string
	for _, p := range problems {
		alerted = append(alerted, p.Kind)
		if open[p.Kind] {
			delete(open, p.Kind)
			continue
		}
		a.raiseAlert(ctx, ConsoleAlert{Kind: AlertData, Severity: p.Severity, Audience: AudienceAdmins,
			Title: p.Title, Detail: p.Detail, Link: link, Subject: cdcMSSubject(db, p.Kind)})
		a.auditDB(ctx, "db.cdc_"+strings.SplitN(p.Kind, ":", 2)[0], "warning", "system", db.Hostname, p.Title+". "+p.Detail)
	}
	for k := range open {
		a.closeAlerts(ctx, cdcMSSubject(db, k), "No longer true at the last reading")
	}
	if alerted == nil {
		alerted = []string{}
	}
	if err := a.store.saveCDCMS(ctx, db.ID, CDCMSDatabase{Reading: st, Readers: readers, Restarts: restarts, Alerted: alerted}, now); err != nil {
		a.log.Error("cdc watch: cannot record", "database", db.ID, "error", err)
	}
}

// cdcMSJobWords names a job of the reading.
func cdcMSJobWords(st *tunnel.MSCDCStatus, job string) string {
	if job == "agent" {
		return "SQL Server Agent"
	}
	if j := cdcMSJob(st, job); j != nil {
		return "the " + job + " job " + j.Name
	}
	return "the " + job + " job"
}
