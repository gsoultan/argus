package tunnel

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

/*
Global transaction ids, as MySQL and MariaDB print them, read far enough for
a cluster: how many transactions a server holds (its position, compared
across members the way a Postgres LSN is), and what one server holds that
another lacks (errant transactions, which stop a former primary rejoining).

MySQL's gtid_executed is a set: source uuid, optionally a tag (8.3 and
later), then intervals of sequence numbers:

	3e11fa47-71ca-11e1-9e33-c80aa9429562:1-5:11-18,
	ad9a1c88-71ca-11e1-9e33-c80aa9429562:tag:1-3

MariaDB's gtid_current_pos is one position per replication domain:
domain-server-sequence, where the sequence counts every transaction in that
domain whichever server wrote it:

	0-1-1052,1-3-17
*/

// GTIDSet is a MySQL GTID set: for each source (uuid, or uuid:tag), its
// intervals, sorted and merged, inclusive at both ends.
type GTIDSet map[string][][2]uint64

// ParseGTIDSet reads a MySQL GTID set; an empty string is the empty set.
func ParseGTIDSet(s string) (GTIDSet, error) {
	out := GTIDSet{}
	for part := range strings.SplitSeq(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		fields := strings.Split(part, ":")
		if len(fields) < 2 {
			return nil, fmt.Errorf("not a GTID set: %q", part)
		}
		key := strings.ToLower(fields[0])
		for _, f := range fields[1:] {
			lo, hi, isRange := strings.Cut(f, "-")
			a, err := strconv.ParseUint(lo, 10, 64)
			if err != nil {
				if isRange {
					return nil, fmt.Errorf("not a GTID interval: %q", f)
				}
				// A tag: what follows belongs to uuid:tag.
				key = strings.ToLower(fields[0]) + ":" + strings.ToLower(f)
				continue
			}
			b := a
			if isRange {
				if b, err = strconv.ParseUint(hi, 10, 64); err != nil || b < a {
					return nil, fmt.Errorf("not a GTID interval: %q", f)
				}
			}
			out[key] = append(out[key], [2]uint64{a, b})
		}
	}
	for k, iv := range out {
		out[k] = mergeIntervals(iv)
	}
	return out, nil
}

func mergeIntervals(iv [][2]uint64) [][2]uint64 {
	slices.SortFunc(iv, func(x, y [2]uint64) int {
		switch {
		case x[0] < y[0]:
			return -1
		case x[0] > y[0]:
			return 1
		}
		return 0
	})
	var out [][2]uint64
	for _, v := range iv {
		if n := len(out); n > 0 && v[0] <= out[n-1][1]+1 {
			out[n-1][1] = max(out[n-1][1], v[1])
			continue
		}
		out = append(out, v)
	}
	return out
}

// Count is how many transactions the set holds.
func (g GTIDSet) Count() uint64 {
	var n uint64
	for _, iv := range g {
		for _, v := range iv {
			n += v[1] - v[0] + 1
		}
	}
	return n
}

// Union is every transaction in g or h.
func (g GTIDSet) Union(h GTIDSet) GTIDSet {
	out := GTIDSet{}
	for _, s := range []GTIDSet{g, h} {
		for k, iv := range s {
			out[k] = append(out[k], iv...)
		}
	}
	for k, iv := range out {
		out[k] = mergeIntervals(iv)
	}
	return out
}

// Minus is the transactions in g that h lacks.
func (g GTIDSet) Minus(h GTIDSet) GTIDSet {
	out := GTIDSet{}
	for k, iv := range g {
		for _, v := range iv {
			rest := [][2]uint64{v}
			for _, w := range h[k] {
				var next [][2]uint64
				for _, r := range rest {
					if w[1] < r[0] || w[0] > r[1] {
						next = append(next, r)
						continue
					}
					if w[0] > r[0] {
						next = append(next, [2]uint64{r[0], w[0] - 1})
					}
					if w[1] < r[1] {
						next = append(next, [2]uint64{w[1] + 1, r[1]})
					}
				}
				rest = next
			}
			out[k] = append(out[k], rest...)
		}
		if len(out[k]) == 0 {
			delete(out, k)
		}
	}
	return out
}

// String prints the set as MySQL does, sources in order.
func (g GTIDSet) String() string {
	keys := make([]string, 0, len(g))
	for k := range g {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		var b strings.Builder
		b.WriteString(k)
		for _, v := range g[k] {
			if v[0] == v[1] {
				fmt.Fprintf(&b, ":%d", v[0])
			} else {
				fmt.Fprintf(&b, ":%d-%d", v[0], v[1])
			}
		}
		parts = append(parts, b.String())
	}
	return strings.Join(parts, ",")
}

// MariaPos is a MariaDB GTID position: each domain's sequence number.
type MariaPos map[uint32]uint64

// ParseMariaPos reads a MariaDB position such as 0-1-1052,1-3-17.
func ParseMariaPos(s string) (MariaPos, error) {
	out := MariaPos{}
	for part := range strings.SplitSeq(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		f := strings.Split(part, "-")
		if len(f) != 3 {
			return nil, fmt.Errorf("not a MariaDB GTID: %q", part)
		}
		d, err1 := strconv.ParseUint(f[0], 10, 32)
		_, err2 := strconv.ParseUint(f[1], 10, 32)
		seq, err3 := strconv.ParseUint(f[2], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil {
			return nil, fmt.Errorf("not a MariaDB GTID: %q", part)
		}
		out[uint32(d)] = max(out[uint32(d)], seq)
	}
	return out, nil
}

// Count is the position as one number: the sum of the domains' sequences.
func (p MariaPos) Count() uint64 {
	var n uint64
	for _, s := range p {
		n += s
	}
	return n
}

// Ahead is the domains where p is further than q, as "domain: p's seq
// (q has seq)"; empty when q has all of p.
func (p MariaPos) Ahead(q MariaPos) []string {
	var out []string
	for d, s := range p {
		if s > q[d] {
			out = append(out, fmt.Sprintf("domain %d: %d (the other has %d)", d, s, q[d]))
		}
	}
	slices.Sort(out)
	return out
}
