//go:build linux

package agent

import (
	"context"
	"time"
)

// platformSample reads each service's stats socket, the same one the
// Pooling panel and the Database proxy tab read.
func (s *PoolerSampler) platformSample(now time.Time) []PoolerUsage {
	h := dbproxyHost{Root: s.root, Runtime: s.runtime}
	if h.Root == "" {
		h.Root = "/"
	}
	if h.Runtime == "" {
		h.Runtime = "/run"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out []PoolerUsage
	seen := map[int]bool{}
	for _, c := range h.configs() {
		if len(out) == maxPoolers {
			break
		}
		u := PoolerUsage{Port: c.Port, Kind: PoolerPool, Database: c.Database, MaxConns: c.MaxConns}
		if st, err := readDBProxyStats(ctx, h.statsPath(c.Port)); err == nil {
			u.Running, u.Clients, u.Waiting = true, st.Clients, st.Waiting
			u.Servers, u.InUse = st.Total, st.InUse
			if st.MaxConns > 0 {
				u.MaxConns = st.MaxConns
			}
			s.rates(&u, poolerSelf(&u, st.Process, poolerReading{at: now, started: st.StartedAt,
				tx: st.Transactions, q: st.Queries, hasCounts: st.Process != nil,
				acquires: st.Acquires, waitedMS: st.WaitedMS}))
		}
		seen[c.Port] = true
		out = append(out, u)
	}
	for _, c := range h.hubs() {
		if len(out) == maxPoolers {
			break
		}
		u := PoolerUsage{Port: c.Port, Kind: PoolerProxy}
		for _, r := range c.Routes {
			u.MaxConns += r.MaxConns
			if r.ReadName != "" {
				u.MaxConns += r.ReadMaxConns
			}
		}
		if st, err := readHubStats(ctx, h.statsPath(c.Port)); err == nil && len(c.Routes) > 0 {
			u.Running, u.Clients = true, st.Clients
			var acquires, waited int64
			for _, r := range st.Routes {
				u.Servers, u.InUse, u.Waiting = u.Servers+r.Total, u.InUse+r.InUse, u.Waiting+r.Waiting
				acquires, waited = acquires+r.Acquires, waited+r.WaitedMS
			}
			s.rates(&u, poolerSelf(&u, st.Process, poolerReading{at: now, started: st.StartedAt,
				tx: st.Transactions, q: st.Queries, hasCounts: st.Process != nil,
				acquires: acquires, waitedMS: waited}))
		}
		seen[c.Port] = true
		out = append(out, u)
	}
	s.forget(seen)
	return out
}

// poolerSelf copies what the service says it uses into u, and its
// processor time into the reading.
func poolerSelf(u *PoolerUsage, p *dbproxySelf, r poolerReading) poolerReading {
	if p == nil {
		return r
	}
	u.Memory, u.FDLimit, u.Threads = p.RSS, p.FDLimit, p.Threads
	if p.FDs >= 0 {
		fds := p.FDs
		u.FDs = &fds
	}
	r.cpu, r.cpus, r.hasCPU = p.CPUSeconds, p.CPUs, true
	return r
}
