package control

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The Due list for a MySQL or MariaDB database, from its survey
(tunnel.MyMaintSurvey).

Free space: a table that has had many rows deleted keeps the space they took
(DATA_FREE). OPTIMIZE rebuilds an InnoDB table online and gives it back to
the disk where each table has its own file; where InnoDB keeps every table in
the shared tablespace, the space stays there for InnoDB to reuse, and a
rebuild gives nothing back, so it is not proposed. A table OPTIMIZE cannot
rebuild online (a FULLTEXT index, MyISAM, Aria) is offered the rebuild that
holds writes instead, for a person to choose: a plan never runs it.

Statistics: InnoDB counts the rows changed since it last computed a table's
statistics, and recomputes them itself past a tenth of the table unless
STATS_AUTO_RECALC is off. A count past a fifth means it has not.
*/

const (
	dueMyFreeMin    = 256 << 20
	dueMyFreeRatio  = 0.2
	dueMyFreeMedium = 10 << 30
	dueMyFreeHalf   = 0.5
	dueMyStaleMin   = 1000
	dueMyStaleRatio = 0.2
)

// myMaintDue works out a MySQL database's Due list from a survey read at
// now.
func myMaintDue(s *tunnel.MyMaintSurvey, now time.Time) []MaintDue {
	if s == nil || s.ReadOnly || s.Database == "" {
		return []MaintDue{}
	}
	var out []MaintDue
	for _, t := range s.Tables {
		if d, ok := dueMyFree(s, t); ok {
			out = append(out, d)
		}
	}
	for _, t := range s.Tables {
		if d, ok := dueMyStale(s, t, now); ok {
			out = append(out, d)
		}
	}
	rank := map[string]int{"high": 0, "medium": 1, "low": 2}
	slices.SortStableFunc(out, func(a, b MaintDue) int { return cmp.Compare(rank[a.Severity], rank[b.Severity]) })
	if out == nil {
		return []MaintDue{}
	}
	return out
}

// dueMyFree is a table holding much free space, when rebuilding it would
// give the space back.
func dueMyFree(s *tunnel.MyMaintSurvey, t tunnel.MyMaintTable) (MaintDue, bool) {
	innodb := strings.EqualFold(t.Engine, "InnoDB")
	if innodb && !s.FilePerTable {
		return MaintDue{}, false
	}
	total := t.DataBytes + t.IndexBytes + t.FreeBytes
	if t.FreeBytes < dueMyFreeMin || total <= 0 || float64(t.FreeBytes) < dueMyFreeRatio*float64(total) {
		return MaintDue{}, false
	}
	share := float64(t.FreeBytes) / float64(total)
	sev := "low"
	if t.FreeBytes >= dueMyFreeMedium || share >= dueMyFreeHalf {
		sev = "medium"
	}
	name := s.Database + "." + t.Name
	target := tunnel.MaintTarget{Schema: s.Database, Table: t.Name}
	d := MaintDue{ID: "free:" + name, Rule: "data-free", Severity: sev,
		Title: fmt.Sprintf("%s is %.0f%% free space", name, 100*share),
		Why: "Deleted rows leave their space allocated to the table. It is reused for new rows, but the table stays as big on disk, " +
			"and backups and scans carry it. Rebuilding the table writes it out again without the gaps and gives the space back.",
		Evidence: []string{
			fmt.Sprintf("%s of its %s is allocated but holds nothing (DATA_FREE).", bytesWords(t.FreeBytes), bytesWords(total)),
			"The rebuild writes a new copy of about " + bytesWords(t.DataBytes+t.IndexBytes) + ", so the data directory needs that much free while it runs.",
		}}
	if t.OnlineOptimize() {
		d.Action = newAction("Optimize online", tunnel.MaintMyOptimize, target, nil)
	} else {
		why := "it has a FULLTEXT index"
		if !innodb {
			why = "it is " + t.Engine
		}
		d.Evidence = append(d.Evidence, "OPTIMIZE cannot rebuild it online: "+why+". The rebuild holds writes to it until it ends; reads go on.")
		d.Action = newAction("Rebuild, holding writes…", tunnel.MaintMyRebuildOffline, target, nil)
	}
	return d, true
}

// dueMyStale is an InnoDB table whose statistics are out of date.
func dueMyStale(s *tunnel.MyMaintSurvey, t tunnel.MyMaintTable, now time.Time) (MaintDue, bool) {
	if !strings.EqualFold(t.Engine, "InnoDB") || t.Modified < dueMyStaleMin || float64(t.Modified) < dueMyStaleRatio*float64(max(t.Rows, 1)) {
		return MaintDue{}, false
	}
	name := s.Database + "." + t.Name
	ev := []string{fmt.Sprintf("%s rows changed since its statistics were computed, against about %s rows in it.", dueCount(t.Modified), dueCount(t.Rows))}
	if t.StatsUpdated != nil {
		ev = append(ev, "They were last computed "+ageWords(int64(now.Sub(*t.StatsUpdated).Seconds()))+" ago.")
	}
	ev = append(ev, "InnoDB recomputes them itself past a tenth of the table, unless STATS_AUTO_RECALC is off for it.")
	return MaintDue{ID: "stale:" + name, Rule: "stale-stats", Severity: "low",
		Title:    "Statistics on " + name + " are stale",
		Why:      "The optimizer picks how to run a query from a table's statistics. When they are old it misjudges how many rows a step returns and can choose a slow plan.",
		Evidence: ev,
		Action:   newAction("Update statistics", tunnel.MaintMyAnalyze, tunnel.MaintTarget{Schema: s.Database, Table: t.Name}, nil)}, true
}
