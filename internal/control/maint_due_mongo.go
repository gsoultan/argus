package control

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The Due list for a MongoDB database, from its survey (tunnel.MoMaintSurvey)
and the validate runs Argus has made on it.

Free space: WiredTiger reuses the space deleted documents leave, but keeps
it in the collection's file; compact gives it back to the disk. On a replica
set that is a rolling compact of the secondaries, which the plan may run,
and then the primary after it steps down, which a person chooses: a plan
never steps a primary down.

TTL: the TTL monitor deletes expired documents once a minute. When it is
turned off, or many documents are past their expiry by more than ten
minutes, it is not keeping up, and the collection grows with data that was
meant to be gone.

Validate: MongoDB does not record when a collection was last checked, so
Argus goes by its own validate runs. Every collection is due once a month,
the largest first, a few at a time so the list stays readable; one whose
last validate found damage is due at once, and points at Backups.
*/

const (
	dueMoFreeMin       = 256 << 20
	dueMoFreeRatio     = 0.2
	dueMoFreeMedium    = 10 << 30
	dueMoFreeHalf      = 0.5
	dueMoTTLBehind     = 1000
	dueMoValidateEvery = 30 * 24 * time.Hour
	dueMoValidateAtNow = 25
)

// moValidated is the last validate run Argus made on a collection.
type moValidated struct {
	At time.Time
	OK bool
	// Damaged says it ended because validate found damage, not because it
	// could not run.
	Damaged bool
	Error   string
}

// moMaintDue works out a MongoDB database's Due list from a survey read at
// now and the last validate run on each collection.
func moMaintDue(s *tunnel.MoMaintSurvey, validated map[string]moValidated, now time.Time) []MaintDue {
	if s == nil || s.Database == "" {
		return []MaintDue{}
	}
	var out []MaintDue
	for _, c := range s.Collections {
		if d, ok := dueMoDamaged(s, c, validated); ok {
			out = append(out, d)
		}
	}
	out = append(out, dueMoTTL(s)...)
	for _, c := range s.Collections {
		if d, ok := dueMoFree(s, c); ok {
			out = append(out, d)
		}
	}
	n := 0
	for _, c := range s.Collections {
		if n == dueMoValidateAtNow {
			break
		}
		if d, ok := dueMoValidate(s, c, validated, now); ok {
			out = append(out, d)
			n++
		}
	}
	rank := map[string]int{"high": 0, "medium": 1, "low": 2}
	slices.SortStableFunc(out, func(a, b MaintDue) int { return cmp.Compare(rank[a.Severity], rank[b.Severity]) })
	if out == nil {
		return []MaintDue{}
	}
	return out
}

// dueMoFree is a collection holding much free space.
func dueMoFree(s *tunnel.MoMaintSurvey, c tunnel.MoMaintCollection) (MaintDue, bool) {
	free, total := c.FreeBytes+c.IndexFreeBytes, c.StorageBytes+c.IndexBytes
	if c.Capped || free < dueMoFreeMin || total <= 0 || float64(free) < dueMoFreeRatio*float64(total) {
		return MaintDue{}, false
	}
	share := float64(free) / float64(total)
	sev := "low"
	if free >= dueMoFreeMedium || share >= dueMoFreeHalf {
		sev = "medium"
	}
	name := s.Database + "." + c.Name
	target := tunnel.MaintTarget{Schema: s.Database, Table: c.Name}
	d := MaintDue{ID: "free:" + name, Rule: "free-space", Severity: sev,
		Title: fmt.Sprintf("%s is %.0f%% free space", name, 100*share),
		Why: "Deleted documents leave their space in the collection's files. WiredTiger reuses it for new writes, but the files stay as big " +
			"on disk, and backups and resyncs carry them. Compact writes the collection and its indexes again without the gaps.",
		Evidence: []string{fmt.Sprintf("%s of its %s on disk is free (%s in the collection, %s in its indexes).",
			bytesWords(free), bytesWords(total), bytesWords(c.FreeBytes), bytesWords(c.IndexFreeBytes))}}
	switch {
	case s.ReplicaSet == "":
		d.Action = newAction("Compact", tunnel.MaintMoCompact, target, nil)
	case s.Secondaries == 0:
		d.Evidence = append(d.Evidence, "The replica set "+s.ReplicaSet+" has no healthy secondary, and compacting its primary in place "+
			"slows every operation on it, so Argus does not offer it. Add a member first.")
	default:
		d.Evidence = append(d.Evidence, fmt.Sprintf("Compacting goes a member at a time: the %d secondaries first, each caught up before the next, "+
			"then the primary once it has stepped down, which interrupts writes for the seconds an election takes.", s.Secondaries))
		d.Action = newAction("Compact the secondaries", tunnel.MaintMoCompact, target, nil)
		d.Also = []MaintAction{*newAction("Step down and compact the primary…", tunnel.MaintMoCompactPrimary, target, nil)}
	}
	return d, true
}

