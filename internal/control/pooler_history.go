package control

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/gsoultan/caduceus"
)

/*
How each argus-dbproxy service on a server has done over time: what the
pooler itself uses (processor, memory, descriptors) beside what it carries
(applications, server connections, transactions and queries a second, the
wait for a connection). Someone moving from PgBouncer reads these side by
side with what PgBouncer's SHOW STATS used to tell them.

The agent reads each service once a minute with the server's usage
(agent/pooler.go) and the report rides the same heartbeat, so it is folded
into a 5-minute bucket per server and port in the transaction that stores
the usage, like usage_history, and kept as long: 30 days. A pool on a
database's own server and a proxy in front of other servers are both a
port on a server here; the console asks for the one it shows.

	GET /api/v1/assets/{id}/poolers/{port}?range=6h|24h|7d|30d

Fleet roles only, as the server's own Metrics tab: these are a server's
figures, whichever page shows them. A bucket with no report is absent,
never zero.
*/

// maxHostPoolers bounds the services kept from one report, as the agent
// bounds what it sends.
const maxHostPoolers = 32

// Bounds on a pooler's figures: anything past them was not measured.
const (
	maxPoolerConns = 1 << 20
	maxPoolerRate  = 1e8
	maxPoolerWait  = 3.6e6 // an hour, in milliseconds
	maxPoolerMem   = 1 << 50
)

// HostPooler mirrors agent.PoolerUsage: one argus-dbproxy service.
type HostPooler struct {
	Port     int      `json:"port"`
	Kind     string   `json:"kind"`
	Database string   `json:"database,omitempty"`
	Running  bool     `json:"running"`
	Clients  int      `json:"clients"`
	Servers  int      `json:"servers"`
	InUse    int      `json:"in_use"`
	Waiting  int      `json:"waiting"`
	MaxConns int      `json:"max_conns"`
	CPU      *float64 `json:"cpu,omitempty"`
	Memory   uint64   `json:"memory,omitempty"`
	FDs      *int     `json:"fds,omitempty"`
	FDLimit  uint64   `json:"fd_limit,omitempty"`
	Threads  int      `json:"threads,omitempty"`
	TPS      *float64 `json:"tps,omitempty"`
	QPS      *float64 `json:"qps,omitempty"`
	WaitMS   *float64 `json:"wait_ms,omitempty"`
}

// boundedPoolers keeps at most maxHostPoolers services on a real port, of a
// kind the console knows, one per port, and drops any figure that cannot be
// true rather than the report it came in.
func boundedPoolers(in []HostPooler) []HostPooler {
	if in == nil {
		return nil
	}
	out := make([]HostPooler, 0, min(len(in), maxHostPoolers))
	seen := map[int]bool{}
	for _, p := range in {
		if len(out) == maxHostPoolers {
			break
		}
		if p.Port < 1 || p.Port > 65535 || seen[p.Port] || (p.Kind != "pool" && p.Kind != "proxy") {
			continue
		}
		seen[p.Port] = true
		p.Database = clipText(p.Database, 63)
		if p.Kind == "proxy" {
			p.Database = ""
		}
		for _, n := range []*int{&p.Clients, &p.Servers, &p.InUse, &p.Waiting, &p.MaxConns, &p.Threads} {
			*n = min(max(*n, 0), maxPoolerConns)
		}
		p.CPU = boundedFigure(p.CPU, 100)
		p.TPS, p.QPS = boundedFigure(p.TPS, maxPoolerRate), boundedFigure(p.QPS, maxPoolerRate)
		p.WaitMS = boundedFigure(p.WaitMS, maxPoolerWait)
		if p.Memory > maxPoolerMem {
			p.Memory = 0
		}
		if p.FDs != nil && (*p.FDs < 0 || *p.FDs > maxPoolerConns) {
			p.FDs = nil
		}
		p.FDLimit = min(p.FDLimit, maxPoolerConns)
		if !p.Running {
			p = HostPooler{Port: p.Port, Kind: p.Kind, Database: p.Database, MaxConns: p.MaxConns}
		}
		out = append(out, p)
	}
	return out
}

// boundedFigure is v when it is a number from 0 to limit, else nil.
func boundedFigure(v *float64, limit float64) *float64 {
	if v == nil || math.IsNaN(*v) || *v < 0 || *v > limit {
		return nil
	}
	return v
}

