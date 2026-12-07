package agent

import (
	"math"
	"time"
)

/*
How the argus-dbproxy services on this server are doing, for the heartbeat:
both kinds, a database's own pool (Databases > Pooling) and a proxy in front
of other servers (the server's Database proxy tab). Read once a minute with
the server's usage, from each service's stats socket; the control plane
keeps it as history beside the server's own (pooler_history).

The services count totals since they started: processor seconds,
transactions, queries, time spent waiting for a connection. A rate is the
difference between two readings of the same run, so the first reading
after the agent or the service starts has none, and a service that
restarted between readings starts again rather than reporting a negative.
*/

// maxPoolers bounds the services reported. Each one is a port.
const maxPoolers = 32

// Pooler kinds.
const (
	PoolerPool  = "pool"
	PoolerProxy = "proxy"
)

// PoolerUsage is one argus-dbproxy service.
type PoolerUsage struct {
	Port int    `json:"port"`
	Kind string `json:"kind"`
	// Database is a pool's database; empty for a proxy, which has several.
	Database string `json:"database,omitempty"`
	// Running is whether it answered. Nothing below is set when it did not.
	Running bool `json:"running"`
	// Clients is application connections; Servers the PostgreSQL
	// connections it holds, InUse those serving a transaction now, Waiting
	// the clients queued for one and MaxConns how many it may open.
	Clients  int `json:"clients"`
	Servers  int `json:"servers"`
	InUse    int `json:"in_use"`
	Waiting  int `json:"waiting"`
	MaxConns int `json:"max_conns"`
	// CPU is its share of the server's processor since the previous
	// reading, 0 to 100. Memory is resident bytes. FDs is descriptors open
	// and FDLimit the most it may have. Nil or 0 where a service from an
	// older agent does not say.
	CPU     *float64 `json:"cpu,omitempty"`
	Memory  uint64   `json:"memory,omitempty"`
	FDs     *int     `json:"fds,omitempty"`
	FDLimit uint64   `json:"fd_limit,omitempty"`
	Threads int      `json:"threads,omitempty"`
	// TPS and QPS are transactions and queries a second since the previous
	// reading. WaitMS is how long a transaction waited for a server
	// connection on average over the same time; nil when none started.
	TPS    *float64 `json:"tps,omitempty"`
	QPS    *float64 `json:"qps,omitempty"`
	WaitMS *float64 `json:"wait_ms,omitempty"`
}

// PoolerSampler reads the services for the heartbeat. The zero value reads
// the server's own; it is not safe for use by two goroutines at once.
type PoolerSampler struct {
	// root and runtime move where the services are found, for tests.
	root, runtime string
	prev          map[int]poolerReading
}

// poolerReading is one service's totals at one moment.
type poolerReading struct {
	at        time.Time
	started   string
	cpu       float64
	cpus      int
	hasCPU    bool
	tx, q     int64
	hasCounts bool
	acquires  int64
	waitedMS  int64
}

// Sample reads every service now. Nil where none is installed, or where
// this platform runs none; a fault reading one is never worth the
// heartbeat, so a panic gives nil too.
func (s *PoolerSampler) Sample() (out []PoolerUsage) {
	defer func() {
		if recover() != nil {
			out = nil
		}
	}()
	return s.platformSample(time.Now())
}

// rates fills u's rates from the previous reading of the same run.
func (s *PoolerSampler) rates(u *PoolerUsage, now poolerReading) {
	if s.prev == nil {
		s.prev = make(map[int]poolerReading)
	}
	prev, ok := s.prev[u.Port]
	s.prev[u.Port] = now
	secs := now.at.Sub(prev.at).Seconds()
	if !ok || prev.started != now.started || now.started == "" || secs < 1 {
		return
	}
	if prev.hasCPU && now.hasCPU && now.cpu >= prev.cpu && now.cpus > 0 {
		v := math.Min(100, round1((now.cpu-prev.cpu)/secs/float64(now.cpus)*100))
		u.CPU = &v
	}
	if prev.hasCounts && now.hasCounts && now.tx >= prev.tx && now.q >= prev.q {
		tps, qps := round1(float64(now.tx-prev.tx)/secs), round1(float64(now.q-prev.q)/secs)
		u.TPS, u.QPS = &tps, &qps
	}
	if da := now.acquires - prev.acquires; da > 0 && now.waitedMS >= prev.waitedMS {
		v := round1(float64(now.waitedMS-prev.waitedMS) / float64(da))
		u.WaitMS = &v
	}
}

// forget drops the readings of services no longer there.
func (s *PoolerSampler) forget(seen map[int]bool) {
	for port := range s.prev {
		if !seen[port] {
			delete(s.prev, port)
		}
	}
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }
