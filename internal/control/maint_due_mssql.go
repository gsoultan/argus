package control

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The Due list for a SQL Server database, from its survey
(tunnel.MSMaintSurvey), by the rules below. They follow the advice SQL
Server's own documentation and the usual maintenance scripts give:
reorganize an index between 5% and 30% fragmented, rebuild it past 30%, and
ignore indexes under 1,000 pages, where fragmentation costs nothing anyone
would notice.

Where the edition rebuilds online, a rebuild is the fix; where it pauses, the
rebuild is resumable, so a window that ends pauses it instead of losing it.
Where it does not, reorganizing is the fix that never blocks, and the
offline rebuild that locks the table is offered beside it for a person to
choose (a plan never runs it).
*/

const (
	dueMSFragRebuild  = 30.0
	dueMSFragReorg    = 5.0
	dueMSFragPages    = 1000
	dueMSStaleMin     = 1000
	dueMSStaleRatio   = 0.2
	dueMSCheckDBDays  = 7
	dueMSCheckDBAlert = 14
	dueMSPhysicalOnly = 100 << 30
	dueMSHistoryRows  = 100_000
	dueMSHistoryAge   = 180 * 24 * time.Hour
	dueMSErrorLogSize = 100 << 20
	dueMSErrorLogAge  = 30 * 24 * time.Hour
)

// msMaintDue works out a SQL Server database's Due list from a survey
// read at now.
func msMaintDue(s *tunnel.MSMaintSurvey, now time.Time) []MaintDue {
	if s == nil || s.Secondary {
		return []MaintDue{}
	}
	var out []MaintDue
	add := func(d MaintDue) { out = append(out, d) }

	if len(s.SuspectPages) > 0 {
		p := s.SuspectPages[0]
		d := MaintDue{ID: "suspect", Rule: "suspect-pages", Severity: "high",
			Title: fmt.Sprintf("SQL Server has found %d damaged page%s", len(s.SuspectPages), plural(len(s.SuspectPages))),
			Why:   "A page SQL Server could not read correctly is damage on disk, not something maintenance repairs. Restore the database from a backup (Backups, Point-in-time); repairing it with CHECKDB loses data.",
			Evidence: []string{fmt.Sprintf("Latest: file %d page %d, %s, %d time%s, last %s.", p.File, p.Page, p.Event, p.Errors, plural(p.Errors),
				p.LastUpdate.UTC().Format("2 Jan 2006 15:04 UTC"))}}
		d.Action = newAction("Check the whole database", tunnel.MaintMSCheckDB, tunnel.MaintTarget{}, nil)
		add(d)
	}

	if d, ok := dueCheckDB(s, now); ok {
		add(d)
	}

	for _, p := range s.Paused {
		target := tunnel.MaintTarget{Schema: p.Schema, Table: p.Table, Index: p.Index}
		add(MaintDue{ID: "paused:" + p.Schema + "." + p.Table + "." + p.Index, Rule: "resumable", Severity: "medium",
			Title:    fmt.Sprintf("The rebuild of %s on %s.%s is paused at %.0f%%", p.Index, p.Schema, p.Table, p.Percent),
			Why:      "A paused rebuild keeps the copy it has built so far, and every write to the table keeps that copy up to date too. Resume it to finish, or abandon it to drop the copy.",
			Evidence: []string{"Paused " + ageWords(int64(now.Sub(p.PausedAt).Seconds())) + " ago."},
			Action:   newAction("Resume", tunnel.MaintMSResume, target, nil),
			Also:     []MaintAction{*newAction("Abandon it", tunnel.MaintMSAbort, target, nil)}})
	}

	paused := map[string]bool{}
	for _, p := range s.Paused {
		paused[p.Schema+"."+p.Table+"."+p.Index] = true
	}
	for _, ix := range s.Indexes {
		if paused[ix.Schema+"."+ix.Table+"."+ix.Name] {
			continue
		}
		if d, ok := dueFragmented(ix, s); ok {
			add(d)
		}
	}

	for _, d := range dueMSStats(s.Stats, now) {
		add(d)
	}

	if s.BackupHistoryRows+s.JobHistoryRows >= dueMSHistoryRows || (s.HistoryOldest != nil && now.Sub(*s.HistoryOldest) >= dueMSHistoryAge) {
		ev := []string{fmt.Sprintf("%s backups and %s job runs are recorded in msdb.", dueCount(s.BackupHistoryRows), dueCount(s.JobHistoryRows))}
		if s.HistoryOldest != nil {
			ev = append(ev, "The oldest backup recorded is from "+s.HistoryOldest.UTC().Format("2 Jan 2006")+".")
		}
		add(MaintDue{ID: "msdb-history", Rule: "msdb-history", Severity: "low",
			Title:    "msdb's backup and job history has not been cleared",
			Why:      "SQL Server keeps every backup and job run in msdb for ever. The tables grow, and backups, restores and the job history pages slow down with them. Argus keeps its own record of backups.",
			Evidence: ev,
			Action:   newAction("Keep "+strconv.Itoa(tunnel.MaintMSHistoryDays)+" days", tunnel.MaintMSHistory, tunnel.MaintTarget{}, map[string]string{"days": strconv.Itoa(tunnel.MaintMSHistoryDays)})})
	}

	if s.ErrorLogBytes >= dueMSErrorLogSize || (s.ErrorLogSince != nil && now.Sub(*s.ErrorLogSince) >= dueMSErrorLogAge) {
		ev := []string{"The current error log is " + bytesWords(s.ErrorLogBytes) + "."}
		if s.ErrorLogSince != nil {
			ev = append(ev, "It was started "+ageWords(int64(now.Sub(*s.ErrorLogSince).Seconds()))+" ago.")
		}
		add(MaintDue{ID: "errorlog", Rule: "errorlog", Severity: "low",
			Title:    "The error log has not been cycled",
			Why:      "SQL Server writes one error log until it restarts. A long one is slow to open when something goes wrong, which is when it is read. Cycling starts a new file and keeps the old ones.",
			Evidence: ev,
			Action:   newAction("Cycle the error log", tunnel.MaintMSErrorLog, tunnel.MaintTarget{}, nil)})
	}

	rank := map[string]int{"high": 0, "medium": 1, "low": 2}
	slices.SortStableFunc(out, func(a, b MaintDue) int { return cmp.Compare(rank[a.Severity], rank[b.Severity]) })
	if out == nil {
		out = []MaintDue{}
	}
	return out
}

func dueCheckDB(s *tunnel.MSMaintSurvey, now time.Time) (MaintDue, bool) {
	days := -1
	if s.LastGoodCheckDB != nil {
		days = int(now.Sub(*s.LastGoodCheckDB).Hours() / 24)
		if days < dueMSCheckDBDays {
			return MaintDue{}, false
		}
	}
	d := MaintDue{ID: "checkdb", Rule: "checkdb", Severity: sev(days < 0 || days >= dueMSCheckDBAlert, "high", "medium"),
		Why: "CHECKDB reads every page and checks it is whole. Damage it finds early can be restored from a backup that is still kept; found late, the backups may hold it too."}
	if days < 0 {
		d.Title = "CHECKDB has never found this database clean"
		d.Evidence = []string{"SQL Server has no record of a CHECKDB without errors on it."}
	} else {
		d.Title = fmt.Sprintf("CHECKDB last found this database clean %d days ago", days)
		d.Evidence = []string{"Last clean check: " + s.LastGoodCheckDB.UTC().Format("2 Jan 2006 15:04 UTC") + "."}
	}
	full := newAction("Check the whole database", tunnel.MaintMSCheckDB, tunnel.MaintTarget{}, nil)
	phys := newAction("Check pages only (faster)", tunnel.MaintMSCheckDB, tunnel.MaintTarget{}, map[string]string{"physicalOnly": "on"})
	d.Evidence = append(d.Evidence, "The database is "+bytesWords(s.DatabaseBytes)+".")
	if s.DatabaseBytes >= dueMSPhysicalOnly {
		// A full check of a big database takes hours; pages only finds
		// damage on disk, which is what backups cannot wait for.
		d.Action, d.Also = phys, []MaintAction{*full}
	} else {
		d.Action, d.Also = full, []MaintAction{*phys}
	}
	return d, true
}

func dueFragmented(ix tunnel.MSMaintIndex, s *tunnel.MSMaintSurvey) (MaintDue, bool) {
	if ix.Pages < dueMSFragPages || ix.Frag < dueMSFragReorg {
		return MaintDue{}, false
	}
	target := tunnel.MaintTarget{Schema: ix.Schema, Table: ix.Table, Index: ix.Name}
	name := ix.Name + " on " + ix.Schema + "." + ix.Table
	reorg := newAction("Reorganize", tunnel.MaintMSReorganize, target, nil)
	d := MaintDue{ID: "frag:" + ix.Schema + "." + ix.Table + "." + ix.Name, Rule: "fragmented-index",
		Title: fmt.Sprintf("%s is %.0f%% fragmented", name, ix.Frag),
		Evidence: []string{fmt.Sprintf("%.0f%% of its pages are out of order (a LIMITED scan); it is %s.", ix.Frag,
			bytesWords(ix.Pages*8192))}}
	if ix.Frag < dueMSFragRebuild {
		d.Severity = "low"
		d.Why = "Reorganizing puts its pages back in order in place, a page at a time. It is always online, and stopping it keeps what it has done."
		d.Action = reorg
		return d, true
	}
	d.Severity = sev(ix.Pages >= 128*1024, "medium", "low")
	d.Why = "Past 30% a rebuild is quicker than reorganizing and leaves the index as compact as new. Scans of it read fewer pages afterwards."
	offline := newAction("Rebuild offline (locks the table)", tunnel.MaintMSRebuildOffline, target, nil)
	switch {
	case s.Online && !ix.NoOnline && s.Resumable:
		d.Action = newAction("Rebuild online, resumable", tunnel.MaintMSRebuild, target, map[string]string{"resumable": "on"})
		d.Also = []MaintAction{*reorg}
	case s.Online && !ix.NoOnline:
		d.Action = newAction("Rebuild online", tunnel.MaintMSRebuild, target, nil)
		d.Also = []MaintAction{*reorg}
	default:
		if !s.Online {
			d.Evidence = append(d.Evidence, s.Edition+" rebuilds offline only, which locks the table; reorganizing does not.")
		} else {
			d.Evidence = append(d.Evidence, "SQL Server cannot rebuild this index online (it has a text, ntext or image column).")
		}
		d.Action, d.Also = reorg, []MaintAction{*offline}
	}
	return d, true
}

