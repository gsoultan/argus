package control

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The Due list for a ClickHouse database, from its survey
(tunnel.ChMaintSurvey).

Parts: every insert writes a new part, and background merges combine them.
When inserts come faster than merges, a partition's active parts pile up:
past parts_to_delay_insert ClickHouse slows each insert into it down, and
past parts_to_throw_insert it refuses them with "Too many parts". OPTIMIZE
on the partition merges now what the background would merge later; what
lasts is fewer, larger inserts.

Mutations: an ALTER UPDATE or DELETE, or a MATERIALIZE, rewrites the parts
it touches in the background. One that fails is retried for ever, and the
mutations queued after it on the table wait behind it. Killing it is the
way out; the parts it already rewrote stay rewritten.

Detached parts: ClickHouse sets a part aside in the table's detached folder
when it finds it broken, or finds it unexpected at start, and never looks at
it again; it takes disk until someone drops it. A part a person detached has
no reason, and is left for them.

System logs: query_log and the server's other log tables keep every row
unless the server's configuration gives them a TTL, and every database on
the server shares them.
*/

const (
	dueChPartsLow        = 300
	dueChDetachedMedium  = 1 << 30
	dueChMutationSlow    = 24 * time.Hour
	dueChLogTTLMin       = 1 << 30
	dueChLogTTLMedium    = 10 << 30
	dueChDefaultDelay    = 1000
	dueChDefaultThrow    = 3000
	dueChAlertCritical   = 0.8
	dueChDetachedWordMax = 5
)

// chThresholds are the parts at which inserts are slowed and refused.
func chThresholds(s *tunnel.ChMaintSurvey) (delay, throw int64) {
	delay, throw = s.PartsToDelay, s.PartsToThrow
	if delay <= 0 {
		delay = dueChDefaultDelay
	}
	if throw <= 0 {
		throw = dueChDefaultThrow
	}
	return delay, throw
}

// chMaintDue works out a ClickHouse database's Due list from a survey read
// at now.
func chMaintDue(s *tunnel.ChMaintSurvey, now time.Time) []MaintDue {
	if s == nil || s.Database == "" {
		return []MaintDue{}
	}
	var out []MaintDue
	for _, p := range s.Partitions {
		if d, ok := dueChParts(s, p); ok {
			out = append(out, d)
		}
	}
	for _, m := range s.Mutations {
		if d, ok := dueChMutation(s, m, now); ok {
			out = append(out, d)
		}
	}
	out = append(out, dueChDetached(s)...)
	if d, ok := dueChLogTTL(s); ok {
		out = append(out, d)
	}
	rank := map[string]int{"high": 0, "medium": 1, "low": 2}
	slices.SortStableFunc(out, func(a, b MaintDue) int { return cmp.Compare(rank[a.Severity], rank[b.Severity]) })
	if out == nil {
		return []MaintDue{}
	}
	return out
}

// dueChParts is a partition with too many active parts.
func dueChParts(s *tunnel.ChMaintSurvey, p tunnel.ChMaintPartition) (MaintDue, bool) {
	delay, throw := chThresholds(s)
	var sev string
	switch {
	case p.Parts >= delay:
		sev = "high"
	case p.Parts >= delay/2:
		sev = "medium"
	case p.Parts >= dueChPartsLow:
		sev = "low"
	default:
		return MaintDue{}, false
	}
	name := s.Database + "." + p.Table
	target := tunnel.MaintTarget{Schema: s.Database, Table: p.Table}
	opts := map[string]string{"partition": p.ID}
	ev := []string{
		fmt.Sprintf("Partition %s holds %s active parts (%s rows, %s).", p.ID, dueCount(p.Parts), dueCount(p.Rows), bytesWords(p.Bytes)),
		fmt.Sprintf("ClickHouse slows inserts into a partition past %s parts and refuses them past %s.", dueCount(delay), dueCount(throw)),
	}
	if p.Parts >= delay {
		ev = append(ev, "It is past the first: every insert into it is being slowed down now.")
	}
	ev = append(ev, "Merging now is a stopgap: parts pile up because inserts are small and frequent. Batch them, or turn on async_insert.")
	return MaintDue{ID: "parts:" + name + ":" + p.ID, Rule: "parts", Severity: sev,
		Title: fmt.Sprintf("Partition %s of %s has %s parts", p.ID, name, dueCount(p.Parts)),
		Why: "Every insert writes a new part and background merges combine them. When inserts outrun the merges, " +
			"queries read more files, and ClickHouse first slows inserts down and then refuses them with \"Too many parts\".",
		Evidence: ev,
		Action:   newAction("Merge the partition", tunnel.MaintCHOptimize, target, opts),
		Also:     []MaintAction{*newAction("Merge it into one part (FINAL)…", tunnel.MaintCHOptimizeFinal, target, opts)}}, true
}

