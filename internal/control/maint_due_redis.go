package control

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The Due list for a Redis or Valkey server, from its survey
(tunnel.RdMaintSurvey). Every item is the server's, whichever db number the
entry is for.

Fragmentation: mem_fragmentation_ratio is the memory the system gives Redis
over what Redis allocated. High, it is either holes inside the allocator's
pages, which active defragmentation fills by moving values, or pages the
allocator holds empty, which MEMORY PURGE gives back; allocator_frag_bytes
says how much is the first. Below 1 it means part of Redis is swapped out,
which no maintenance fixes.

The append-only file grows with every write and is rewritten from memory
when it has grown by auto-aof-rewrite-percentage since the last rewrite.
With that at 0 it is never rewritten on its own; a rewrite that failed, or
a file Redis could not write, needs a person whatever its size.

MEMORY DOCTOR is Redis's own reading of its memory; what it reports is
shown as it says it.
*/

const (
	dueRdFragMin       = 100 << 20
	dueRdFragMedium    = 1.5
	dueRdFragHigh      = 2.0
	dueRdFragHighBytes = 1 << 30
	dueRdSwapRatio     = 0.9
	dueRdAOFMin        = 64 << 20
	dueRdAOFLow        = 2.0
	dueRdAOFMedium     = 4.0
	// Redis's own defaults, for a survey that could not read them.
	dueRdDefragIgnore = 100 << 20
	dueRdDefragLower  = 10
)