// recordPoolerHistory folds one report's services into their buckets.
func recordPoolerHistory(ctx context.Context, db execer, hostname string, at time.Time, poolers []HostPooler) error {
	bucket := at.UTC().Truncate(historyBucket)
	for _, p := range poolers {
		var (
			running, cpuN, rateN, waitN int
			cpuSum, tps, qps, wait      float64
			cpuMax, waitMax             *float64
			tpsMax, qpsMax              *float64
			mem                         *int64
			fds, fdLimit                *int
			clients, servers            *int
			inUse, waiting              *int
		)
		if p.Running {
			running = 1
			clients, servers, inUse, waiting = &p.Clients, &p.Servers, &p.InUse, &p.Waiting
			if p.CPU != nil {
				cpuSum, cpuN, cpuMax = *p.CPU, 1, p.CPU
			}
			if p.TPS != nil && p.QPS != nil {
				tps, qps, rateN, tpsMax, qpsMax = *p.TPS, *p.QPS, 1, p.TPS, p.QPS
			}
			if p.WaitMS != nil {
				wait, waitN, waitMax = *p.WaitMS, 1, p.WaitMS
			}
			if p.Memory > 0 {
				m := int64(p.Memory)
				mem = &m
			}
			fds = p.FDs
			if p.FDLimit > 0 {
				l := int(p.FDLimit)
				fdLimit = &l
			}
		}
		if _, err := db.Exec(ctx, `
			INSERT INTO pooler_history AS h (hostname, port, bucket, kind, database, samples, running_n,
			                                 cpu_sum, cpu_n, cpu_max, mem_max, fds_max, fd_limit,
			                                 clients_max, servers_max, in_use_max, waiting_max, max_conns,
			                                 tps_sum, qps_sum, rate_n, tps_max, qps_max, wait_sum, wait_n, wait_max)
			VALUES ($1, $2, $3, $4, $5, 1, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17,
			        $18, $19, $20, $21, $22, $23, $24, $25)
			ON CONFLICT (hostname, port, bucket) DO UPDATE SET
				kind        = EXCLUDED.kind,
				database    = EXCLUDED.database,
				samples     = h.samples + 1,
				running_n   = h.running_n + EXCLUDED.running_n,
				cpu_sum     = h.cpu_sum + EXCLUDED.cpu_sum,
				cpu_n       = h.cpu_n + EXCLUDED.cpu_n,
				cpu_max     = GREATEST(h.cpu_max, EXCLUDED.cpu_max),
				mem_max     = GREATEST(h.mem_max, EXCLUDED.mem_max),
				fds_max     = GREATEST(h.fds_max, EXCLUDED.fds_max),
				fd_limit    = COALESCE(EXCLUDED.fd_limit, h.fd_limit),
				clients_max = GREATEST(h.clients_max, EXCLUDED.clients_max),
				servers_max = GREATEST(h.servers_max, EXCLUDED.servers_max),
				in_use_max  = GREATEST(h.in_use_max, EXCLUDED.in_use_max),
				waiting_max = GREATEST(h.waiting_max, EXCLUDED.waiting_max),
				max_conns   = EXCLUDED.max_conns,
				tps_sum     = h.tps_sum + EXCLUDED.tps_sum,
				qps_sum     = h.qps_sum + EXCLUDED.qps_sum,
				rate_n      = h.rate_n + EXCLUDED.rate_n,
				tps_max     = GREATEST(h.tps_max, EXCLUDED.tps_max),
				qps_max     = GREATEST(h.qps_max, EXCLUDED.qps_max),
				wait_sum    = h.wait_sum + EXCLUDED.wait_sum,
				wait_n      = h.wait_n + EXCLUDED.wait_n,
				wait_max    = GREATEST(h.wait_max, EXCLUDED.wait_max)`,
			hostname, p.Port, bucket, p.Kind, p.Database, running,
			cpuSum, cpuN, cpuMax, mem, fds, fdLimit,
			clients, servers, inUse, waiting, p.MaxConns,
			tps, qps, rateN, tpsMax, qpsMax, wait, waitN, waitMax); err != nil {
			return err
		}
	}
	return nil
}

// prunePoolerHistory drops buckets older than 30 days.
func (s *Store) prunePoolerHistory(ctx context.Context, now time.Time) error {
	_, err := s.db(ctx).Exec(ctx, `DELETE FROM pooler_history WHERE bucket < $1`, now.Add(-historyRetention))
	return err
}

