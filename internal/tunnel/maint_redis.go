package tunnel

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

/*
Redis and Valkey maintenance on the run model (maint.go): rewriting the
append-only file, defragmenting memory, and giving freed memory back to
the system.

Most of Redis's upkeep is automatic, so there is little to run. What there
is belongs to the server, not to one db number: every kind takes an empty
target, and a run on any entry of a server is a run on all of it.

BGREWRITEAOF writes a new append-only file from what is in memory, in a
child process, while Redis goes on serving; Redis rewrites on its own when
the file has grown by auto-aof-rewrite-percentage, so a rewrite is due when
that is turned off or the file is far larger than the data. A rewrite
cannot be stopped once it has started, short of turning the append-only file
off, which Argus does not do: a cancel is honoured until the command is
sent, and after it the run follows the rewrite to its end.

Active defragmentation moves values to fill the holes the allocator left,
in the main thread, within the CPU limits of active-defrag-cycle-min and
-max. It needs Redis's own jemalloc. A run turns it on, follows it until
Redis finds nothing more to move or the time limit passes, and turns it
off again; a cancel turns it off at once. It is set with CONFIG SET only, so
a restart forgets it either way.

MEMORY PURGE asks jemalloc to give the pages it holds empty back to the
system: brief, and the only one of the three that is light.

The statement is written as redis-cli would take it, so what is approved
can be pasted into one.
*/

// Redis and Valkey maintenance kinds.
const (
	// MaintRDAOFRewrite rewrites the append-only file from memory, in the
	// background.
	MaintRDAOFRewrite = "rd.aof_rewrite"
	// MaintRDDefrag turns active defragmentation on for a while.
	MaintRDDefrag = "rd.defrag"
	// MaintRDMemoryPurge gives the allocator's empty pages back to the
	// system.
	MaintRDMemoryPurge = "rd.memory_purge"
)

// MaintRDDefragMinutes is how long a defragmentation run goes on at most
// when the run sets no time limit, and MaintRDDefragMaxMinutes the most it
// may set.
const (
	MaintRDDefragMinutes    = 30
	MaintRDDefragMaxMinutes = 240
)

// rdMaintOptions are the options each kind takes.
var rdMaintOptions = map[string][]string{
	MaintRDDefrag: {"maxMinutes"},
}

func rdMaintWeight(kind string) string {
	switch kind {
	case MaintRDMemoryPurge:
		return MaintLight
	case MaintRDAOFRewrite, MaintRDDefrag:
		// A rewrite forks, which copies pages as they are written and
		// costs disk; defragmenting takes CPU from the main thread.
		return MaintHeavy
	}
	return ""
}

