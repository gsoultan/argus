package control

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// labServer is one member's Postgres, as the fake agent there keeps it.
type labServer struct {
	running, recovery, receiving bool
	lsn, receive                 uint64
	fenced                       bool
	fencedTerm, leaseTerm        uint64
	leaseUntil                   time.Time
	sender                       string
	// MySQL: "mariadb", its port, its GTID position, and whether it holds
	// transactions no other member has.
	engine     string
	senderPort int
	executed   string
	errant     bool
	// SQL Server: the availability group and its cluster type.
	group, clusterType string
	// A standby's delay, in seconds, and whether its replay is paused.
	delayS int
	paused bool
}

// clusterAgents plays the agents of a cluster's servers.
type clusterAgents struct {
	t   *testing.T
	pub ed25519.PublicKey

	mu      sync.Mutex
	servers map[string]*labServer // by hostname
	ops     []string
}

func (f *clusterAgents) log(s string) {
	f.mu.Lock()
	f.ops = append(f.ops, s)
	f.mu.Unlock()
}

func (f *clusterAgents) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.ops
	f.ops = nil
	return out
}

func (f *clusterAgents) server(host string) *labServer {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.servers[host]
}

func (f *clusterAgents) open(_ context.Context, host string, hd tunnel.Header) (tunnel.Stream, tunnel.Answer, error) {
	g, err := (&tunnel.GrantVerifier{Host: host}).Verify(f.pub, hd.Grant)
	if err != nil || g.Backup == nil {
		f.t.Errorf("a grant the agent would refuse: %v", err)
		return nil, tunnel.Answer{}, err
	}
	if err := g.Backup.Validate(); err != nil {
		f.t.Errorf("a job the agent would refuse: %v", err)
		return nil, tunnel.Answer{}, err
	}
	ctrl, ag := net.Pipe()
	go f.serve(ag, host, *g.Backup)
	return ctrl, tunnel.Answer{OK: true}, nil
}

func (f *clusterAgents) probe(s *labServer) *tunnel.PGClusterProbe {
	p := &tunnel.PGClusterProbe{Running: s.running, InRecovery: s.recovery, VersionNum: 160004, LSN: s.lsn, ReceiveLSN: s.receive,
		Receiving: s.running && s.receiving, SenderHost: s.sender, Unit: "postgresql@16-main.service",
		LeaseTerm: s.leaseTerm, LeaseUntil: s.leaseUntil, Fenced: s.fenced, FencedTerm: s.fencedTerm}
	switch s.engine {
	case "":
	case tunnel.EngineMSSQL:
		p.Engine, p.VersionNum, p.Unit, p.Executed = s.engine, 150000, "mssql-server.service", s.executed
		p.Group, p.ClusterType, p.ReadOnly = s.group, s.clusterType, s.recovery
	default:
		p.Engine, p.GTID, p.VersionNum, p.Unit, p.SenderPort, p.Executed = s.engine, true, 101114, "mariadb.service", s.senderPort, s.executed
		if !s.recovery {
			p.SenderPort = 0
		}
	}
	if !s.running {
		p.Error = "no such file or directory"
	}
	return p
}