// rdMaintDue works out a Redis server's Due list from its survey.
func rdMaintDue(s *tunnel.RdMaintSurvey) []MaintDue {
	if s == nil || s.Version == "" {
		return []MaintDue{}
	}
	var out []MaintDue
	for _, f := range []func(*tunnel.RdMaintSurvey) (MaintDue, bool){dueRdSwap, dueRdFrag, dueRdAOFFailed, dueRdAOFWrite, dueRdAOF, dueRdDoctor} {
		if d, ok := f(s); ok {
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

// rdName is the server as a person calls it.
func rdName(s *tunnel.RdMaintSurvey) string {
	if s.Server == "valkey" {
		return "Valkey"
	}
	return "Redis"
}

// rdDefragable says active defragmentation would find holes to fill.
func rdDefragable(s *tunnel.RdMaintSurvey) bool {
	ignore, lower := s.DefragIgnoreBytes, s.DefragLower
	if ignore <= 0 {
		ignore = dueRdDefragIgnore
	}
	if lower <= 0 {
		lower = dueRdDefragLower
	}
	return s.Jemalloc() && s.AllocatorFragBytes >= ignore && (s.AllocatorFragRatio-1)*100 >= float64(lower)
}

func dueRdSwap(s *tunnel.RdMaintSurvey) (MaintDue, bool) {
	if s.FragRatio <= 0 || s.FragRatio >= dueRdSwapRatio || s.UsedMemory < dueRdFragMin {
		return MaintDue{}, false
	}
	n := rdName(s)
	return MaintDue{ID: "swapping", Rule: "swapping", Severity: "high",
		Title: fmt.Sprintf("Part of %s's memory is swapped out", n),
		Why: n + " keeps everything in memory and answers from it in microseconds; a value on swap takes a disk read, " +
			"and every command waits behind it. No maintenance fixes this: the server needs more memory, or " + n + " a lower maxmemory.",
		Evidence: []string{
			fmt.Sprintf("%s allocated %s, and the system gives it %s (mem_fragmentation_ratio %.2f).", n, bytesWords(s.UsedMemory), bytesWords(s.RSS), s.FragRatio),
		}}, true
}

func dueRdFrag(s *tunnel.RdMaintSurvey) (MaintDue, bool) {
	var sev string
	switch {
	case s.FragBytes < dueRdFragMin || s.FragRatio < dueRdFragMedium:
		return MaintDue{}, false
	case s.FragRatio >= dueRdFragHigh && s.FragBytes >= dueRdFragHighBytes:
		sev = "high"
	default:
		sev = "medium"
	}
	n := rdName(s)
	ev := []string{fmt.Sprintf("%s allocated %s, and the system gives it %s: %s more (mem_fragmentation_ratio %.2f).",
		n, bytesWords(s.UsedMemory), bytesWords(s.RSS), bytesWords(s.FragBytes), s.FragRatio)}
	if s.AllocatorFragBytes > 0 {
		ev = append(ev, fmt.Sprintf("Of that, %s is holes inside the allocator's pages (allocator_frag_ratio %.2f), which defragmenting fills.",
			bytesWords(s.AllocatorFragBytes), s.AllocatorFragRatio))
	}
	d := MaintDue{ID: "fragmentation", Rule: "fragmentation", Severity: sev,
		Title: fmt.Sprintf("%s holds %s more memory than its data needs", n, bytesWords(s.FragBytes)),
		Why: "When keys are deleted or shrink, the allocator keeps the pages they were on while anything else is on them, so " + n +
			" holds memory nothing uses. It counts toward the server's memory, though not toward maxmemory, so " + n +
			" can run the server out of memory below its own limit."}
	purge := newAction("Give empty pages back (MEMORY PURGE)", tunnel.MaintRDMemoryPurge, tunnel.MaintTarget{}, nil)
	switch {
	case !s.Jemalloc():
		ev = append(ev, n+" uses "+s.Allocator+", so it can neither defragment nor purge: a restart, or a failover to a replica, gives the memory back.")
	case s.ActiveDefrag:
		ev = append(ev, "activedefrag is on, so "+n+" defragments on its own as it needs to.")
		d.Action = purge
	case rdDefragable(s):
		d.Action = newAction("Defragment for up to 30 minutes", tunnel.MaintRDDefrag, tunnel.MaintTarget{}, nil)
		d.Also = []MaintAction{*purge}
	default:
		ev = append(ev, "Little of it is holes defragmenting would fill; most is pages the allocator holds empty, which MEMORY PURGE gives back.")
		d.Action = purge
	}
	d.Evidence = ev
	return d, true
}

func dueRdAOFFailed(s *tunnel.RdMaintSurvey) (MaintDue, bool) {
	if !s.AOF || !s.AOFRewriteFailed || s.AOFRewriting || s.AOFScheduled {
		return MaintDue{}, false
	}
	n := rdName(s)
	return MaintDue{ID: "aof-rewrite-failed", Rule: "aof", Severity: "high",
		Title: "The last rewrite of the append-only file failed",
		Why: "The file keeps growing until a rewrite succeeds, and a restart replays all of it. " + n + "'s log says why the rewrite failed; " +
			"most often the disk was full.",
		Evidence: []string{fmt.Sprintf("aof_last_bgrewrite_status is err; the file is %s.", bytesWords(s.AOFCurrentSize))},
		Action:   newAction("Rewrite the append-only file", tunnel.MaintRDAOFRewrite, tunnel.MaintTarget{}, nil)}, true
}

func dueRdAOFWrite(s *tunnel.RdMaintSurvey) (MaintDue, bool) {
	if !s.AOF || !s.AOFWriteFailed {
		return MaintDue{}, false
	}
	n := rdName(s)
	return MaintDue{ID: "aof-write-failed", Rule: "aof-write", Severity: "high",
		Title: n + " could not write to the append-only file",
		Why: "While it cannot, " + n + " refuses every write command with a MISCONF error, to lose nothing it acknowledged. " +
			"Its log says why; most often the disk is full or the file system went read-only.",
		Evidence: []string{"aof_last_write_status is err."}}, true
}

func dueRdAOF(s *tunnel.RdMaintSurvey) (MaintDue, bool) {
	if !s.AOF || s.AOFRewriting || s.AOFScheduled || s.AOFRewriteFailed || s.AOFBaseSize <= 0 || s.AOFCurrentSize < dueRdAOFMin {
		return MaintDue{}, false
	}
	growth := float64(s.AOFCurrentSize) / float64(s.AOFBaseSize)
	var sev string
	switch {
	case growth >= dueRdAOFMedium:
		sev = "medium"
	case growth >= dueRdAOFLow:
		sev = "low"
	default:
		return MaintDue{}, false
	}
	n := rdName(s)
	ev := []string{fmt.Sprintf("The file is %s, %.1f× the %s it was after its last rewrite.", bytesWords(s.AOFCurrentSize), growth, bytesWords(s.AOFBaseSize))}
	if s.AutoRewritePct == 0 {
		ev = append(ev, "auto-aof-rewrite-percentage is 0, so "+n+" never rewrites it on its own. Setting it (100 is the default) under Tuning makes this item go away for good.")
	} else {
		ev = append(ev, fmt.Sprintf("%s rewrites it on its own once it has grown by %d%%, and has not yet.", n, s.AutoRewritePct))
	}
	return MaintDue{ID: "aof", Rule: "aof", Severity: sev,
		Title: fmt.Sprintf("The append-only file has grown to %.1f× its rewritten size", growth),
		Why: "Every write is appended, so the file holds each key's whole history. A restart replays all of it, and a larger file is a slower start. " +
			"A rewrite writes it again from what is in memory, in the background.",
		Evidence: ev,
		Action:   newAction("Rewrite the append-only file", tunnel.MaintRDAOFRewrite, tunnel.MaintTarget{}, nil)}, true
}

func dueRdDoctor(s *tunnel.RdMaintSurvey) (MaintDue, bool) {
	if !s.DoctorIssues {
		return MaintDue{}, false
	}
	var ev []string
	for _, l := range strings.Split(s.Doctor, "\n") {
		l = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "*"))
		if l != "" {
			ev = append(ev, l)
		}
	}
	n := rdName(s)
	return MaintDue{ID: "doctor", Rule: "doctor", Severity: "low",
		Title:    "MEMORY DOCTOR found something to look at",
		Why:      n + "'s own reading of its memory, as it says it. Argus runs nothing for it; what it suggests is a setting or a change in how keys are written.",
		Evidence: ev}, true
}