// PoolerPoint is one step of a pooler's history. Nil means not reported in
// it; peaks are the most at once, rates and the wait are averages over the
// step with the busiest report beside them.
type PoolerPoint struct {
	At       time.Time `json:"at"`
	Samples  int       `json:"samples"`
	Running  int       `json:"running"`
	CPU      *float64  `json:"cpu"`
	CPUMax   *float64  `json:"cpuMax"`
	Memory   *float64  `json:"memory"`
	FDs      *float64  `json:"fds"`
	FDLimit  *float64  `json:"fdLimit"`
	Clients  *float64  `json:"clients"`
	Servers  *float64  `json:"servers"`
	InUse    *float64  `json:"inUse"`
	Waiting  *float64  `json:"waiting"`
	MaxConns *float64  `json:"maxConns"`
	TPS      *float64  `json:"tps"`
	TPSMax   *float64  `json:"tpsMax"`
	QPS      *float64  `json:"qps"`
	QPSMax   *float64  `json:"qpsMax"`
	WaitMS   *float64  `json:"waitMs"`
	WaitMax  *float64  `json:"waitMax"`
}

// PoolerMetrics is one pooler's history, and its last report.
type PoolerMetrics struct {
	Range       string    `json:"range"`
	StepSeconds int       `json:"stepSeconds"`
	From        time.Time `json:"from"`
	To          time.Time `json:"to"`
	// Reported is false when no agent reports for the asset.
	Reported bool `json:"reported"`
	// Latest is the service in the agent's last usage report, and LatestAt
	// when that was; nil when that report did not name the port, or the
	// agent is too old to report poolers.
	Latest   *HostPooler   `json:"latest"`
	LatestAt *time.Time    `json:"latestAt"`
	Points   []PoolerPoint `json:"points"`
}

// errPoolerRange is a range a pooler's history does not cover: it is kept
// 30 days, with no hourly roll-up.
var errPoolerRange = errors.New("range must be 6h, 24h, 7d or 30d")

