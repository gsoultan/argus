package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The root half of a cluster step (tunnel/pgcluster.go), and the lease guard.

The lease is kept in <backup dir>/cluster/<port>.json, root-only, so it
outlives the agent: an agent restarted on a primary that has lost everyone
still fences it. While a lease file exists, one guard goroutine watches that
server every guardEvery:

  - lease still running, or Postgres down, or a replica: nothing to do
  - lease run out and a replica still streams from it: nothing either. No
    voter has lost it (a replica that streams sees the primary), so Argus,
    if it is only Argus that is gone, has decided nothing; stopping here
    would turn an outage of the control plane into an outage of the database
  - lease run out and nothing streams, guardMisses times in a row: stop the
    service, and note it fenced in the file

A fenced server is kept down: if something starts Postgres again as a
primary (a reboot, a person), the guard stops it again. The fence ends with
a start step in the same term (no one was promoted, so this server is still
the primary), with a rejoin that turns it into a replica, or with release.
*/

const (
	guardEvery  = 5 * time.Second
	guardMisses = 3
)

// clusterLease is the file.
type clusterLease struct {
	Port       int       `json:"port"`
	Socket     string    `json:"socket"`
	AdminUser  string    `json:"adminUser,omitempty"`
	Term       uint64    `json:"term"`
	Until      time.Time `json:"until"`
	DataDir    string    `json:"dataDir,omitempty"`
	Unit       string    `json:"unit,omitempty"`
	VersionNum int       `json:"versionNum,omitempty"`
	Fenced     bool      `json:"fenced,omitempty"`
	FencedTerm uint64    `json:"fencedTerm,omitempty"`
	FencedAt   time.Time `json:"fencedAt,omitzero"`
	Reason     string    `json:"reason,omitempty"`
}

// clusterLeases keeps the lease files and runs a guard for each.
type clusterLeases struct {
	dir   string
	admin func(context.Context, PGAdminRequest) PGAdminResult
	units *pgUnits
	log   *slog.Logger
	now   func() time.Time
	every time.Duration

	mu      sync.Mutex
	guarded map[int]bool
}

func newClusterLeases(dir string, admin func(context.Context, PGAdminRequest) PGAdminResult, units *pgUnits, log *slog.Logger) *clusterLeases {
	return &clusterLeases{dir: dir, admin: admin, units: units, log: log, now: time.Now, every: guardEvery, guarded: map[int]bool{}}
}

func (l *clusterLeases) path(port int) string {
	return filepath.Join(l.dir, strconv.Itoa(port)+".json")
}

func (l *clusterLeases) read(port int) (clusterLease, bool) {
	b, err := os.ReadFile(l.path(port))
	if err != nil {
		return clusterLease{}, false
	}
	var c clusterLease
	if json.Unmarshal(b, &c) != nil {
		return clusterLease{}, false
	}
	return c, true
}

func (l *clusterLeases) write(c clusterLease) error {
	if err := os.MkdirAll(l.dir, 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	tmp := l.path(c.Port) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, l.path(c.Port))
}

func (l *clusterLeases) remove(port int) error {
	err := os.Remove(l.path(port))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// resume starts a guard for every lease left from before a restart.
func (l *clusterLeases) resume() {
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		var port int
		if _, err := fmt.Sscanf(e.Name(), "%d.json", &port); err == nil && port > 0 {
			l.guard(port)
		}
	}
}

// guard starts the port's guard unless one runs. It ends when the file goes.
func (l *clusterLeases) guard(port int) {
	l.mu.Lock()
	if l.guarded[port] {
		l.mu.Unlock()
		return
	}
	l.guarded[port] = true
	l.mu.Unlock()
	go func() {
		defer func() {
			l.mu.Lock()
			delete(l.guarded, port)
			l.mu.Unlock()
		}()
		misses := 0
		t := time.NewTicker(l.every)
		defer t.Stop()
		for range t.C {
			c, ok := l.read(port)
			if !ok {
				return
			}
			misses = l.check(c, misses)
		}
	}()
}

