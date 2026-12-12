package tunnel

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

/*
ClickHouse maintenance on the run model (maint.go): merging a partition's
parts, merging everything (FINAL), applying a changed TTL to the parts
already written, killing a mutation that cannot finish, and dropping the
detached parts ClickHouse set aside.

The target names the database (Schema) and a table in it (Table). What a
kind works on inside the table comes as an option, from the survey: the
partition's ID (system.parts partition_id, which PARTITION ID takes whatever
the partition key is), the mutation's ID, the detached parts' names. Each is
checked against a pattern and goes into the statement as a quoted literal.

On a replicated table the statements go to the replica the agent reaches,
and ClickHouse hands them on: OPTIMIZE puts the merge in the replication log
and waits for this replica to do it; MATERIALIZE TTL and KILL MUTATION are
the table's on every replica; a detached part is this replica's own.

The statement is written as clickhouse-client would take it, so what is
approved can be pasted into one.
*/

// ClickHouse maintenance kinds.
const (
	// MaintCHOptimize merges one partition's parts, as a background merge
	// would. Reads and inserts go on.
	MaintCHOptimize = "ch.optimize"
	// MaintCHOptimizeFinal merges every part of the table, or of one
	// partition, into one per partition: it rewrites all of it.
	MaintCHOptimizeFinal = "ch.optimize_final"
	// MaintCHMaterializeTTL applies the table's TTL to the parts written
	// before it was set or changed, as a mutation.
	MaintCHMaterializeTTL = "ch.materialize_ttl"
	// MaintCHKillMutation stops a mutation and forgets it: the parts it
	// already rewrote stay rewritten, the rest stay as they were.
	MaintCHKillMutation = "ch.kill_mutation"
	// MaintCHDropDetached deletes detached parts from the disk.
	MaintCHDropDetached = "ch.drop_detached"
)

// chMaintOptions are the options each ClickHouse kind takes, and whether
// it must have them.
var chMaintOptions = map[string]map[string]bool{
	MaintCHOptimize:       {"partition": true},
	MaintCHOptimizeFinal:  {"partition": false},
	MaintCHMaterializeTTL: {"partition": false},
	MaintCHKillMutation:   {"mutation": true},
	MaintCHDropDetached:   {"parts": true},
}

// MaintCHDetachedMax is the most detached parts one run drops.
const MaintCHDetachedMax = 100

func chMaintWeight(kind string) string {
	switch kind {
	case MaintCHOptimize, MaintCHMaterializeTTL:
		return MaintHeavy
	case MaintCHOptimizeFinal:
		// It does not lock the table, but it rewrites all of it, and on a
		// large table that is hours of disk and CPU that every query
		// shares: a person chooses it, and a plan never runs it.
		return MaintLocks
	case MaintCHKillMutation, MaintCHDropDetached:
		return MaintDrops
	}
	return ""
}