// PoolerMetricsFor reads one port's history on an asset over a range
// ending now.
func (s *Store) PoolerMetricsFor(ctx context.Context, id string, port int, rng string, now time.Time) (PoolerMetrics, error) {
	r, ok := metricsRanges[rng]
	if !ok || r.hourly {
		return PoolerMetrics{}, errPoolerRange
	}
	to := now.UTC()
	from := to.Add(-r.span).Truncate(r.step)
	out := PoolerMetrics{Range: rng, StepSeconds: int(r.step / time.Second), From: from, To: to, Points: []PoolerPoint{}}

	var host *string
	var usage []byte
	var usageAt *time.Time
	err := s.db(ctx).QueryRow(ctx, `
		SELECT ag.hostname, ag.usage, ag.usage_at
		  FROM assets a
		  LEFT JOIN LATERAL (
		       SELECT hostname, usage, usage_at FROM agents g
		        WHERE g.hostname = a.hostname OR g.hostname = a.agent_hostname
		           OR g.hostname = split_part(a.hostname, '.', 1)
		        ORDER BY g.last_seen_at DESC NULLS LAST
		        LIMIT 1) ag ON TRUE
		 WHERE a.id::text = $1 AND a.archived_at IS NULL`, id).Scan(&host, &usage, &usageAt)
	if errors.Is(err, caduceus.ErrNoRows) {
		return out, ErrAssetNotFound
	}
	if err != nil {
		return out, err
	}
	if host == nil {
		return out, nil
	}
	out.Reported = true
	out.Latest, out.LatestAt = latestPooler(usage, usageAt, port)

	rows, err := s.db(ctx).Query(ctx, `
		SELECT bucket, samples, running_n, cpu_sum, cpu_n, cpu_max, mem_max, fds_max, fd_limit,
		       clients_max, servers_max, in_use_max, waiting_max, max_conns,
		       tps_sum, qps_sum, rate_n, tps_max, qps_max, wait_sum, wait_n, wait_max
		  FROM pooler_history
		 WHERE hostname = $1 AND port = $2 AND bucket >= $3 AND bucket <= $4
		 ORDER BY bucket`, *host, port, from, to)
	if err != nil {
		return out, err
	}
	defer rows.Close()

	type acc struct {
		p                      PoolerPoint
		cpuSum, tps, qps, wait float64
		cpuN, rateN, waitN     int
	}
	var cur *acc
	flush := func() {
		if cur == nil {
			return
		}
		if cur.cpuN > 0 {
			v := round1(cur.cpuSum / float64(cur.cpuN))
			cur.p.CPU = &v
		}
		if cur.rateN > 0 {
			tps, qps := round1(cur.tps/float64(cur.rateN)), round1(cur.qps/float64(cur.rateN))
			cur.p.TPS, cur.p.QPS = &tps, &qps
		}
		if cur.waitN > 0 {
			v := math.Round(cur.wait/float64(cur.waitN)*100) / 100
			cur.p.WaitMS = &v
		}
		out.Points = append(out.Points, cur.p)
		cur = nil
	}
	for rows.Next() {
		var (
			bucket                                time.Time
			samples, running, cpuN, rateN, waitN  int
			cpuSum, tpsSum, qpsSum, waitSum       float64
			cpuMax, waitMax                       *float32
			mem                                   *int64
			fds, fdLimit, clients, servers, inUse *int32
			waiting, maxConns                     *int32
			tpsMax, qpsMax                        *float64
		)
		if err := rows.Scan(&bucket, &samples, &running, &cpuSum, &cpuN, &cpuMax, &mem, &fds, &fdLimit,
			&clients, &servers, &inUse, &waiting, &maxConns,
			&tpsSum, &qpsSum, &rateN, &tpsMax, &qpsMax, &waitSum, &waitN, &waitMax); err != nil {
			return out, err
		}
		step := bucket.UTC().Truncate(r.step)
		if cur == nil || !cur.p.At.Equal(step) {
			flush()
			cur = &acc{p: PoolerPoint{At: step}}
		}
		cur.p.Samples += samples
		cur.p.Running += running
		cur.cpuSum, cur.cpuN = cur.cpuSum+cpuSum, cur.cpuN+cpuN
		cur.tps, cur.qps, cur.rateN = cur.tps+tpsSum, cur.qps+qpsSum, cur.rateN+rateN
		cur.wait, cur.waitN = cur.wait+waitSum, cur.waitN+waitN
		cur.p.CPUMax = peak(cur.p.CPUMax, f32(cpuMax), round1)
		cur.p.WaitMax = peak(cur.p.WaitMax, f32(waitMax), func(v float64) float64 { return math.Round(v*100) / 100 })
		cur.p.TPSMax = peak(cur.p.TPSMax, tpsMax, round1)
		cur.p.QPSMax = peak(cur.p.QPSMax, qpsMax, round1)
		if mem != nil {
			v := float64(*mem)
			cur.p.Memory = peak(cur.p.Memory, &v, math.Round)
		}
		for _, f := range []struct {
			to   **float64
			from *int32
		}{{&cur.p.FDs, fds}, {&cur.p.Clients, clients}, {&cur.p.Servers, servers}, {&cur.p.InUse, inUse}, {&cur.p.Waiting, waiting}} {
			*f.to = peak(*f.to, i32(f.from), math.Round)
		}
		// Limits are as last reported in the step, not the largest.
		if fdLimit != nil {
			cur.p.FDLimit = i32(fdLimit)
		}
		if maxConns != nil {
			cur.p.MaxConns = i32(maxConns)
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	flush()
	return out, nil
}

// latestPooler finds port in a stored usage report.
func latestPooler(usage []byte, at *time.Time, port int) (*HostPooler, *time.Time) {
	if len(usage) == 0 {
		return nil, nil
	}
	var u struct {
		Poolers []HostPooler `json:"poolers"`
	}
	if json.Unmarshal(usage, &u) != nil {
		return nil, nil
	}
	i := slices.IndexFunc(u.Poolers, func(p HostPooler) bool { return p.Port == port })
	if i < 0 {
		return nil, nil
	}
	return &u.Poolers[i], at
}

// peak is the larger of a and b, b rounded by round; nil where neither is.
func peak(a, b *float64, round func(float64) float64) *float64 {
	if b == nil {
		return a
	}
	v := round(*b)
	if a == nil || v > *a {
		return &v
	}
	return a
}

func f32(v *float32) *float64 {
	if v == nil {
		return nil
	}
	f := float64(*v)
	return &f
}

func i32(v *int32) *float64 {
	if v == nil {
		return nil
	}
	f := float64(*v)
	return &f
}

// getPoolerMetrics serves a pooler's charts. Fleet roles only, like the
// server's own Metrics tab.
func (a *API) getPoolerMetrics(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !seesWholeFleet(sess.Role) {
		writeErr(w, http.StatusForbidden, "seeing a pooler's metrics requires the admin, owner or auditor role")
		return
	}
	port, err := strconv.Atoi(r.PathValue("port"))
	if err != nil || port < 1 || port > 65535 {
		writeErr(w, http.StatusBadRequest, "port must be a number from 1 to 65535")
		return
	}
	rng := r.URL.Query().Get("range")
	if rng == "" {
		rng = "24h"
	}
	out, err := a.store.PoolerMetricsFor(r.Context(), r.PathValue("id"), port, rng, time.Now())
	if errors.Is(err, errPoolerRange) {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		a.failAsset(w, "pooler metrics", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
