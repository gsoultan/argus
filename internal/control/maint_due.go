package control

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The Due list: what a Postgres database needs, worked out from its latest
maintenance survey (tunnel.PGMaintSurvey) by the rules below. It runs here,
in Go, rather than in the console, so the bell rings with nobody signed in
and every reader sees the same list. Each item says what was measured, why
it matters, and the one run that fixes it (Action), with any alternative
(Also); a few have no run, because the fix is a change Argus does not make
for you (a sequence's column type, a forgotten transaction).

Bloat is an estimate from the statistics ANALYZE keeps, the way the usual
bloat queries make it, and says so: it is good enough to rank, not to
promise a number.
*/

// Thresholds. They follow Postgres's own defaults and the Performance
// page's rules, so the two say the same thing about the same table.
const (
	dueDeadMin        = 10_000
	dueDeadRatio      = 0.2
	dueStaleMin       = 10_000
	dueStaleRatio     = 0.5
	dueWrapHigh       = 1_200_000_000
	dueWrapCritical   = 1_600_000_000
	dueWrapStop       = 2_100_000_000
	dueIndexBloatMin  = 64 << 20
	dueIndexBloatPart = 0.3
	dueTableBloatMin  = 1 << 30
	dueTableBloatPart = 0.5
	dueSeqWarn        = 0.8
	dueSeqCritical    = 0.95
	dueHolderAge      = time.Hour
)

// MaintAction is one run the console can start from a Due item: the same
// kind, target and options the run form takes.
type MaintAction struct {
	Label   string             `json:"label"`
	Kind    string             `json:"kind"`
	Target  tunnel.MaintTarget `json:"target"`
	Options map[string]string  `json:"options,omitempty"`
	Weight  string             `json:"weight"`
}

// MaintDue is one thing a database needs.
type MaintDue struct {
	// ID is stable from one survey to the next: rule and object.
	ID       string   `json:"id"`
	Rule     string   `json:"rule"`
	Severity string   `json:"severity"` // high, medium, low
	Title    string   `json:"title"`
	Why      string   `json:"why"`
	Evidence []string `json:"evidence"`
	// Estimate says the numbers come from statistics, not a measurement.
	Estimate bool          `json:"estimate,omitempty"`
	Action   *MaintAction  `json:"action,omitempty"`
	Also     []MaintAction `json:"also,omitempty"`
}

func newAction(label, kind string, t tunnel.MaintTarget, opts map[string]string) *MaintAction {
	return &MaintAction{Label: label, Kind: kind, Target: t, Options: opts, Weight: tunnel.MaintWeight(kind)}
}

// maintDue works out the Due list from a survey read at now.
func maintDue(s *tunnel.PGMaintSurvey, now time.Time) []MaintDue {
	if s == nil || s.InRecovery {
		return []MaintDue{}
	}
	var out []MaintDue
	add := func(d MaintDue) { out = append(out, d) }

	if !s.AutovacuumOn {
		add(MaintDue{ID: "autovacuum-off", Rule: "autovacuum-off", Severity: "high",
			Title:    "Autovacuum is turned off on this server",
			Why:      "Nothing removes dead rows or freezes old ones unless someone runs VACUUM. Tables grow, and in time Postgres stops accepting writes to protect itself from transaction ID wraparound.",
			Evidence: []string{"autovacuum = off in the server's settings. Turn it on under Tuning; it takes a reload, not a restart."}})
	}

	holder := oldestHolder(s.Holders)
	if holder != nil {
		add(MaintDue{ID: fmt.Sprintf("holder:%d", holder.PID), Rule: "holder", Severity: "medium",
			Title:    fmt.Sprintf("A transaction has been open for %s", ageWords(holder.AgeS)),
			Why:      "While it is open, VACUUM cannot remove any row it might still see, in any table, so dead rows pile up whatever else is run. End it from Activity & locks if nobody needs it.",
			Evidence: []string{fmt.Sprintf("Process %d, %s%s, %s.", holder.PID, holder.User, appWords(holder.Application), holder.State)}})
	}

	for _, t := range s.Tables {
		name := t.Schema + "." + t.Name
		target := tunnel.MaintTarget{Schema: t.Schema, Table: t.Name}
		if d, ok := dueWraparound(t, s.FreezeMaxAge); ok {
			add(d)
		}
		dead := t.Dead >= dueDeadMin && float64(t.Dead) >= dueDeadRatio*float64(max(1, t.Live))
		if dead {
			ratio := float64(t.Dead) / float64(max(1, t.Live))
			ev := []string{fmt.Sprintf("%s dead rows against %s live (%s).", dueCount(t.Dead), dueCount(t.Live), duePct(ratio)),
				lastWords("vacuumed", t.LastVacuum, t.LastAutovacuum, now)}
			if holder != nil {
				ev = append(ev, fmt.Sprintf("The transaction open for %s (process %d) keeps VACUUM from removing them until it ends.",
					ageWords(holder.AgeS), holder.PID))
			}
			d := MaintDue{ID: "dead:" + name, Rule: "dead-rows", Severity: sev(ratio >= 1, "high", "medium"),
				Title:    fmt.Sprintf("%s has %s dead rows (%s)", name, dueCount(t.Dead), duePct(ratio)),
				Why:      "An UPDATE or DELETE leaves the old row behind until VACUUM removes it. Every scan reads them too, and the table and its indexes grow.",
				Evidence: ev, Action: newAction("Vacuum", tunnel.MaintPGVacuum, target, nil)}
			if !hasOption(t.Options, "autovacuum_vacuum_scale_factor") && t.Live >= 1_000_000 {
				d.Also = append(d.Also, *newAction("Make autovacuum visit it sooner", tunnel.MaintPGAutovacuum, target,
					map[string]string{"autovacuum_vacuum_scale_factor": "0.02", "autovacuum_analyze_scale_factor": "0.01"}))
			}
			add(d)
		}
		stale := !dead && t.Live >= dueStaleMin &&
			((t.LastAnalyze == nil && t.LastAutoanalyze == nil) || float64(t.ModSinceAnalyze) >= dueStaleRatio*float64(t.Live))
		if stale {
			ev := []string{lastWords("analyzed", t.LastAnalyze, t.LastAutoanalyze, now)}
			if t.ModSinceAnalyze > 0 {
				ev = append([]string{fmt.Sprintf("%s of its %s rows changed since then (%s).", dueCount(t.ModSinceAnalyze), dueCount(t.Live),
					duePct(float64(t.ModSinceAnalyze)/float64(max(1, t.Live))))}, ev...)
			}
			add(MaintDue{ID: "stale:" + name, Rule: "stale-stats", Severity: "low",
				Title:    "Statistics on " + name + " are stale",
				Why:      "The planner picks how to run a query from the statistics ANALYZE keeps. When they are old it guesses row counts wrongly and can choose a slow plan.",
				Evidence: ev, Action: newAction("Analyze", tunnel.MaintPGAnalyze, target, nil)})
		}
		if d, ok := dueTableBloat(t, s, dead); ok {
			add(d)
		}
	}

	for _, ix := range s.Indexes {
		if d, ok := dueIndex(ix, s); ok {
			add(d)
		}
	}
	for _, q := range s.Sequences {
		if d, ok := dueSequence(q); ok {
			add(d)
		}
	}

	rank := map[string]int{"high": 0, "medium": 1, "low": 2}
	slices.SortStableFunc(out, func(a, b MaintDue) int { return cmp.Compare(rank[a.Severity], rank[b.Severity]) })
	if out == nil {
		out = []MaintDue{}
	}
	return out
}

func dueWraparound(t tunnel.PGMaintTable, freezeMax int64) (MaintDue, bool) {
	if freezeMax <= 0 {
		freezeMax = 200_000_000
	}
	if t.XIDAge < freezeMax {
		return MaintDue{}, false
	}
	name := t.Schema + "." + t.Name
	return MaintDue{ID: "wrap:" + name, Rule: "wraparound", Severity: sev(t.XIDAge >= dueWrapHigh, "high", "medium"),
		Title: fmt.Sprintf("%s is %s transactions old", name, millions(t.XIDAge)),
		Why: fmt.Sprintf("Postgres stops accepting writes at about %s to protect itself from transaction ID wraparound. Past %s (autovacuum_freeze_max_age) autovacuum freezes the table whatever else it is doing; freezing it at a time you choose is gentler.",
			millions(dueWrapStop), millions(freezeMax)),
		Evidence: []string{fmt.Sprintf("Its oldest unfrozen row is %s transactions old; it is %s on disk.", millions(t.XIDAge), bytesWords(t.TotalBytes))},
		Action:   newAction("Freeze now", tunnel.MaintPGFreeze, tunnel.MaintTarget{Schema: t.Schema, Table: t.Name}, nil)}, true
}

// tableBloat estimates how much of a table's heap is empty space: the pages
// it has against the pages its rows would fill at its fill factor.
func tableBloat(t tunnel.PGMaintTable, blockSize int) (int64, bool) {
	if t.RowWidth <= 0 || t.Tuples < 0 || t.Pages < 128 || blockSize <= 0 {
		return 0, false
	}
	ff := float64(cmp.Or(t.FillFactor, 100)) / 100
	tuple := float64(maxAlign(24+t.RowWidth) + 4) // header, data, line pointer
	usable := float64(blockSize-24) * ff
	need := int64(math.Ceil(t.Tuples * tuple / usable))
	if need >= t.Pages {
		return 0, true
	}
	return (t.Pages - need) * int64(blockSize), true
}

// indexBloat is tableBloat for a btree index: its leaf tuples at the index's
// fill factor, about 1% more for the inner pages, and the meta page.
func indexBloat(ix tunnel.PGMaintIndex, blockSize int) (int64, bool) {
	if ix.Method != "btree" || ix.KeyWidth <= 0 || ix.Tuples < 0 || ix.Pages < 128 || blockSize <= 0 {
		return 0, false
	}
	ff := float64(cmp.Or(ix.FillFactor, 90)) / 100
	tuple := float64(maxAlign(8+ix.KeyWidth) + 4)
	usable := float64(blockSize-24-16) * ff
	need := int64(math.Ceil(ix.Tuples*tuple/usable*1.01)) + 1
	if need >= ix.Pages {
		return 0, true
	}
	return (ix.Pages - need) * int64(blockSize), true
}

func maxAlign(n int) int { return (n + 7) &^ 7 }

func dueTableBloat(t tunnel.PGMaintTable, s *tunnel.PGMaintSurvey, deadDue bool) (MaintDue, bool) {
	empty, ok := tableBloat(t, s.BlockSize)
	heap := t.Pages * int64(s.BlockSize)
	if !ok || heap <= 0 || empty < dueTableBloatMin || float64(empty) < dueTableBloatPart*float64(heap) {
		return MaintDue{}, false
	}
	name := t.Schema + "." + t.Name
	ev := []string{fmt.Sprintf("About %s of its %s heap is empty space, estimated from its statistics.", bytesWords(empty), bytesWords(heap))}
	if deadDue {
		ev = append(ev, "Vacuum it first: that frees the dead rows' space for new rows without locking, and may be all it needs.")
	}
	ev = append(ev, roomWords(t.TotalBytes, s.DataFreeBytes))
	return MaintDue{ID: "bloat:" + name, Rule: "table-bloat", Severity: "medium", Estimate: true,
		Title:    fmt.Sprintf("%s is about %s empty space", name, duePct(float64(empty)/float64(heap))),
		Why:      "VACUUM makes the space reusable but gives it back to the disk only at the end of the table. VACUUM FULL rewrites the table and gives it all back, but nobody can read or write the table while it runs.",
		Evidence: ev,
		Action:   newAction("VACUUM FULL…", tunnel.MaintPGVacuumFull, tunnel.MaintTarget{Schema: t.Schema, Table: t.Name}, nil)}, true
}

func dueIndex(ix tunnel.PGMaintIndex, s *tunnel.PGMaintSurvey) (MaintDue, bool) {
	name := ix.Schema + "." + ix.Name
	target := tunnel.MaintTarget{Schema: ix.Schema, Index: ix.Name}
	if !ix.Valid {
		left := "It is left by a CREATE INDEX CONCURRENTLY that failed, often on duplicate rows for a unique index."
		if isCcopy(ix.Name) {
			left = "It is the copy a REINDEX CONCURRENTLY left when it was cancelled or failed."
		}
		d := MaintDue{ID: "invalid:" + name, Rule: "invalid-index", Severity: "medium",
			Title:    name + " is an invalid index",
			Why:      "Postgres keeps an invalid index up to date on every write to " + ix.Schema + "." + ix.Table + " but never reads it: all cost and no use.",
			Evidence: []string{left, fmt.Sprintf("It takes %s.", bytesWords(ix.Bytes))},
			Action:   newAction("Drop it…", tunnel.MaintPGDropInvalid, target, nil)}
		if !isCcopy(ix.Name) {
			d.Also = []MaintAction{*newAction("Build it again", tunnel.MaintPGReindex, target, nil)}
		}
		return d, true
	}
	empty, ok := indexBloat(ix, s.BlockSize)
	size := ix.Pages * int64(s.BlockSize)
	if !ok || size <= 0 || empty < dueIndexBloatMin || float64(empty) < dueIndexBloatPart*float64(size) {
		return MaintDue{}, false
	}
	return MaintDue{ID: "ibloat:" + name, Rule: "index-bloat", Severity: sev(float64(empty) >= 0.6*float64(size), "medium", "low"), Estimate: true,
		Title: fmt.Sprintf("%s is about %s empty space", name, duePct(float64(empty)/float64(size))),
		Why:   "An index that has had many rows deleted or updated keeps half-empty pages, which every lookup reads and the cache holds. Rebuilding it concurrently packs it again while reads and writes go on.",
		Evidence: []string{fmt.Sprintf("About %s of its %s, estimated from its table's statistics.", bytesWords(empty), bytesWords(size)),
			roomWords(ix.Bytes, s.DataFreeBytes)},
		Action: newAction("Rebuild…", tunnel.MaintPGReindex, target, nil)}, true
}

func dueSequence(q tunnel.PGMaintSequence) (MaintDue, bool) {
	if q.Max <= 0 {
		return MaintDue{}, false
	}
	used := float64(q.Last) / float64(q.Max)
	if used < dueSeqWarn {
		return MaintDue{}, false
	}
	name := q.Schema + "." + q.Name
	ev := []string{fmt.Sprintf("It is at %s of %s (%s).", dueCount(q.Last), dueCount(q.Max), duePct(used))}
	fix := "Change it, and the columns it fills, to bigint before it runs out."
	if q.Column != "" {
		ev = append(ev, fmt.Sprintf("The sequence itself goes much further, but it fills %s, which is %s.", q.Column, q.ColumnType))
		fix = fmt.Sprintf("Change %s to bigint before it runs out. That rewrites the table, so plan it.", q.Column)
	}
	return MaintDue{ID: "seq:" + name, Rule: "sequence", Severity: sev(used >= dueSeqCritical, "high", "medium"),
		Title:    fmt.Sprintf("Sequence %s is %s used", name, duePct(used)),
		Why:      "When it reaches its limit, every insert that needs a new value fails. " + fix,
		Evidence: ev}, true
}

func isCcopy(name string) bool {
	n := strings.TrimRight(name, "0123456789")
	return strings.HasSuffix(n, "_ccnew") || strings.HasSuffix(n, "_ccold")
}

func oldestHolder(hs []tunnel.PGMaintHolder) *tunnel.PGMaintHolder {
	var out *tunnel.PGMaintHolder
	for i := range hs {
		if time.Duration(hs[i].AgeS)*time.Second >= dueHolderAge && (out == nil || hs[i].AgeS > out.AgeS) {
			out = &hs[i]
		}
	}
	return out
}

func hasOption(opts []string, key string) bool {
	return slices.ContainsFunc(opts, func(o string) bool { return strings.HasPrefix(o, key+"=") })
}

func sev(cond bool, yes, no string) string {
	if cond {
		return yes
	}
	return no
}

func lastWords(what string, manual, auto *time.Time, now time.Time) string {
	last := manual
	if auto != nil && (last == nil || auto.After(*last)) {
		last = auto
	}
	if last == nil {
		return "Never " + what + " since the statistics were reset."
	}
	return fmt.Sprintf("Last %s %s ago.", what, ageWords(int64(now.Sub(*last).Seconds())))
}

func roomWords(need, free int64) string {
	if free <= 0 {
		return fmt.Sprintf("It needs about %s free on the data disk for the new copy.", bytesWords(need))
	}
	return fmt.Sprintf("It needs about %s free on the data disk for the new copy; the disk has %s.", bytesWords(need), bytesWords(free))
}

func ageWords(s int64) string {
	d := time.Duration(s) * time.Second
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	case d >= time.Hour:
		return fmt.Sprintf("%d h %d min", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%d min", max(1, int(d.Minutes())))
}

func appWords(app string) string {
	if app == "" {
		return ""
	}
	return " from " + app
}

func dueCount(n int64) string {
	switch {
	case n >= 1_000_000_000:
		return fmt.Sprintf("%.2f billion", float64(n)/1e9)
	case n >= 10_000_000:
		return fmt.Sprintf("%.0f million", float64(n)/1e6)
	case n >= 1_000_000:
		return fmt.Sprintf("%.1f million", float64(n)/1e6)
	}
	// Thousands separated, as the console writes them.
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func millions(n int64) string {
	if n >= 1_000_000_000 {
		return fmt.Sprintf("%.2f billion", float64(n)/1e9)
	}
	return fmt.Sprintf("%d million", n/1_000_000)
}

func duePct(f float64) string { return fmt.Sprintf("%.0f%%", f*100) }