// dueMSStats is one Due item per table whose statistics have changed past
// the threshold, fixed by updating that table's statistics.
func dueMSStats(stats []tunnel.MSMaintStat, now time.Time) []MaintDue {
	type tbl struct {
		schema, table string
		worst         tunnel.MSMaintStat
		n             int
	}
	var order []string
	tables := map[string]*tbl{}
	for _, st := range stats {
		if st.Modifications < dueMSStaleMin || float64(st.Modifications) < dueMSStaleRatio*float64(max(1, st.Rows)) {
			continue
		}
		k := st.Schema + "." + st.Table
		t, ok := tables[k]
		if !ok {
			t = &tbl{schema: st.Schema, table: st.Table, worst: st}
			tables[k] = t
			order = append(order, k)
		}
		t.n++
		if st.Modifications > t.worst.Modifications {
			t.worst = st
		}
	}
	var out []MaintDue
	for _, k := range order {
		t := tables[k]
		w := t.worst
		ratio := float64(w.Modifications) / float64(max(1, w.Rows))
		ev := fmt.Sprintf("%s of its %s rows changed since %s was updated (%s)", dueCount(w.Modifications), dueCount(w.Rows), w.Name, duePct(ratio))
		if w.Updated != nil {
			ev += ", " + ageWords(int64(now.Sub(*w.Updated).Seconds())) + " ago"
		}
		ev += "."
		evidence := []string{ev}
		if t.n > 1 {
			evidence = append(evidence, fmt.Sprintf("%d of its statistics are past the threshold.", t.n))
		}
		out = append(out, MaintDue{ID: "stale:" + k, Rule: "stale-stats", Severity: sev(ratio >= 0.5, "medium", "low"),
			Title:    "Statistics on " + k + " are stale",
			Why:      "SQL Server picks how to run a query from these statistics. Its own automatic update waits for a large share of the rows to change, and samples few of them on a big table.",
			Evidence: evidence,
			Action:   newAction("Update statistics", tunnel.MaintMSStats, tunnel.MaintTarget{Schema: t.schema, Table: t.table}, nil),
			Also: []MaintAction{*newAction("Update reading every row", tunnel.MaintMSStats, tunnel.MaintTarget{Schema: t.schema, Table: t.table},
				map[string]string{"sample": "fullscan"})}})
	}
	return out
}

/* ── Alerts ─────────────────────────────────────────────────────────────── */

// msMaintAlertsFor works out the alerts a SQL Server survey calls for:
// CHECKDB overdue, and damaged pages.
func msMaintAlertsFor(db Database, s *tunnel.MSMaintSurvey, now time.Time) []maintAlertWant {
	var out []maintAlertWant
	if s == nil || s.Secondary {
		return out
	}
	if s.LastGoodCheckDB == nil || now.Sub(*s.LastGoodCheckDB) >= dueMSCheckDBAlert*24*time.Hour {
		when := "has never found it clean"
		if s.LastGoodCheckDB != nil {
			when = fmt.Sprintf("last found it clean %d days ago", int(now.Sub(*s.LastGoodCheckDB).Hours()/24))
		}
		out = append(out, maintAlertWant{Key: "checkdb:overdue", Subject: "maint-checkdb:" + db.ID, Severity: "warning",
			Title: "CHECKDB is overdue on " + db.Name,
			Detail: "CHECKDB " + when + ". Damage found late may already be in the backups that are kept. " +
				"Run it from Maintenance, or add it to a plan so it runs in a window."})
	}
	if n := len(s.SuspectPages); n > 0 {
		out = append(out, maintAlertWant{Key: "suspect:" + strconv.Itoa(n), Subject: "maint-suspect:" + db.ID, Severity: "critical",
			Title: fmt.Sprintf("SQL Server found %d damaged page%s in %s", n, plural(n), db.Name),
			Detail: "msdb.dbo.suspect_pages lists pages SQL Server could not read correctly. That is damage on disk: " +
				"check the disk, and restore from a backup rather than repair, which loses data."})
	}
	return out
}