func chMaintText(kind string, t MaintTarget, opts map[string]string) (string, error) {
	allowed := chMaintOptions[kind]
	for _, k := range slices.Sorted(maps.Keys(opts)) {
		if _, ok := allowed[k]; !ok {
			return "", fmt.Errorf("%s takes no %s option", kind, k)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(allowed)) {
		if allowed[k] && opts[k] == "" {
			return "", fmt.Errorf("%s needs the %s", kind, chOptionWords[k])
		}
	}
	if t.Schema == "" {
		return "", errors.New("name the database the table is in")
	}
	if !ValidClickHouseDB(t.Schema) {
		return "", fmt.Errorf("%q is not a database Argus works on", t.Schema)
	}
	if t.Table == "" {
		return "", errors.New("name the table")
	}
	if err := ValidClickHouseTable(t.Table); err != nil {
		return "", err
	}
	if t.Index != "" {
		return "", errors.New("ClickHouse maintenance works on a table, not an index")
	}
	table := ClickHouseIdent(t.Schema) + "." + ClickHouseIdent(t.Table)
	partition := ""
	if p := opts["partition"]; p != "" {
		if !validCHPartitionID(p) {
			return "", fmt.Errorf("%q is not a partition ID", p)
		}
		partition = " PARTITION ID " + ClickHouseString(p)
	}
	switch kind {
	case MaintCHOptimize:
		return "OPTIMIZE TABLE " + table + partition, nil
	case MaintCHOptimizeFinal:
		return "OPTIMIZE TABLE " + table + partition + " FINAL", nil
	case MaintCHMaterializeTTL:
		if partition != "" {
			partition = " IN" + partition
		}
		return "ALTER TABLE " + table + " MATERIALIZE TTL" + partition, nil
	case MaintCHKillMutation:
		m := opts["mutation"]
		if !validCHMutationID(m) {
			return "", fmt.Errorf("%q is not a mutation ID", m)
		}
		return "KILL MUTATION WHERE database = " + ClickHouseString(t.Schema) + " AND table = " + ClickHouseString(t.Table) +
			" AND mutation_id = " + ClickHouseString(m), nil
	case MaintCHDropDetached:
		parts, err := CHDetachedParts(opts["parts"])
		if err != nil {
			return "", err
		}
		lines := make([]string, len(parts))
		for i, p := range parts {
			lines[i] = "ALTER TABLE " + table + " DROP DETACHED PART " + ClickHouseString(p) + " SETTINGS allow_drop_detached = 1"
		}
		return strings.Join(lines, "\n"), nil
	}
	return "", fmt.Errorf("unknown maintenance kind %q", kind)
}

var chOptionWords = map[string]string{
	"partition": "partition's ID",
	"mutation":  "mutation's ID",
	"parts":     "detached parts' names",
}

// CHDetachedParts reads the parts option: names separated by commas, each
// once, at most MaintCHDetachedMax.
func CHDetachedParts(s string) ([]string, error) {
	var out []string
	for p := range strings.SplitSeq(s, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !validCHPartName(p) {
			return nil, fmt.Errorf("%q is not a detached part's name", p)
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	switch {
	case len(out) == 0:
		return nil, errors.New("name the detached parts to drop")
	case len(out) > MaintCHDetachedMax:
		return nil, fmt.Errorf("one run drops at most %d detached parts", MaintCHDetachedMax)
	}
	return out, nil
}

// ValidClickHouseTable checks a table name a target carries: text with no
// control characters, as ClickHouse keeps it.
func ValidClickHouseTable(n string) error {
	if n == "" || len(n) > 255 || !utf8.ValidString(n) || strings.TrimSpace(n) != n || strings.ContainsAny(n, "/\\") {
		return fmt.Errorf("%q is not a table name", n)
	}
	for _, r := range n {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%q is not a table name", n)
		}
	}
	return nil
}

// chToken says s is 1 to n characters of letters, digits and extra.
func chToken(s string, n int, extra string) bool {
	if s == "" || len(s) > n {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(extra, r)) {
			return false
		}
	}
	return true
}

// A partition ID is "all" for an unpartitioned table, the key's value for
// a number or a date (202401, -1), or a hash.
func validCHPartitionID(s string) bool { return chToken(s, 128, "_-") }

// A mutation ID is mutation_N.txt on a MergeTree, a number on a
// replicated one.
func validCHMutationID(s string) bool { return chToken(s, 128, "_.-") }

// A detached part's name is its reason, if any, and the part's own name:
// broken-on-start_202401_1_1_0, ignored_all_3_3_0, all_1_1_0_try2.
func validCHPartName(s string) bool { return chToken(s, 255, "_-") }

/* ── Survey ─────────────────────────────────────────────────────────────── */

// ChMaintSurvey is what a ClickHouse survey found, for the database it was
// run in.
type ChMaintSurvey struct {
	// Database is the database surveyed, which a target names.
	Database string `json:"database"`
	Version  string `json:"version"`
	// PartsToDelay and PartsToThrow are the server's MergeTree settings:
	// past the first, an insert into a partition with that many active
	// parts is slowed down; past the second it fails with "Too many
	// parts".
	PartsToDelay int64 `json:"partsToDelay"`
	PartsToThrow int64 `json:"partsToThrow"`
	// Tables are its MergeTree tables, largest first.
	Tables []ChMaintTable `json:"tables"`
	// Partitions are those with the most active parts.
	Partitions []ChMaintPartition `json:"partitions"`
	// Mutations are those not done yet.
	Mutations []ChMaintMutation `json:"mutations"`
	Detached  []ChMaintDetached `json:"detached"`
	// SystemLogs are the server's own log tables (system.query_log and
	// the rest), which every database on it shares.
	SystemLogs []ChMaintSystemLog `json:"systemLogs"`
	Truncated  bool               `json:"truncated,omitempty"`
}

// ChMaintTable is one MergeTree table.
type ChMaintTable struct {
	Name       string `json:"name"`
	Engine     string `json:"engine"`
	Replicated bool   `json:"replicated,omitempty"`
	Rows       int64  `json:"rows"`
	Bytes      int64  `json:"bytes"`
	Parts      int64  `json:"parts"`
	Partitions int64  `json:"partitions"`
	// TTL says the table has a TTL, which ch.materialize_ttl applies.
	TTL bool `json:"ttl,omitempty"`
}

// ChMaintPartition is one partition's active parts.
type ChMaintPartition struct {
	Table string `json:"table"`
	ID    string `json:"id"`
	Parts int64  `json:"parts"`
	Rows  int64  `json:"rows"`
	Bytes int64  `json:"bytes"`
}

// ChMaintMutation is a mutation that has not finished.
type ChMaintMutation struct {
	Table     string    `json:"table"`
	ID        string    `json:"id"`
	Command   string    `json:"command"`
	Created   time.Time `json:"created"`
	PartsToDo int64     `json:"partsToDo"`
	// FailReason is why it failed the last time it tried a part, and
	// FailedAt when; a mutation that fails keeps trying.
	FailReason string     `json:"failReason,omitempty"`
	FailedAt   *time.Time `json:"failedAt,omitempty"`
}

// ChMaintDetached is a part in a table's detached folder: ClickHouse puts
// a part there when it finds it broken or does not expect it (Reason says
// which), and a person when they detach it (no reason).
type ChMaintDetached struct {
	Table     string `json:"table"`
	Name      string `json:"name"`
	Partition string `json:"partition,omitempty"`
	Reason    string `json:"reason,omitempty"`
	// Bytes is its size on disk; zero where the server does not say.
	Bytes int64 `json:"bytes,omitempty"`
}

// ChMaintSystemLog is one of the server's log tables.
type ChMaintSystemLog struct {
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
	// TTL says the server's configuration gives it one: without, it keeps
	// every row it ever logged.
	TTL bool `json:"ttl"`
}

// CHDetachedDroppable says ClickHouse set the part aside itself, for a
// reason that means nothing will attach it again. A part a person detached
// has no reason, and is theirs to attach or drop.
func CHDetachedDroppable(reason string) bool {
	switch reason {
	case "broken", "broken-on-start", "unexpected", "ignored", "noquorum", "clone", "covered-by-broken", "deleting", "tmp-fetch":
		return true
	}
	return false
}
