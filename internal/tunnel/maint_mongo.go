package tunnel

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

/*
MongoDB maintenance on the run model (maint.go): validate, compact one
member at a time, rebuilding an index, and clearing the plan cache.

The target names the database (Schema), a collection in it (Table) and, to
rebuild one, an index (Index). The agent refuses a run whose database is not
the one the grant is for.

A replica set is compacted a member at a time: mo.compact compacts each
secondary in turn, waiting for it to catch up before the next, and never
touches the primary, which keeps serving. mo.compact_primary is the last
step and is approved on its own: the primary steps down, which interrupts
writes for the seconds an election takes, and is then compacted as the
secondary it has become. A standalone server is compacted by mo.compact.

An index is rebuilt by dropping it and building it again from its own
definition. On a replica set the build runs on every member at once, so
there is no rolling build here: that needs each member restarted out of the
set, which Argus does not do. While it builds, the queries that used it read
the collection instead. A cancel is honoured until the drop; after it, the
build runs to the end, since stopping it would leave the collection without
the index.

The statement is written as mongosh would take it, so what is approved can
be pasted into a shell.
*/

// MongoDB maintenance kinds.
const (
	// MaintMoValidate checks a collection's data and indexes, in the
	// background: reads and writes go on.
	MaintMoValidate = "mo.validate"
	// MaintMoCompact gives a collection's free space back to the disk, on
	// each secondary in turn, or on a standalone server.
	MaintMoCompact = "mo.compact"
	// MaintMoCompactPrimary steps the primary down and compacts it once it
	// is a secondary.
	MaintMoCompactPrimary = "mo.compact_primary"
	// MaintMoRebuildIndex drops an index and builds it again from its own
	// definition.
	MaintMoRebuildIndex = "mo.rebuild_index"
	// MaintMoPlanCacheClear forgets the query plans a collection's queries
	// cached, so they are chosen again.
	MaintMoPlanCacheClear = "mo.plan_cache_clear"
)

// MaintMoStepDownSecs is how long a primary that steps down for
// mo.compact_primary may not be elected again.
const MaintMoStepDownSecs = 60

func moMaintWeight(kind string) string {
	switch kind {
	case MaintMoValidate, MaintMoPlanCacheClear:
		return MaintLight
	case MaintMoCompact:
		return MaintHeavy
	case MaintMoCompactPrimary:
		return MaintLocks
	case MaintMoRebuildIndex:
		return MaintDrops
	}
	return ""
}

// MongoJS is s as a JavaScript string literal.
func MongoJS(s string) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	_ = e.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}

func moMaintText(kind string, t MaintTarget, opts map[string]string) (string, error) {
	if len(opts) > 0 {
		return "", fmt.Errorf("%s takes no options", kind)
	}
	if t.Schema == "" {
		return "", errors.New("name the database the collection is in")
	}
	if !ValidMongoDB(t.Schema) {
		return "", fmt.Errorf("%q is not a database Argus works on", t.Schema)
	}
	if t.Table == "" {
		return "", errors.New("name the collection")
	}
	if err := ValidMongoCollection(t.Table); err != nil {
		return "", err
	}
	if kind == MaintMoRebuildIndex {
		if err := validMongoIndex(t.Index); err != nil {
			return "", err
		}
	} else if t.Index != "" {
		return "", errors.New("this works on a collection, not an index")
	}
	db := "db.getSiblingDB(" + MongoJS(t.Schema) + ")"
	cmd := func(k string, extra string) string {
		return db + ".runCommand({ " + k + ": " + MongoJS(t.Table) + extra + " })"
	}
	switch kind {
	case MaintMoValidate:
		return cmd("validate", ", background: true"), nil
	case MaintMoCompact:
		return cmd("compact", "") + " // on each secondary in turn, or the standalone server", nil
	case MaintMoCompactPrimary:
		return fmt.Sprintf("db.adminCommand({ replSetStepDown: %d })\n", MaintMoStepDownSecs) +
			cmd("compact", "") + " // on the old primary, once it is a secondary", nil
	case MaintMoRebuildIndex:
		return cmd("dropIndexes", ", index: "+MongoJS(t.Index)) + "\n" +
			cmd("createIndexes", ", indexes: [/* its definition, as it was */]"), nil
	case MaintMoPlanCacheClear:
		return cmd("planCacheClear", ""), nil
	}
	return "", fmt.Errorf("unknown maintenance kind %q", kind)
}