// dueChMutation is a mutation that fails, or has run for more than a day.
func dueChMutation(s *tunnel.ChMaintSurvey, m tunnel.ChMaintMutation, now time.Time) (MaintDue, bool) {
	age := now.Sub(m.Created)
	if m.FailReason == "" && age < dueChMutationSlow {
		return MaintDue{}, false
	}
	name := s.Database + "." + m.Table
	target := tunnel.MaintTarget{Schema: s.Database, Table: m.Table}
	ev := []string{"It runs " + m.Command + ".",
		fmt.Sprintf("Started %s ago; %s parts still to do.", ageWords(int64(age.Seconds())), dueCount(m.PartsToDo))}
	d := MaintDue{ID: "mutation:" + name + ":" + m.ID, Rule: "mutation-failed", Severity: "high",
		Title:  fmt.Sprintf("Mutation %s on %s keeps failing", m.ID, name),
		Why:    "ClickHouse retries a failed mutation for ever, and the mutations queued after it on the table wait behind it. Killing it stops the retries; the parts it already rewrote stay rewritten, and the rest stay as they were.",
		Action: newAction("Kill the mutation…", tunnel.MaintCHKillMutation, target, map[string]string{"mutation": m.ID})}
	if m.FailReason != "" {
		at := ""
		if m.FailedAt != nil {
			at = ", " + ageWords(int64(now.Sub(*m.FailedAt).Seconds())) + " ago"
		}
		ev = append(ev, "Its last failure"+at+": "+m.FailReason)
	} else {
		d.Rule, d.Severity = "mutation-slow", "low"
		d.Title = fmt.Sprintf("Mutation %s on %s has run for %s", m.ID, name, ageWords(int64(age.Seconds())))
		d.Why = "A mutation rewrites every part it touches, so a large one takes long; but one that has run for more than a day " +
			"may be stuck behind merges or waiting for a part another replica has. The mutations after it on the table wait for it."
	}
	d.Evidence = ev
	return d, true
}

// dueChDetached is one item per table with detached parts: the ones
// ClickHouse set aside, offered to drop, and the ones a person detached,
// left to them.
func dueChDetached(s *tunnel.ChMaintSurvey) []MaintDue {
	type pile struct {
		drop          []tunnel.ChMaintDetached
		kept          int
		bytes, broken int64
	}
	piles := map[string]*pile{}
	var order []string
	for _, p := range s.Detached {
		if piles[p.Table] == nil {
			piles[p.Table] = &pile{}
			order = append(order, p.Table)
		}
		pl := piles[p.Table]
		if !tunnel.CHDetachedDroppable(p.Reason) {
			pl.kept++
			continue
		}
		pl.drop = append(pl.drop, p)
		pl.bytes += p.Bytes
		if strings.HasPrefix(p.Reason, "broken") {
			pl.broken++
		}
	}
	var out []MaintDue
	for _, table := range order {
		pl := piles[table]
		name := s.Database + "." + table
		kept := ""
		if pl.kept > 0 {
			kept = fmt.Sprintf("%s more were detached by hand (ALTER TABLE … DETACH): Argus leaves those for you to attach or drop.", dueCount(int64(pl.kept)))
		}
		if len(pl.drop) == 0 {
			out = append(out, MaintDue{ID: "detached-kept:" + name, Rule: "detached", Severity: "low",
				Title:    fmt.Sprintf("%s has %s parts detached by hand", name, dueCount(int64(pl.kept))),
				Why:      "A detached part takes disk until it is attached again or dropped. Nothing reads it.",
				Evidence: []string{"ALTER TABLE … ATTACH PART brings one back; ALTER TABLE … DROP DETACHED PART deletes it."}})
			continue
		}
		sev := "low"
		if pl.broken > 0 || pl.bytes >= dueChDetachedMedium {
			sev = "medium"
		}
		names := make([]string, 0, min(len(pl.drop), tunnel.MaintCHDetachedMax))
		reasons := map[string]int{}
		for _, p := range pl.drop {
			reasons[p.Reason]++
			if len(names) < tunnel.MaintCHDetachedMax {
				names = append(names, p.Name)
			}
		}
		var rw []string
		for _, r := range slices.Sorted(maps.Keys(reasons)) {
			rw = append(rw, fmt.Sprintf("%d %s", reasons[r], r))
		}
		ev := []string{fmt.Sprintf("%s parts set aside by ClickHouse (%s), %s on disk.", dueCount(int64(len(pl.drop))), strings.Join(rw, ", "), bytesWords(pl.bytes)),
			"They are " + chPartWords(names) + "."}
		if pl.broken > 0 {
			ev = append(ev, "A broken part was damaged on disk: on a replicated table ClickHouse fetched a good copy from another replica; on a plain MergeTree its rows are gone from the table, and a backup has them.")
		}
		if len(pl.drop) > len(names) {
			ev = append(ev, fmt.Sprintf("One run drops %d; the rest come up again after it.", tunnel.MaintCHDetachedMax))
		}
		if kept != "" {
			ev = append(ev, kept)
		}
		out = append(out, MaintDue{ID: "detached:" + name, Rule: "detached", Severity: sev,
			Title: fmt.Sprintf("%s has %s detached parts ClickHouse set aside", name, dueCount(int64(len(pl.drop)))),
			Why: "ClickHouse moves a part it finds broken, or does not expect at start, to the table's detached folder and never reads it again. " +
				"It takes disk until it is dropped.",
			Evidence: ev,
			Action:   newAction("Drop them…", tunnel.MaintCHDropDetached, tunnel.MaintTarget{Schema: s.Database, Table: table}, map[string]string{"parts": strings.Join(names, ",")})})
	}
	return out
}

