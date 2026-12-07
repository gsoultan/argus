//go:build linux

package agent

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// statsAnswering serves path with one JSON line per connection, whatever
// line holds at the time.
func statsAnswering(t *testing.T, path string, line *atomic.Value) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = json.NewEncoder(c).Encode(line.Load())
			c.Close()
		}
	}()
}

func writePoolerConfig(t *testing.T, h dbproxyHost, port int, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	if err := os.MkdirAll(h.dir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.path(port, ".json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// Moving from PgBouncer, the question is what the pooler costs and what it
// carries. Its services count totals since they started, so the agent has to
// make rates of them, and must not make one across a restart, which would be
// a large negative, or from a service too old to count, which would be zero
// traffic on a busy pool.
func TestPoolerSamplerRatesBothKinds(t *testing.T) {
	s := &PoolerSampler{root: t.TempDir(), runtime: t.TempDir()}
	h := dbproxyHost{Root: s.root, Runtime: s.runtime}
	writePoolerConfig(t, h, 6432, dbproxyConfig{Database: "shop", Role: "app", Port: 6432, Listen: ":6432", MaxConns: 20, MaxClients: 500})
	writePoolerConfig(t, h, 6500, hubConfig{Kind: dbproxyHubKind, Port: 6500, Listen: ":6500",
		Routes: []hubRoute{{Name: "a", MaxConns: 10}, {Name: "b", MaxConns: 5, ReadName: "b_read", ReadMaxConns: 4}}})

	var pool, hub atomic.Value
	statsAnswering(t, h.statsPath(6432), &pool)
	statsAnswering(t, h.statsPath(6500), &hub)
	poolLine := func(started string, cpu float64, tx, q, acq, waited int64) dbproxyStats {
		return dbproxyStats{Clients: 40, Waiting: 1, Total: 12, InUse: 7, MaxConns: 20, StartedAt: started,
			Acquires: acq, WaitedMS: waited, Transactions: tx, Queries: q,
			Process: &dbproxySelf{CPUSeconds: cpu, CPUs: 4, RSS: 30 << 20, FDs: 60, FDLimit: 776, Threads: 9}}
	}
	hubLine := func(tx, q int64) hubStats {
		st := hubStats{Clients: 8, StartedAt: "2026-12-07T00:00:00Z", Transactions: tx, Queries: q,
			Process: &dbproxySelf{CPUSeconds: 1, CPUs: 4, RSS: 20 << 20, FDs: 20, FDLimit: 1024}}
		st.Routes = []hubPoolStat{{Database: "a"}, {Database: "b"}}
		st.Routes[0].Total, st.Routes[0].InUse = 3, 2
		st.Routes[1].Total, st.Routes[1].Waiting = 2, 1
		return st
	}
	t0 := time.Date(2026, 12, 7, 6, 0, 0, 0, time.UTC)

	pool.Store(poolLine("2026-12-07T00:00:00Z", 100, 1000, 5000, 900, 100))
	hub.Store(hubLine(10, 20))
	first := s.platformSample(t0)
	if len(first) != 2 || !first[0].Running || first[0].Kind != PoolerPool || first[1].Kind != PoolerProxy {
		t.Fatalf("first = %+v", first)
	}
	if first[0].TPS != nil || first[0].CPU != nil {
		t.Errorf("a first reading has nothing to compare with, but gave %+v", first[0])
	}
	if first[1].MaxConns != 19 || first[1].Servers != 5 || first[1].InUse != 2 || first[1].Waiting != 1 {
		t.Errorf("the proxy's routes add up to %+v", first[1])
	}

	// A minute on: 6 processor seconds over 4 processors is 2.5%.
	pool.Store(poolLine("2026-12-07T00:00:00Z", 106, 7000, 17000, 6900, 1300))
	hub.Store(hubLine(70, 140))
	second := s.platformSample(t0.Add(time.Minute))
	p := second[0]
	if p.TPS == nil || *p.TPS != 100 || p.QPS == nil || *p.QPS != 200 {
		t.Errorf("tps %v qps %v, want 100 and 200", p.TPS, p.QPS)
	}
	if p.CPU == nil || *p.CPU != 2.5 {
		t.Errorf("cpu %v, want 2.5", p.CPU)
	}
	if p.WaitMS == nil || *p.WaitMS != 0.2 {
		t.Errorf("wait %v, want 0.2 ms (1200 ms over 6000 transactions)", p.WaitMS)
	}
	if p.Memory != 30<<20 || p.FDs == nil || *p.FDs != 60 || p.FDLimit != 776 || p.Clients != 40 {
		t.Errorf("usage %+v", p)
	}
	if h := second[1]; h.TPS == nil || *h.TPS != 1 || h.QPS == nil || *h.QPS != 2 {
		t.Errorf("proxy tps %v qps %v, want 1 and 2", h.TPS, h.QPS)
	}

	// Restarted: lower totals belong to a new run, not a negative rate.
	pool.Store(poolLine("2026-12-07T06:01:30Z", 1, 10, 20, 10, 0))
	if third := s.platformSample(t0.Add(2 * time.Minute))[0]; third.TPS != nil || third.CPU != nil || third.WaitMS != nil {
		t.Errorf("a restarted pool gave rates %+v", third)
	}

	// A pool still running an older agent's binary counts nothing.
	old := poolLine("2026-12-07T06:01:30Z", 0, 0, 0, 20, 0)
	old.Process = nil
	pool.Store(old)
	if fourth := s.platformSample(t0.Add(3 * time.Minute))[0]; fourth.TPS != nil || fourth.CPU != nil || fourth.FDs != nil {
		t.Errorf("an older pool gave %+v", fourth)
	}

	// Stopped: reported, but with nothing measured.
	os.Remove(h.statsPath(6432))
	if fifth := s.platformSample(t0.Add(4 * time.Minute))[0]; fifth.Running || fifth.TPS != nil {
		t.Errorf("a stopped pool gave %+v", fifth)
	}
}

func TestReadDBProxySelf(t *testing.T) {
	s := readDBProxySelf("/proc")
	if s.RSS == 0 || s.FDs < 1 || s.FDLimit == 0 || s.Threads < 1 || s.CPUs < 1 || s.Goroutines < 1 {
		t.Errorf("own usage %+v", s)
	}
	if missing := readDBProxySelf(t.TempDir()); missing.FDs != -1 || missing.RSS != 0 {
		t.Errorf("an unreadable /proc gave %+v, want FDs -1 and no memory", missing)
	}
}