func (f *clusterAgents) serve(c net.Conn, host string, b tunnel.GrantBackup) {
	defer c.Close()
	result := func(res tunnel.BackupResult) {
		_ = tunnel.WriteFrame(c, tunnel.FrameBackupResult, tunnel.EncodeBackupMessage(res))
	}
	f.mu.Lock()
	s := f.servers[host]
	f.mu.Unlock()
	switch b.Job {
	case tunnel.BackupJobCluster:
		g := b.Cluster
		if g.Op != tunnel.ClusterProbe {
			f.log(host + " " + g.Op)
		}
		f.mu.Lock()
		var fail string
		switch g.Op {
		case tunnel.ClusterLease:
			s.leaseTerm, s.leaseUntil = g.Term, g.LeaseUntil
		case tunnel.ClusterFence:
			s.running, s.fenced, s.fencedTerm = false, true, g.Term
		case tunnel.ClusterPromote:
			if !s.running {
				fail = "Postgres does not answer"
			}
			s.recovery, s.receiving, s.sender = false, false, ""
			if s.engine == tunnel.EngineMSSQL {
				// Where its log went its own way.
				s.executed = "40000000100000001"
			}
		case tunnel.ClusterStart:
			if g.Term != s.fencedTerm {
				fail = "a replica was promoted since"
			} else {
				s.running, s.fenced = true, false
			}
		case tunnel.ClusterFollow:
			s.sender, s.receiving = g.PrimaryHost, true
			if s.engine != "" {
				s.recovery, s.senderPort = true, g.PrimaryPort
			}
		case tunnel.ClusterRejoin:
			if s.errant && s.engine == tunnel.EngineMSSQL {
				fail = "this server holds transactions committed up to 40000000100800004, beyond " + g.PrimaryExecuted
			} else if s.errant {
				fail = "this server holds domain 0: 7001 (the other has 7000) that the new primary never got"
			} else {
				s.running, s.recovery, s.receiving, s.fenced, s.sender, s.senderPort = true, true, true, false, g.PrimaryHost, g.PrimaryPort
				s.receive = s.lsn
			}
		case tunnel.ClusterRelease:
			s.leaseTerm = 0
		}
		p := f.probe(s)
		if g.Op == tunnel.ClusterAccount {
			p.Verifier = tunnel.MyNativeVerifier(g.Account + "-password")
		}
		f.mu.Unlock()
		if fail != "" {
			result(tunnel.BackupResult{Error: fail})
			return
		}
		result(tunnel.BackupResult{OK: true, Cluster: p})
	case tunnel.BackupJobReplicaPrimary:
		f.log(host + " " + b.Replica.Op)
		switch b.Replica.Op {
		case tunnel.ReplicaCheck:
			data, _ := json.Marshal(tunnel.PGReplicaCheck{VersionNum: 160004, WalLevel: "replica", HBAOK: false})
			result(tunnel.BackupResult{OK: true, Replica: data})
			return
		case tunnel.ReplicaDelay, tunnel.ReplicaPause, tunnel.ReplicaResume, tunnel.ReplicaReplay:
			// On the standby itself, as agent/pgstandby.go does it.
			f.mu.Lock()
			if !s.recovery {
				f.mu.Unlock()
				result(tunnel.BackupResult{Error: "this Postgres is not a standby (it is not in recovery)"})
				return
			}
			switch b.Replica.Op {
			case tunnel.ReplicaDelay:
				s.delayS = b.Replica.ApplyDelayS
			case tunnel.ReplicaPause:
				s.paused = true
			case tunnel.ReplicaResume:
				s.paused = false
			}
			data, _ := json.Marshal(tunnel.PGReplicaReplay{InRecovery: true, Paused: s.paused, ApplyDelayS: s.delayS,
				ReplayedAt: "2026-12-29T03:00:00Z"})
			f.mu.Unlock()
			result(tunnel.BackupResult{OK: true, Replica: data})
			return
		}
		result(tunnel.BackupResult{OK: true})
	case tunnel.BackupJobReplicaClone:
		r := b.Replica
		f.log(fmt.Sprintf("%s rejoin=%v from %s", host, r.Rejoin, r.PrimaryHost))
		_ = tunnel.WriteFrame(c, tunnel.FrameBackupProgress, tunnel.EncodeBackupMessage(tunnel.BackupProgress{
			Stage: tunnel.ReplicaStageVerifier, Detail: "SCRAM-SHA-256$4096:c2FsdA==$c3RvcmVk:c2VydmVy"}))
		typ, p, err := tunnel.NewFrameReader(c).Next()
		var req tunnel.BackupRequest
		if err != nil || typ != tunnel.FrameBackupRequest || json.Unmarshal(p, &req) != nil || req.Op != "go" {
			return
		}
		f.mu.Lock()
		s.running, s.recovery, s.receiving, s.fenced, s.sender = true, true, true, false, r.PrimaryHost
		f.mu.Unlock()
		data, _ := json.Marshal(tunnel.PGReplicaCloned{DataDir: "/var/lib/postgresql/16/main", Version: 160004, InRecovery: true})
		result(tunnel.BackupResult{OK: true, Replica: data})
	}
}