// dueMoTTL is the TTL monitor turned off while the database has TTL
// indexes, or a TTL index whose expired documents are piling up.
func dueMoTTL(s *tunnel.MoMaintSurvey) []MaintDue {
	var out []MaintDue
	var indexes []string
	for _, c := range s.Collections {
		for _, t := range c.TTL {
			indexes = append(indexes, s.Database+"."+c.Name+" ("+t.Index+")")
		}
	}
	if len(indexes) == 0 {
		return out
	}
	if !s.TTLMonitor {
		ev := []string{"ttlMonitorEnabled is false on this server. Turn it on with db.adminCommand({ setParameter: 1, ttlMonitorEnabled: true }), " +
			"and in the configuration file so it stays on after a restart."}
		if len(indexes) > 5 {
			indexes = append(indexes[:5], fmt.Sprintf("and %d more", len(indexes)-5))
		}
		ev = append(ev, "TTL indexes here: "+strings.Join(indexes, ", ")+".")
		return append(out, MaintDue{ID: "ttl-off", Rule: "ttl-off", Severity: "high",
			Title:    "The TTL monitor is turned off",
			Why:      "Nothing deletes the documents TTL indexes say have expired, so the collections keep growing with data meant to be gone.",
			Evidence: ev})
	}
	for _, c := range s.Collections {
		for _, t := range c.TTL {
			if t.Expired < dueMoTTLBehind {
				continue
			}
			name := s.Database + "." + c.Name
			count := dueCount(t.Expired)
			if t.Expired >= tunnel.MoMaintTTLCount {
				count = "at least " + count
			}
			out = append(out, MaintDue{ID: "ttl:" + name + ":" + t.Index, Rule: "ttl-behind", Severity: "medium",
				Title: "Expired documents are piling up in " + name,
				Why: "The TTL monitor deletes expired documents once a minute, a batch at a time. When more expire than it deletes, " +
					"they stay, and the collection grows.",
				Evidence: []string{
					fmt.Sprintf("%s documents are more than 10 minutes past the expiry %s sets (%s).", count, t.Index, moExpiryWords(t)),
					"The monitor only deletes on the primary, and pauses while the primary is busy with an index build or a step down. " +
						"If it keeps falling behind, delete in batches yourself, or expire on a coarser field.",
				}})
		}
	}
	return out
}

// dueMoValidate is a collection Argus has not validated within a month.
func dueMoValidate(s *tunnel.MoMaintSurvey, c tunnel.MoMaintCollection, validated map[string]moValidated, now time.Time) (MaintDue, bool) {
	v, ok := validated[c.Name]
	if ok && v.Damaged {
		return MaintDue{}, false // dueMoDamaged has it
	}
	if ok && v.OK && now.Sub(v.At) < dueMoValidateEvery {
		return MaintDue{}, false
	}
	name := s.Database + "." + c.Name
	ev := "Argus has not validated it yet."
	if ok && v.OK {
		ev = "Argus last validated it " + ageWords(int64(now.Sub(v.At).Seconds())) + " ago, and it was sound."
	} else if ok {
		ev = "The last validate did not finish: " + v.Error
	}
	return MaintDue{ID: "validate:" + name, Rule: "validate", Severity: "low",
		Title: "Validate " + name,
		Why: "Validate reads a collection and its indexes and checks they agree, which is how damage on disk is found before a query trips on it. " +
			"It runs in the background, from the last checkpoint: reads and writes go on.",
		Evidence: []string{ev, "Argus validates each collection once a month."},
		Action:   newAction("Validate", tunnel.MaintMoValidate, tunnel.MaintTarget{Schema: s.Database, Table: c.Name}, nil)}, true
}

// dueMoDamaged is a collection whose last validate found damage.
func dueMoDamaged(s *tunnel.MoMaintSurvey, c tunnel.MoMaintCollection, validated map[string]moValidated) (MaintDue, bool) {
	v, ok := validated[c.Name]
	if !ok || !v.Damaged {
		return MaintDue{}, false
	}
	name := s.Database + "." + c.Name
	return MaintDue{ID: "damaged:" + name, Rule: "validate-failed", Severity: "high",
		Title: "Validate found damage in " + name,
		Why: "Its data and its indexes disagree, or a record could not be read. Queries through the damaged index can miss documents or return " +
			"ones that are gone. Restore it from a backup (Backups), or resync this member from a healthy one; then validate again.",
		Evidence: []string{v.Error, "Found " + v.At.UTC().Format("2 Jan 2006 15:04") + " UTC."},
		Action:   newAction("Validate again", tunnel.MaintMoValidate, tunnel.MaintTarget{Schema: s.Database, Table: c.Name}, nil)}, true
}

// moMaintDamaged says a failed validate run ended because validate found
// damage: the agent's own words for it (moValidateAnswer), not MongoDB's.
func moMaintDamaged(errText string) bool {
	return strings.HasPrefix(errText, "validate found")
}

// MoValidated reads the last validate run Argus made on each collection of
// a MongoDB database.
func (s *Store) MoValidated(ctx context.Context, dbID string) (map[string]moValidated, error) {
	rows, err := s.db(ctx).Query(ctx, `SELECT DISTINCT ON (target->>'table') target->>'table', state, error, finished_at
		FROM db_maint_runs WHERE database_id = $1::uuid AND kind = $2 AND state IN ('done', 'failed') AND finished_at IS NOT NULL
		ORDER BY target->>'table', finished_at DESC`, dbID, tunnel.MaintMoValidate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]moValidated{}
	for rows.Next() {
		var name, state, errText string
		var at time.Time
		if err := rows.Scan(&name, &state, &errText, &at); err != nil {
			return nil, err
		}
		out[name] = moValidated{At: at, OK: state == "done", Damaged: state == "failed" && moMaintDamaged(errText), Error: errText}
	}
	return out, rows.Err()
}

// moExpiryWords says when a TTL index's documents expire.
func moExpiryWords(t tunnel.MoMaintTTL) string {
	if t.ExpireAfter <= 0 {
		return "at the time in " + t.Field
	}
	return ageWords(t.ExpireAfter) + " after " + t.Field
}