// RDDefragMinutes is a defragmentation run's time limit, from its options.
func RDDefragMinutes(opts map[string]string) (int, error) {
	v := opts["maxMinutes"]
	if v == "" {
		return MaintRDDefragMinutes, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > MaintRDDefragMaxMinutes {
		return 0, fmt.Errorf("the time limit is 1 to %d minutes", MaintRDDefragMaxMinutes)
	}
	return n, nil
}

func rdMaintText(kind string, t MaintTarget, opts map[string]string) (string, error) {
	allowed := rdMaintOptions[kind]
	for _, k := range slices.Sorted(maps.Keys(opts)) {
		if !slices.Contains(allowed, k) {
			return "", fmt.Errorf("%s takes no %s option", kind, k)
		}
	}
	if t != (MaintTarget{}) {
		return "", errors.New("Redis maintenance works on the whole server, so it names no key, table or index")
	}
	switch kind {
	case MaintRDAOFRewrite:
		return "BGREWRITEAOF", nil
	case MaintRDMemoryPurge:
		return "MEMORY PURGE", nil
	case MaintRDDefrag:
		n, err := RDDefragMinutes(opts)
		if err != nil {
			return "", err
		}
		return "CONFIG SET activedefrag yes\n" +
			"CONFIG SET activedefrag no  # once Redis finds nothing more to move, or after " + strconv.Itoa(n) + " minutes", nil
	}
	return "", fmt.Errorf("unknown maintenance kind %q", kind)
}

/* ── Survey ─────────────────────────────────────────────────────────────── */

// RdMaintSurvey is what a Redis or Valkey survey found: the server's, as
// INFO, CONFIG GET and MEMORY DOCTOR tell it.
type RdMaintSurvey struct {
	// Server is "valkey" for Valkey and "" for Redis; Version is the
	// server's own.
	Server  string `json:"server,omitempty"`
	Version string `json:"version"`
	// Role is master or slave, as INFO replication says.
	Role string `json:"role,omitempty"`
	// Allocator is mem_allocator: jemalloc-5.3.0, libc.
	Allocator string `json:"allocator,omitempty"`

	// UsedMemory is what Redis allocated, and RSS what the system gives
	// it. FragRatio is their ratio, mem_fragmentation_ratio, and
	// FragBytes the difference.
	UsedMemory int64   `json:"usedMemory"`
	RSS        int64   `json:"rss"`
	FragRatio  float64 `json:"fragRatio"`
	FragBytes  int64   `json:"fragBytes"`
	// AllocatorFragRatio and AllocatorFragBytes are the part of it that is
	// holes inside the allocator's pages, which defragmentation can fill;
	// zero where the server does not say.
	AllocatorFragRatio float64 `json:"allocatorFragRatio,omitempty"`
	AllocatorFragBytes int64   `json:"allocatorFragBytes,omitempty"`
	// ActiveDefrag says activedefrag is on, and DefragRunning that it is
	// moving values now. DefragIgnoreBytes and DefragLower are the
	// fragmentation below which it does nothing: active-defrag-ignore-bytes
	// and active-defrag-threshold-lower, in percent.
	ActiveDefrag      bool  `json:"activeDefrag,omitempty"`
	DefragRunning     bool  `json:"defragRunning,omitempty"`
	DefragIgnoreBytes int64 `json:"defragIgnoreBytes,omitempty"`
	DefragLower       int64 `json:"defragLower,omitempty"`

	// AOF says the append-only file is on. AOFBaseSize is its size after
	// the last rewrite, AOFCurrentSize its size now. AutoRewritePct is
	// auto-aof-rewrite-percentage: Redis rewrites on its own when the file
	// has grown by that much, and never when it is 0.
	AOF            bool  `json:"aof,omitempty"`
	AOFRewriting   bool  `json:"aofRewriting,omitempty"`
	AOFScheduled   bool  `json:"aofScheduled,omitempty"`
	AOFBaseSize    int64 `json:"aofBaseSize,omitempty"`
	AOFCurrentSize int64 `json:"aofCurrentSize,omitempty"`
	AutoRewritePct int64 `json:"autoRewritePct"`
	// AOFRewriteFailed and AOFWriteFailed are aof_last_bgrewrite_status
	// and aof_last_write_status saying err.
	AOFRewriteFailed bool `json:"aofRewriteFailed,omitempty"`
	AOFWriteFailed   bool `json:"aofWriteFailed,omitempty"`
	// Saving says a background save or rewrite is running now.
	Saving bool `json:"saving,omitempty"`

	// Doctor is MEMORY DOCTOR's answer, and DoctorIssues that it found
	// something.
	Doctor       string `json:"doctor,omitempty"`
	DoctorIssues bool   `json:"doctorIssues,omitempty"`
}

// Jemalloc says the server's allocator is jemalloc, which active
// defragmentation and MEMORY PURGE need.
func (s *RdMaintSurvey) Jemalloc() bool { return strings.HasPrefix(s.Allocator, "jemalloc") }

// RdDoctorIssues says MEMORY DOCTOR's answer reports a problem, rather
// than that it found none or that the instance is too small to tell.
func RdDoctorIssues(text string) bool {
	t := strings.ToLower(text)
	return strings.Contains(t, "detected") && !strings.Contains(t, "can't find any memory issue")
}