// chPartWords names a few parts and counts the rest.
func chPartWords(names []string) string {
	if len(names) <= dueChDetachedWordMax {
		return strings.Join(names, ", ")
	}
	return strings.Join(names[:dueChDetachedWordMax], ", ") + fmt.Sprintf(" and %d more", len(names)-dueChDetachedWordMax)
}

// dueChLogTTL is the server's log tables that keep growing.
func dueChLogTTL(s *tunnel.ChMaintSurvey) (MaintDue, bool) {
	var logs []string
	var total int64
	for _, l := range s.SystemLogs {
		if l.TTL || l.Bytes < dueChLogTTLMin {
			continue
		}
		logs = append(logs, fmt.Sprintf("system.%s (%s)", l.Name, bytesWords(l.Bytes)))
		total += l.Bytes
	}
	if len(logs) == 0 {
		return MaintDue{}, false
	}
	sev := "low"
	if total >= dueChLogTTLMedium {
		sev = "medium"
	}
	return MaintDue{ID: "system-log-ttl", Rule: "system-log-ttl", Severity: sev,
		Title: fmt.Sprintf("The server's log tables have no TTL and hold %s", bytesWords(total)),
		Why: "ClickHouse logs every query, part change and metric into tables of its own, and keeps them for ever unless its configuration gives them a TTL. " +
			"They grow until the disk fills, for every database on the server.",
		Evidence: []string{strings.Join(logs, ", ") + ".",
			"Give each a TTL in the server's configuration, such as <query_log><ttl>event_date + INTERVAL 30 DAY DELETE</ttl></query_log>, and restart it: " +
				"ClickHouse renames the old table and starts a new one, which the TTL then keeps short. Drop the renamed one (query_log_0) once it is not needed."}}, true
}

// chMaintAlertsFor rings when a partition is near the parts at which
// ClickHouse refuses inserts: warning once inserts into it are slowed,
// critical at four fifths of the way to refusing them.
func chMaintAlertsFor(db Database, s *tunnel.ChMaintSurvey) []maintAlertWant {
	if s == nil || len(s.Partitions) == 0 {
		return nil
	}
	delay, throw := chThresholds(s)
	worst := slices.MaxFunc(s.Partitions, func(a, b tunnel.ChMaintPartition) int { return cmp.Compare(a.Parts, b.Parts) })
	if worst.Parts < delay {
		return nil
	}
	sev := "warning"
	if float64(worst.Parts) >= dueChAlertCritical*float64(throw) {
		sev = "critical"
	}
	return []maintAlertWant{{Key: "chparts:" + sev, Subject: "maint-chparts:" + db.ID, Severity: sev,
		Title: fmt.Sprintf("%s: partition %s of %s has %s parts", db.Name, worst.ID, worst.Table, dueCount(worst.Parts)),
		Detail: fmt.Sprintf("ClickHouse slows inserts into it past %s parts and refuses them with \"Too many parts\" past %s. "+
			"Merge it from Maintenance (Due lists it), and make the inserts into it fewer and larger.", dueCount(delay), dueCount(throw))}}
}
