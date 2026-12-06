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
	// Engine is tunnel.EngineMySQL for MySQL and MariaDB, EngineMSSQL for
	// SQL Server; empty is Postgres.
	Engine string `json:"engine,omitempty"`
	// Host and ConfigPath reach a MySQL or SQL Server server, as its
	// database entry does; Database is the cluster's database on SQL
	// Server, whose availability group the steps act on.
	Host     string `json:"host,omitempty"`
	Database string `json:"database,omitempty"`
	// Began is where a SQL Server primary's log went its own way when
	// Argus promoted it: what a former primary must not have committed past.
	Began      string    `json:"began,omitempty"`
	ConfigPath string    `json:"configPath,omitempty"`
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
		l.log.Warn("cluster: a fenced server is running as a primary again; fencing it again", "port", c.Port, "term", c.FencedTerm)
		_, _ = l.fence(ctx, c, p.Unit)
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
	if _, err := l.fence(ctx, c, p.Unit); err != nil {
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

// fence stops the primary taking writes. Postgres is stopped. MySQL is
// made read only, for good, then stopped. SQL Server's availability group
// is demoted to a secondary here, which holds across a restart, and the
// service stopped only if that fails. It answers what it did.
func (l *clusterLeases) fence(ctx context.Context, c clusterLease, unit string) (string, error) {
	switch c.Engine {
	case tunnel.EngineMySQL:
		// Writes off first, and kept off if anything starts it again.
		if a, err := myClusterAdmin(ctx, c); err == nil {
			_ = myReadOnly(ctx, a, a.db, true)
			a.close()
		}
	case tunnel.EngineMSSQL:
		a, err := msClusterAdmin(ctx, c)
		if err == nil {
			done, err := msDemote(ctx, a, c.Database)
			a.close()
			if err == nil {
				return done, nil
			}
			l.log.Warn("cluster: demoting failed; stopping SQL Server instead", "port", c.Port, "error", err)
		}
	}
	if err := l.stop(ctx, c, unit); err != nil {
		return "", err
	}
	return "stopped", nil
}

// probe reads the server, finding its service; a server that does not
// answer is reported from the lease file.
func (l *clusterLeases) probe(ctx context.Context, c clusterLease) tunnel.PGClusterProbe {
	switch c.Engine {
	case tunnel.EngineMySQL:
		return l.myProbe(ctx, c)
	case tunnel.EngineMSSQL:
		return l.msProbe(ctx, c)
	}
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

// myProbe is probe for MySQL and MariaDB.
func (l *clusterLeases) myProbe(ctx context.Context, c clusterLease) tunnel.PGClusterProbe {
	a, err := myClusterAdmin(ctx, c)
	if err != nil {
		return tunnel.PGClusterProbe{Error: err.Error(), DataDir: c.DataDir, Unit: c.Unit, VersionNum: c.VersionNum}
	}
	defer a.close()
	p, pid := myProbe(ctx, a)
	if pid > 0 && l.units != nil && l.units.unitOf != nil {
		if u, err := l.units.unitOf(pid); err == nil {
			p.Unit = u
		}
	}
	if p.Unit == "" {
		p.Unit = c.Unit
	}
	return p
}

// msProbe is probe for SQL Server.
func (l *clusterLeases) msProbe(ctx context.Context, c clusterLease) tunnel.PGClusterProbe {
	a, err := msClusterAdmin(ctx, c)
	if err != nil {
		return tunnel.PGClusterProbe{Error: err.Error(), Engine: tunnel.EngineMSSQL, Unit: c.Unit, VersionNum: c.VersionNum}
	}
	defer a.close()
	p, pid := msProbe(ctx, a, c.Database)
	if p.Running && !p.InRecovery && p.Group != "" {
		p.Executed = c.Began
	}
	if pid > 0 && l.units != nil && l.units.unitOf != nil {
		if u, err := l.units.unitOf(pid); err == nil {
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
	engine, server := "", "Postgres"
	switch j.b.Engine {
	case tunnel.EngineMySQL:
		engine, server = tunnel.EngineMySQL, "MySQL"
	case tunnel.EngineMSSQL:
		engine, server = tunnel.EngineMSSQL, "SQL Server"
	}
	base := clusterLease{Engine: engine, Host: j.b.Host, ConfigPath: j.b.ConfigPath, Port: j.b.Port, Socket: j.socket(), AdminUser: j.b.AdminUser}
	if have {
		base = file
		base.Engine, base.Host, base.ConfigPath = engine, j.b.Host, j.b.ConfigPath
		base.Socket, base.AdminUser = j.socket(), j.b.AdminUser
	}
	if engine == tunnel.EngineMSSQL {
		base.Database = j.b.Name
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
			return j.fail("lease", fmt.Errorf("%s does not answer: %s", server, p.Error))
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
		done := "stopped"
		if p.Running {
			if p.InRecovery && !c.Fenced {
				return j.fail("fence", errors.New("this server is a replica; there is nothing to fence"))
			}
			if !p.InRecovery || engine != tunnel.EngineMSSQL {
				d, err := ls.fence(ctx, c, p.Unit)
				if err != nil {
					return j.fail("fence", err)
				}
				done = d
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
			return j.fail("fence", fmt.Errorf("%s is still running as a primary after the fence", server))
		}
		return answer(after, done)

	case tunnel.ClusterPromote, tunnel.ClusterFollow, tunnel.ClusterSlot, tunnel.ClusterAccount, tunnel.ClusterGrant:
		if engine == tunnel.EngineMySQL {
			done, verifier, err := j.myStep(ctx, base, g)
			if err != nil {
				return j.fail(g.Op, err)
			}
			after := ls.probe(ctx, base)
			after.Verifier = verifier
			return answer(after, done)
		}
		if engine == tunnel.EngineMSSQL {
			done, err := j.msStep(ctx, ls, base, g)
			if err != nil {
				return j.fail(g.Op, err)
			}
			return answer(ls.probe(ctx, base), done)
		}

	case tunnel.ClusterRejoin:
		rejoin := j.myRejoin
		if engine == tunnel.EngineMSSQL {
			rejoin = j.msRejoin
		}
		done, err := rejoin(ctx, ls, base, have, p, g)
		if err != nil {
			return j.fail("rejoin", err)
		}
		return answer(ls.probe(ctx, base), done)
	}
	switch g.Op {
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
		if !p.Running {
			if c.Unit == "" {
				return j.fail("start", fmt.Errorf("no systemd service to start %s with", server))
			}
			if err := j.cfg.Units.run(ctx, "start", c.Unit); err != nil {
				c.Fenced = true
				_ = ls.write(c)
				return j.fail("start", err)
			}
		}
		// The fence also stopped writes in a way a restart keeps; no one
		// was promoted, so this server takes them again.
		if err := j.unfence(ctx, c); err != nil {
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
			done = "released; " + server + " stays stopped, as it was fenced"
		}
		return answer(p, done)
	}
	return j.fail("cluster", fmt.Errorf("unknown step %q", g.Op))
}

// myStep is promote, follow, slot, account or grant on MySQL or MariaDB;
// account also answers the verifier.
func (j *backupJob) myStep(ctx context.Context, c clusterLease, g tunnel.GrantCluster) (string, string, error) {
	if g.Op == tunnel.ClusterSlot {
		return "MySQL keeps no replication slots; nothing to make", "", nil
	}
	a, err := myClusterAdmin(ctx, c)
	if err != nil {
		return "", "", err
	}
	defer a.close()
	dir := j.leases().dir
	switch g.Op {
	case tunnel.ClusterPromote:
		done, err := myPromote(ctx, a)
		return done, "", err
	case tunnel.ClusterAccount:
		acc, err := myAccountFor(dir, c.Port, g.Account)
		if err != nil {
			return "", "", err
		}
		v, err := myVerifier(a, acc)
		return "replication account " + acc.Account + " is ready here", v, err
	case tunnel.ClusterGrant:
		done, err := myGrant(ctx, a, g.Account, g.Verifier)
		return done, "", err
	}
	acc, err := myReadAccount(dir, c.Port)
	if err != nil {
		return "", "", err
	}
	done, err := myFollow(ctx, a, g.PrimaryHost, g.PrimaryPort, acc)
	return done, "", err
}

// myRejoin makes a fenced former primary a replica of the new primary:
// started refusing writes, checked for transactions the new primary lacks,
// then following it. The fence ends, and the lease file with it, only once
// it replicates.
func (j *backupJob) myRejoin(ctx context.Context, ls *clusterLeases, c clusterLease, have bool, p tunnel.PGClusterProbe, g tunnel.GrantCluster) (string, error) {
	if p.Running && p.InRecovery && p.Receiving && p.SenderHost == g.PrimaryHost && p.SenderPort == g.PrimaryPort {
		_ = ls.remove(c.Port)
		return "already a replica of the new primary", nil
	}
	if have && c.Fenced && c.FencedTerm >= g.Term {
		return "", fmt.Errorf("this server was fenced in term %d; a rejoin in term %d is older", c.FencedTerm, g.Term)
	}
	// Writes stay off from the moment it starts: the option file is read
	// before the first connection is taken.
	if err := myReadOnlyFile(true, p.Engine != "mariadb"); err != nil {
		return "", err
	}
	if !p.Running {
		unit := p.Unit
		if unit == "" {
			unit = c.Unit
		}
		if unit == "" {
			return "", errors.New("no systemd service to start MySQL with")
		}
		// The guard would stop it again as a fenced primary while it comes up.
		c.Fenced, c.Until = false, time.Now().Add(2*time.Minute)
		if err := ls.write(c); err != nil {
			return "", err
		}
		if err := j.cfg.Units.run(ctx, "start", unit); err != nil {
			c.Fenced = true
			_ = ls.write(c)
			return "", err
		}
	}
	a, err := myClusterAdmin(ctx, c)
	if err != nil {
		return "", err
	}
	defer a.close()
	if err := myReadOnly(ctx, a, a.db, true); err != nil {
		return "", err
	}
	now, _ := myProbe(ctx, a)
	errant, err := myErrant(now, g.PrimaryExecuted)
	if err != nil {
		return "", err
	}
	if errant != "" {
		c.Fenced, c.FencedTerm, c.FencedAt = true, g.Term, time.Now().UTC()
		c.Reason = "holds transactions the new primary never got: " + errant
		_ = ls.write(c)
		return "", fmt.Errorf("this server holds %s that the new primary never got, so following it would keep them apart for good. "+
			"It stays read only; copy it afresh from the new primary, or take those transactions to it by hand", errant)
	}
	acc, err := myReadAccount(ls.dir, c.Port)
	if err != nil {
		return "", err
	}
	done, err := myFollow(ctx, a, g.PrimaryHost, g.PrimaryPort, acc)
	if err != nil {
		return "", err
	}
	if err := ls.remove(c.Port); err != nil {
		return "", err
	}
	return "rejoined: " + done, nil
}

// unfence undoes what a fence did besides stopping the service: MySQL's
// read only, SQL Server's demotion. Postgres has nothing more. A server
// just started may take a while to answer.
func (j *backupJob) unfence(ctx context.Context, c clusterLease) error {
	var err error
	for range 30 {
		if err = unfenceOnce(ctx, c); err == nil || ctx.Err() != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return err
}

func unfenceOnce(ctx context.Context, c clusterLease) error {
	switch c.Engine {
	case tunnel.EngineMySQL:
		a, err := myClusterAdmin(ctx, c)
		if err != nil {
			return err
		}
		defer a.close()
		return myReadOnly(ctx, a, a.db, false)
	case tunnel.EngineMSSQL:
		a, err := msClusterAdmin(ctx, c)
		if err != nil {
			return err
		}
		defer a.close()
		_, _, err = msPromote(ctx, a, c.Database)
		return err
	}
	return nil
}