// A primary and its replica, made a cluster: watched, failed over when the
// primary fences itself and a majority lose it, the old primary rejoined,
// and switched back over by hand without losing anything.
func TestDatabaseClusterFailoverRejoinSwitchover(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	pub, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	f := &clusterAgents{t: t, pub: pub, servers: map[string]*labServer{}}
	a.openAgent = f.open

	pa, _ := enrolledAsset(t, s, h)
	ra, _ := enrolledAsset(t, s, h)
	_, _ = s.pool.Exec(ctx, `UPDATE assets SET address = '10.0.2.10' WHERE id::text = $1`, pa.ID)
	_, _ = s.pool.Exec(ctx, `UPDATE assets SET address = '10.0.2.20' WHERE id::text = $1`, ra.ID)
	if _, err := s.pool.Exec(ctx, `UPDATE agent_credentials SET tunnel_seen_at = now() WHERE lower(hostname) IN (lower($1), lower($2))`,
		pa.Hostname, ra.Hostname); err != nil {
		t.Fatal(err)
	}
	f.servers[pa.Hostname] = &labServer{running: true, lsn: 5000}
	f.servers[ra.Hostname] = &labServer{running: true, recovery: true, receiving: true, lsn: 5000, receive: 5000, sender: "10.0.2.10"}

	primary, err := s.CreateDatabase(ctx, Database{AssetID: pa.ID, Engine: "postgres", Host: "/var/run/postgresql", Port: 5432, Name: "orders"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	replica, err := s.CreateDatabase(ctx, Database{AssetID: ra.ID, Engine: "postgres", Host: "/var/run/postgresql", Port: 5432, Name: "orders"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	dba := "dba-" + primary.ID[:8] + "@example.com"
	_ = s.SetDBAssignment(ctx, DBAssignment{DatabaseID: primary.ID, UserEmail: &dba, Level: tunnel.LevelOwner}, admin)
	rep, err := s.CreateReplica(ctx, DatabaseReplica{DatabaseID: primary.ID, AssetID: ra.ID, Name: "r1", ReplicaAddress: "10.0.2.20", Purpose: PurposeFailover,
		PrimaryAddress: "10.0.2.10", RequestedBy: admin, Reason: "reads"})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.pool.Exec(ctx, `UPDATE database_replicas SET state = 'done', replica_database_id = $2::uuid WHERE id = $1::uuid`, rep.ID, replica.ID)

	path := "/api/v1/databases/" + primary.ID + "/cluster"
	get := func(id string) DatabaseCluster {
		t.Helper()
		w := do(t, h, http.MethodGet, "/api/v1/databases/"+id+"/cluster", "admin-token", "")
		var out struct {
			Cluster *DatabaseCluster `json:"cluster"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.Cluster == nil {
			t.Fatalf("get: %d %s", w.Code, w.Body)
		}
		return *out.Cluster
	}
	settle := func(id string) DatabaseCluster {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			c, err := s.Cluster(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if c.BusySince == nil || time.Now().After(deadline) {
				return c
			}
		}
	}

	// Not a cluster yet: what it would be made of.
	w := do(t, h, http.MethodGet, path, "admin-token", "")
	if !strings.Contains(w.Body.String(), `"eligible":true`) {
		t.Fatalf("candidate: %s", w.Body)
	}
	if w := do(t, h, http.MethodPost, "/api/v1/databases/"+replica.ID+"/cluster", "admin-token", "{}"); w.Code != http.StatusConflict {
		t.Fatalf("a cluster made from a replica: %d %s", w.Code, w.Body)
	}
	if w := do(t, h, http.MethodPost, path, "admin-token", "{}"); w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	c := get(primary.ID)
	if len(c.Members) != 2 || c.Members[0].Role != "primary" || !c.Members[0].Preferred || c.Members[1].Name != "r1" || c.AutoFailover {
		t.Fatalf("made: %+v", c)
	}
	if !strings.Contains(c.Connect, "10.0.2.10:5432,10.0.2.20:5432/orders?target_session_attrs=read-write") {
		t.Fatalf("connect: %s", c.Connect)
	}
	if got := get(replica.ID); got.ID != c.ID {
		t.Fatal("the replica's page does not show its cluster")
	}

	// Healthy, automatic failover off: no lease.
	t0 := time.Now().UTC()
	a.WatchClusters(ctx, t0)
	if c := get(primary.ID); c.State != "healthy" || c.LeaseUntil != nil {
		t.Fatalf("healthy: %+v", c)
	}
	if ops := f.take(); len(ops) != 0 {
		t.Fatalf("a quiet watch did: %v", ops)
	}

	// On: the lease is granted.
	if w := do(t, h, http.MethodPut, path, "admin-token", `{"autoFailover":true,"failoverAfterS":10}`); w.Code != http.StatusOK {
		t.Fatalf("settings: %d %s", w.Code, w.Body)
	}
	if w := do(t, h, http.MethodPut, path, "admin-token", `{"failoverAfterS":5}`); w.Code != http.StatusBadRequest {
		t.Fatalf("too short a failover: %d", w.Code)
	}
	a.WatchClusters(ctx, t0)
	if ops := f.take(); strings.Join(ops, ",") != pa.Hostname+" lease" {
		t.Fatalf("lease: %v", ops)
	}
	if c := get(primary.ID); c.LeaseUntil == nil {
		t.Fatal("no lease recorded")
	}

	// The primary is cut off: its agent still answers, but Postgres is down
	// and the replica no longer streams. Too briefly first, then long
	// enough but with the lease still running: wait.
	f.mu.Lock()
	f.servers[pa.Hostname].running = false
	f.servers[ra.Hostname].receiving = false
	f.mu.Unlock()
	a.WatchClusters(ctx, t0.Add(time.Second))
	if c := get(primary.ID); c.State != "healthy" && c.State != "degraded" {
		t.Fatalf("a blip: %s %s", c.State, c.Reason)
	}
	a.WatchClusters(ctx, t0.Add(12*time.Second))
	if c := get(primary.ID); c.State != "waiting" || !strings.Contains(c.Reason, "lease") {
		t.Fatalf("while the lease runs: %s %s", c.State, c.Reason)
	}
	if ops := f.take(); len(ops) != 0 {
		t.Fatalf("acted while waiting: %v", ops)
	}

	// Its agent fenced it: confirmed, so the replica is promoted at once.
	f.mu.Lock()
	f.servers[pa.Hostname].fenced, f.servers[pa.Hostname].fencedTerm = true, 1
	f.mu.Unlock()
	a.WatchClusters(ctx, t0.Add(14*time.Second))
	c = settle(c.ID)
	if c.Term != 2 || c.PrimaryDatabaseID != replica.ID {
		t.Fatalf("after the failover: term %d, primary %s (%s %s)", c.Term, c.PrimaryDatabaseID, c.State, c.Reason)
	}
	want := []string{pa.Hostname + " fence", ra.Hostname + " promote", ra.Hostname + " lease"}
	if got := f.take(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("failover steps: %v, want %v", got, want)
	}
	if m, _ := c.member(primary.ID); m.Role != "fenced" {
		t.Fatalf("old primary: %+v", m)
	}
	if r, _ := s.Replica(ctx, rep.ID); r.State != "promoted" {
		t.Fatalf("the promoted replica's row: %s", r.State)
	}
	got, _ := s.DBAssignments(ctx, replica.ID)
	if len(got) != 1 || got[0].Level != tunnel.LevelOwner {
		t.Fatalf("the new primary did not take the old one's access as it was: %+v", got)
	}
	// Starting the old primary again in its term is refused now.
	if w := do(t, h, http.MethodPost, path+"/start", "admin-token", "{}"); w.Code != http.StatusConflict {
		t.Fatalf("start after a promotion: %d %s", w.Code, w.Body)
	}
	c = settle(c.ID)

	// Rejoin the old primary.
	if w := do(t, h, http.MethodPost, path+"/rejoin", "admin-token", `{"member":"`+c.Members[1].Name+`"}`); w.Code != http.StatusAccepted {
		t.Fatalf("rejoin: %d %s", w.Code, w.Body)
	}
	c = settle(c.ID)
	if m, _ := c.member(primary.ID); m.Role != "replica" || c.State != "healthy" {
		t.Fatalf("rejoined: %+v %s %s", m, c.State, c.Reason)
	}
	steps := strings.Join(f.take(), ",")
	for _, s := range []string{ra.Hostname + " check", pa.Hostname + " rejoin=true from 10.0.2.20", ra.Hostname + " prepare", ra.Hostname + " allow"} {
		if !strings.Contains(steps, s) {
			t.Fatalf("rejoin steps %s lack %s", steps, s)
		}
	}
	if !f.server(pa.Hostname).recovery {
		t.Fatal("the old primary is not a replica")
	}

	// Switch back by hand: the primary stops cleanly, the replica has it
	// all, it is promoted, and the other rejoins at once.
	f.mu.Lock()
	f.servers[pa.Hostname].receive, f.servers[pa.Hostname].lsn = 9000, 9000
	f.servers[ra.Hostname].lsn = 9000
	f.mu.Unlock()
	if w := do(t, h, http.MethodPost, path+"/switchover", "admin-token", `{"to":"`+c.Members[1].Name+`"}`); w.Code != http.StatusAccepted {
		t.Fatalf("switchover: %d %s", w.Code, w.Body)
	}
	time.Sleep(50 * time.Millisecond)
	c = settle(c.ID)
	if c.PrimaryDatabaseID != primary.ID || c.Term != 3 || c.State != "healthy" {
		t.Fatalf("after the switchover: %+v", c)
	}
	steps = strings.Join(f.take(), ",")
	for _, s := range []string{ra.Hostname + " fence", pa.Hostname + " promote", ra.Hostname + " rejoin=true from 10.0.2.10"} {
		if !strings.Contains(steps, s) {
			t.Fatalf("switchover steps %s lack %s", steps, s)
		}
	}
	var n int
	_ = s.pool.QueryRow(ctx, `SELECT count(*) FROM database_replicas WHERE database_id = $1::uuid AND state = 'done'`, primary.ID).Scan(&n)
	if n != 1 {
		t.Fatalf("replica rows under the primary again: %d", n)
	}

	// Gone: the servers stay as they are.
	if w := do(t, h, http.MethodDelete, path, "admin-token", ""); w.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if _, err := s.ClusterOf(ctx, primary.ID); err == nil {
		t.Fatal("still a cluster")
	}
}

func TestClusterBallotsAndWindow(t *testing.T) {
	now := time.Date(2026, 11, 29, 3, 0, 0, 0, time.UTC)
	c := DatabaseCluster{Term: 4, PrimaryDatabaseID: "p", FailoverAfterS: 10, Members: []ClusterMember{
		{DatabaseID: "p", Name: "a", Role: "primary"}, {DatabaseID: "r", Name: "b", Role: "replica"}, {DatabaseID: "x", Name: "c", Role: "fenced"}}}
	probes := map[string]clusterProbe{
		"p": {err: "not connected"},
		"r": {p: &tunnel.PGClusterProbe{Running: true, InRecovery: true, LSN: 77}},
	}
	hc, ballots, reading := clusterBallots(c, probes, now)
	if len(hc.Voters) != 4 || hc.Voters[0] != witness {
		t.Fatalf("voters: %v", hc.Voters)
	}
	if len(ballots) != 2 {
		t.Fatalf("a member whose agent said nothing cast a ballot: %+v", ballots)
	}
	for _, b := range ballots {
		if b.PrimaryReachable || b.At != now || b.Term != 4 {
			t.Fatalf("ballot: %+v", b)
		}
	}
	if reading.WitnessReachable {
		t.Fatal("the witness reaches a primary whose agent does not answer")
	}
	for _, m := range hc.Members {
		if m.ID == "c" && m.Promotable() {
			t.Fatal("a fenced member is promotable")
		}
	}
	if w := failbackWindow("22:00-02:00"); !w.Contains(now.Add(-4*time.Hour)) || w.Contains(now) {
		t.Fatal("window over midnight")
	}
	if w := failbackWindow(""); !w.Contains(now) {
		t.Fatal("an empty window is all day")
	}
	if !validHHMM("23:59") || validHHMM("24:00") || validHHMM("9:00") {
		t.Fatal("HH:MM")
	}
	if n := clusterMemberName("DB-01.prod", map[string]bool{"db_01_prod": true}); n != "db_01_prod_2" {
		t.Fatal(n)
	}
	if n := clusterMemberName("01", nil); n != "db_01" {
		t.Fatal(n)
	}
}