// check is one look by the guard; it returns the misses so far.
func (l *clusterLeases) check(c clusterLease, misses int) int {
	now := l.now()
	if !c.Fenced && now.Before(c.Until) {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	p := l.probe(ctx, c)
	if !p.Running || p.InRecovery {
		return 0
	}
	if c.Fenced {
		// Started again as a primary while fenced.
		l.log.Warn("cluster: a fenced Postgres is running as a primary again; stopping it", "port", c.Port, "term", c.FencedTerm)
		l.stop(ctx, c, p.Unit)
		return 0
	}
	if p.Streaming > 0 {
		return 0
	}
	misses++
	if misses < guardMisses {
		return misses
	}
	reason := fmt.Sprintf("the lease for term %d ran out at %s and no replica streamed from this server", c.Term, c.Until.UTC().Format(time.RFC3339))
	l.log.Warn("cluster: fencing this primary", "port", c.Port, "reason", reason)
	if err := l.stop(ctx, c, p.Unit); err != nil {
		l.log.Error("cluster: fencing failed", "port", c.Port, "error", err)
		return misses
	}
	c.Fenced, c.FencedTerm, c.FencedAt, c.Reason = true, c.Term, now.UTC(), reason
	if err := l.write(c); err != nil {
		l.log.Error("cluster: recording the fence failed", "port", c.Port, "error", err)
	}
	return 0
}

func (l *clusterLeases) stop(ctx context.Context, c clusterLease, unit string) error {
	if unit == "" {
		unit = c.Unit
	}
	if unit == "" {
		return errors.New("no systemd service to stop Postgres with")
	}
	return l.units.run(ctx, "stop", unit)
}

// probe reads the server, finding its service; a server that does not
// answer is reported from the lease file.
func (l *clusterLeases) probe(ctx context.Context, c clusterLease) tunnel.PGClusterProbe {
	r := l.admin(ctx, PGAdminRequest{Op: "cluster-probe", Database: "postgres", Socket: c.Socket, Port: c.Port, AdminUser: c.AdminUser})
	if !r.OK {
		return tunnel.PGClusterProbe{Error: r.Error, DataDir: c.DataDir, Unit: c.Unit, VersionNum: c.VersionNum}
	}
	var row clusterProbeRow
	if err := json.Unmarshal(r.Data, &row); err != nil {
		return tunnel.PGClusterProbe{Error: "the helper's answer could not be read", DataDir: c.DataDir, Unit: c.Unit}
	}
	p := row.PGClusterProbe
	if row.Checkpointer > 0 && l.units != nil && l.units.unitOf != nil {
		if u, err := l.units.unitOf(row.Checkpointer); err == nil {
			p.Unit = u
		}
	}
	if p.Unit == "" {
		p.Unit = c.Unit
	}
	return p
}

// withLease adds the lease file's view to p.
func withLease(p tunnel.PGClusterProbe, c clusterLease, ok bool) tunnel.PGClusterProbe {
	if !ok {
		return p
	}
	p.LeaseTerm, p.LeaseUntil = c.Term, c.Until
	p.Fenced, p.FencedTerm, p.FencedAt, p.FenceReason = c.Fenced, c.FencedTerm, c.FencedAt, c.Reason
	return p
}

/* ── The job ─────────────────────────────────────────────────────────────── */

func (j *backupJob) leases() *clusterLeases {
	if j.cfg.leases != nil {
		return j.cfg.leases
	}
	return newClusterLeases(filepath.Join(j.cfg.Dir, "cluster"), j.cfg.Admin, j.cfg.Units, j.log)
}

// cluster runs one cluster step on this server.
func (j *backupJob) cluster(ctx context.Context) tunnel.BackupResult {
	g := *j.b.Cluster
	ls := j.leases()
	file, have := ls.read(j.b.Port)
	base := clusterLease{Port: j.b.Port, Socket: j.socket(), AdminUser: j.b.AdminUser}
	if have {
		base = file
		base.Socket, base.AdminUser = j.socket(), j.b.AdminUser
	}
	p := ls.probe(ctx, base)
	answer := func(p tunnel.PGClusterProbe, done string) tunnel.BackupResult {
		c, ok := ls.read(j.b.Port)
		p = withLease(p, c, ok)
		p.Done = done
		return tunnel.BackupResult{OK: true, Cluster: &p}
	}
	switch g.Op {
	case tunnel.ClusterProbe:
		return answer(p, "")

	case tunnel.ClusterLease:
		if !p.Running {
			return j.fail("lease", fmt.Errorf("Postgres does not answer: %s", p.Error))
		}
		if p.InRecovery {
			return j.fail("lease", errors.New("this server is a replica, and a replica holds no lease"))
		}
		if have && g.Term < file.Term {
			return j.fail("lease", fmt.Errorf("this server's lease is for term %d; refusing one for the older term %d", file.Term, g.Term))
		}
		if have && file.Fenced {
			return j.fail("lease", errors.New("this server is fenced; start it in its term, or rejoin it, first"))
		}
		c := base
		c.Term, c.Until = g.Term, g.LeaseUntil
		c.DataDir, c.VersionNum = p.DataDir, p.VersionNum
		if p.Unit != "" {
			c.Unit = p.Unit
		}
		if err := ls.write(c); err != nil {
			return j.fail("lease", err)
		}
		ls.guard(j.b.Port)
		return answer(p, "lease until "+g.LeaseUntil.UTC().Format(time.RFC3339))

	case tunnel.ClusterFence:
		c := base
		if !have {
			c.DataDir, c.Unit, c.VersionNum = p.DataDir, p.Unit, p.VersionNum
		}
		if p.Running {
			if p.InRecovery && !c.Fenced {
				return j.fail("fence", errors.New("this server is a replica; there is nothing to fence"))
			}
			if err := ls.stop(ctx, c, p.Unit); err != nil {
				return j.fail("fence", err)
			}
		}
		if !c.Fenced || c.FencedTerm < g.Term {
			c.Fenced, c.FencedTerm, c.FencedAt = true, g.Term, time.Now().UTC()
			c.Reason = fmt.Sprintf("fenced by Argus before a promotion in term %d", g.Term+1)
		}
		if c.Term < g.Term {
			c.Term = g.Term
		}
		if err := ls.write(c); err != nil {
			return j.fail("fence", err)
		}
		ls.guard(j.b.Port)
		after := ls.probe(ctx, c)
		if after.Running && !after.InRecovery {
			return j.fail("fence", errors.New("Postgres is still running as a primary after the stop"))
		}
		return answer(after, "stopped")

	case tunnel.ClusterPromote:
		r := j.cfg.Admin(ctx, PGAdminRequest{Op: "cluster-promote", Database: "postgres", Socket: j.socket(),
			Port: j.b.Port, AdminUser: j.b.AdminUser})
		if !r.OK {
			return j.fail("promote", errors.New(r.Error))
		}
		var out tunnel.PGClusterProbe
		_ = json.Unmarshal(r.Data, &out)
		out.Unit = p.Unit
		return answer(out, out.Done)

	case tunnel.ClusterFollow, tunnel.ClusterSlot:
		op := "cluster-follow"
		if g.Op == tunnel.ClusterSlot {
			op = "cluster-slot"
		}
		r := j.cfg.Admin(ctx, PGAdminRequest{Op: op, Database: "postgres", Socket: j.socket(),
			Port: j.b.Port, AdminUser: j.b.AdminUser, Cluster: &g})
		if !r.OK {
			return j.fail(g.Op, errors.New(r.Error))
		}
		var out tunnel.PGClusterProbe
		_ = json.Unmarshal(r.Data, &out)
		out.Unit = p.Unit
		return answer(out, out.Done)

	case tunnel.ClusterStart:
		if !have || !file.Fenced {
			if p.Running {
				return answer(p, "already running")
			}
			return j.fail("start", errors.New("Argus did not fence this server, so it does not start it"))
		}
		if g.Term != file.FencedTerm {
			return j.fail("start", fmt.Errorf("this server was fenced in term %d and the cluster is in term %d: a replica was promoted since, so it must rejoin as a replica", file.FencedTerm, g.Term))
		}
		c := file
		c.Fenced, c.Reason = false, ""
		// The guard must not stop it again while it comes up: the control
		// plane sends a fresh lease right after.
		c.Until = time.Now().Add(time.Minute)
		if err := ls.write(c); err != nil {
			return j.fail("start", err)
		}
		if c.Unit == "" {
			return j.fail("start", errors.New("no systemd service to start Postgres with"))
		}
		if err := j.cfg.Units.run(ctx, "start", c.Unit); err != nil {
			c.Fenced = true
			_ = ls.write(c)
			return j.fail("start", err)
		}
		return answer(ls.probe(ctx, c), "started")

	case tunnel.ClusterRelease:
		if err := ls.remove(j.b.Port); err != nil {
			return j.fail("release", err)
		}
		done := "released"
		if have && file.Fenced && !p.Running {
			done = "released; Postgres stays stopped, as it was fenced"
		}
		return answer(p, done)
	}
	return j.fail("cluster", fmt.Errorf("unknown step %q", g.Op))
}