// ValidMongoCollection checks a collection name a target carries: what
// MongoDB allows, and not one of its own system collections.
func ValidMongoCollection(n string) error {
	switch {
	case n == "" || len(n) > 255 || !utf8.ValidString(n) || strings.ContainsAny(n, "$\x00\r\n"):
		return fmt.Errorf("%q is not a collection name", n)
	case strings.HasPrefix(n, "system."):
		return fmt.Errorf("%s is MongoDB's own; Argus does not maintain it", n)
	}
	return nil
}

func validMongoIndex(n string) error {
	switch {
	case n == "":
		return errors.New("name the index to rebuild")
	case n == "_id_":
		return errors.New("the _id index cannot be dropped, so it is not rebuilt this way; compact the collection instead")
	case len(n) > 255 || !utf8.ValidString(n) || strings.ContainsAny(n, "\x00\r\n"):
		return fmt.Errorf("%q is not an index name", n)
	}
	return nil
}

/* ── Survey ─────────────────────────────────────────────────────────────── */

// MoMaintTTLCount is the most expired documents a survey counts in one TTL
// index: past it, it says "at least".
const MoMaintTTLCount = 10000

// MoMaintTTLGrace is how long past its expiry a document must be to count
// as left behind: the TTL monitor runs every minute, and a busy one takes
// longer.
const MoMaintTTLGraceSecs = 600

// MoMaintSurvey is what a MongoDB survey found, for the database it was
// run in.
type MoMaintSurvey struct {
	// Database is the database surveyed, which a target names.
	Database string `json:"database"`
	Version  string `json:"version"`
	// ReplicaSet is the set's name; empty on a standalone server.
	ReplicaSet string `json:"replicaSet,omitempty"`
	// Primary says the member the agent reaches takes writes (the primary,
	// or a standalone server).
	Primary bool `json:"primary"`
	// Secondaries counts the healthy secondaries that hold data, which
	// mo.compact works through.
	Secondaries int `json:"secondaries,omitempty"`
	// TTLMonitor says the server deletes expired documents
	// (ttlMonitorEnabled).
	TTLMonitor    bool                `json:"ttlMonitor"`
	DatabaseBytes int64               `json:"databaseBytes"`
	Collections   []MoMaintCollection `json:"collections"`
	Truncated     bool                `json:"truncated,omitempty"`
}

// MoMaintCollection is one collection's size, the space it holds that is
// free, and its TTL indexes.
type MoMaintCollection struct {
	Name  string `json:"name"`
	Count int64  `json:"count"`
	// DataBytes is its documents' size uncompressed; StorageBytes what they
	// take on disk, of which FreeBytes is free (reused for new writes, and
	// given back to the disk only by compact).
	DataBytes    int64 `json:"dataBytes"`
	StorageBytes int64 `json:"storageBytes"`
	FreeBytes    int64 `json:"freeBytes"`
	// IndexBytes is its indexes on disk, of which IndexFreeBytes is free.
	IndexBytes     int64 `json:"indexBytes"`
	IndexFreeBytes int64 `json:"indexFreeBytes,omitempty"`
	// Indexes are its index names other than _id_, which mo.rebuild_index
	// may name.
	Indexes []string     `json:"indexes,omitempty"`
	TTL     []MoMaintTTL `json:"ttl,omitempty"`
	Capped  bool         `json:"capped,omitempty"`
}

// MoMaintTTL is a TTL index, and how many documents it should have deleted
// by now and has not.
type MoMaintTTL struct {
	Index       string `json:"index"`
	Field       string `json:"field"`
	ExpireAfter int64  `json:"expireAfter"`
	// Expired counts documents past their expiry by more than
	// MoMaintTTLGraceSecs, up to MoMaintTTLCount; -1 when it could not be
	// counted.
	Expired int64 `json:"expired"`
}
