//go:build linux

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus/wire"
)

/*
	ARGUS_TEST_PITR=1 go test -run Cluster ./internal/agent/   (as root, with Postgres installed)

Real servers on one machine, each its own data directory and port, played
as systemd services by pg_ctl. The steps run through the real helper, as
the postgres account, exactly as on a server.
*/

// pgLab is throwaway Postgres servers for a test.
type pgLab struct {
	t      *testing.T
	ctx    context.Context
	bin    string
	major  int
	work   string
	agent  string
	sock   string
	nodes  map[string]*labNode
	leases *clusterLeases
	cfg    BackupConfig
}

type labNode struct {
	name string
	port int
	data string
}

func (n *labNode) unit() string { return "pg-" + n.name + ".service" }

func newPGLab(t *testing.T) *pgLab {
	if os.Getenv("ARGUS_TEST_PITR") == "" || os.Geteuid() != 0 {
		t.Skip("set ARGUS_TEST_PITR=1 and run as root, with Postgres installed and a postgres account")
	}
	major := 0
	for v := 18; v >= 13; v-- {
		if _, err := os.Stat("/usr/lib/postgresql/" + strconv.Itoa(v) + "/bin/initdb"); err == nil {
			major = v
			break
		}
	}
	if major == 0 {
		t.Skip("no Postgres installed under /usr/lib/postgresql")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	t.Cleanup(cancel)
	work, err := os.MkdirTemp("/tmp", "argus-cluster-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(work) })
	_ = os.Chmod(work, 0o755)
	if out, err := exec.Command("chown", "postgres:postgres", work).CombinedOutput(); err != nil {
		t.Fatalf("chown: %s", out)
	}
	l := &pgLab{t: t, ctx: ctx, bin: "/usr/lib/postgresql/" + strconv.Itoa(major) + "/bin/", major: major, work: work,
		agent: filepath.Join(work, "argus-agent"), sock: filepath.Join(work, "sock"), nodes: map[string]*labNode{}}
	if out, err := exec.Command("go", "build", "-o", l.agent, "github.com/gsoultan/argus/cmd/argus-agent").CombinedOutput(); err != nil {
		t.Fatalf("build: %s", out)
	}
	l.as("mkdir", "-p", l.sock)
	units := &pgUnits{
		unitOf: func(pid int) (string, error) {
			cwd, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd")
			if err != nil {
				return "", err
			}
			for _, n := range l.nodes {
				if n.data == cwd {
					return n.unit(), nil
				}
			}
			return "", errors.New("not a lab server: " + cwd)
		},
		run: func(ctx context.Context, verb, unit string) error {
			for _, n := range l.nodes {
				if n.unit() != unit {
					continue
				}
				var out string
				var err error
				if verb == "stop" {
					if _, serr := os.Stat(filepath.Join(n.data, "postmaster.pid")); serr != nil {
						return nil // as systemctl: stopping a stopped service is fine
					}
					out, err = l.try(l.bin+"pg_ctl", "-D", n.data, "-m", "fast", "-w", "stop")
				} else {
					out, err = l.try(l.bin+"pg_ctl", "-D", n.data, "-o", l.opts(n), "-l", n.data+".log", "-w", "start")
				}
				if err != nil {
					return errors.New(verb + " " + unit + ": " + out)
				}
				return nil
			}
			return errors.New("no unit " + unit)
		},
	}
	l.cfg = BackupConfig{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Dir: filepath.Join(work, "backups"), AdminUser: "postgres", Units: units,
		Admin: func(ctx context.Context, req PGAdminRequest) PGAdminResult {
			in, _ := json.Marshal(req)
			cmd := exec.CommandContext(ctx, "runuser", "-u", "postgres", "--", l.agent, "pg-admin")
			cmd.Stdin = bytes.NewReader(in)
			out, _ := cmd.Output()
			var res PGAdminResult
			if err := json.Unmarshal(out, &res); err != nil {
				return PGAdminResult{Error: "unreadable: " + string(out)}
			}
			return res
		},
		Tool: func(ctx context.Context, req PGBackupRequest, stdin io.Reader, stdout, stderr io.Writer) error {
			cmd := exec.CommandContext(ctx, "runuser", "-u", "postgres", "--", l.agent, "pg-backup", EncodePGBackupRequest(req))
			cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
			return cmd.Run()
		}}
	l.leases = newClusterLeases(filepath.Join(l.cfg.Dir, "cluster"), l.cfg.Admin, units, l.cfg.Log)
	l.leases.every = 200 * time.Millisecond
	l.cfg.leases = l.leases
	t.Cleanup(func() {
		for _, n := range l.nodes {
			_, _ = l.try(l.bin+"pg_ctl", "-D", n.data, "-m", "immediate", "stop")
		}
	})
	return l
}

func (l *pgLab) try(name string, args ...string) (string, error) {
	out, err := exec.CommandContext(l.ctx, "runuser", append([]string{"-u", "postgres", "--", name}, args...)...).CombinedOutput()
	return string(out), err
}

func (l *pgLab) as(name string, args ...string) string {
	l.t.Helper()
	out, err := l.try(name, args...)
	if err != nil {
		l.t.Fatalf("%s %v: %s", name, args, out)
	}
	return out
}

func (l *pgLab) opts(n *labNode) string {
	return "-p " + strconv.Itoa(n.port) + " -k " + l.sock + " -c listen_addresses=127.0.0.1 -c wal_level=replica" +
		" -c max_wal_senders=10 -c max_replication_slots=10 -c hot_standby=on -c wal_log_hints=on"
}

// primary makes and starts a new server.
func (l *pgLab) primary(name string) *labNode {
	n := &labNode{name: name, port: freePort(l.t), data: filepath.Join(l.work, name)}
	l.nodes[name] = n
	l.as(l.bin+"initdb", "-D", n.data, "-A", "trust", "-U", "postgres")
	hba := "local all all trust\nhost all all 127.0.0.1/32 trust\nhost replication all 127.0.0.1/32 trust\n"
	l.as("sh", "-c", "printf '"+hba+"' > "+filepath.Join(n.data, "pg_hba.conf"))
	l.as(l.bin+"pg_ctl", "-D", n.data, "-o", l.opts(n), "-l", n.data+".log", "-w", "start")
	return n
}

// replica copies from as a streaming replica with Argus's slot for it, the
// way a replica clone leaves one.
func (l *pgLab) replica(name string, from *labNode) *labNode {
	n := &labNode{name: name, port: freePort(l.t), data: filepath.Join(l.work, name)}
	l.nodes[name] = n
	l.sql(from, "SELECT pg_create_physical_replication_slot('argus_replica_"+name+"', true)::text")
	l.as(l.bin+"pg_basebackup", "-h", "127.0.0.1", "-p", strconv.Itoa(from.port), "-U", "postgres", "-D", n.data,
		"-R", "-X", "stream", "-S", "argus_replica_"+name, "--checkpoint=fast")
	l.as(l.bin+"pg_ctl", "-D", n.data, "-o", l.opts(n), "-l", n.data+".log", "-w", "start")
	return n
}

func (l *pgLab) sql(n *labNode, q string) string {
	l.t.Helper()
	out, err := l.query(n, q)
	if err != nil {
		l.t.Fatalf("%s on %s: %v", q, n.name, err)
	}
	return out
}

func (l *pgLab) exec(n *labNode, q string) {
	l.t.Helper()
	cfg, _ := wire.ParseConfig("dbname=postgres sslmode=disable user=postgres connect_timeout=5")
	cfg.Host, cfg.Port = l.sock, uint16(n.port)
	c, err := pgConnectConfig(l.ctx, cfg)
	if err != nil {
		l.t.Fatalf("connect %s: %v", n.name, err)
	}
	defer c.Close(context.WithoutCancel(l.ctx))
	if _, err := c.Exec(l.ctx, q); err != nil {
		l.t.Fatalf("%s on %s: %v", q, n.name, err)
	}
}

func (l *pgLab) query(n *labNode, q string) (string, error) {
	cfg, _ := wire.ParseConfig("dbname=postgres sslmode=disable user=postgres connect_timeout=5")
	cfg.Host, cfg.Port = l.sock, uint16(n.port)
	c, err := pgConnectConfig(l.ctx, cfg)
	if err != nil {
		return "", err
	}
	defer c.Close(context.WithoutCancel(l.ctx))
	var out string
	err = c.QueryRow(l.ctx, q).Scan(&out)
	return out, err
}

// step runs one cluster step on n, as the job does.
func (l *pgLab) step(n *labNode, g tunnel.GrantCluster) tunnel.BackupResult {
	l.t.Helper()
	j := &backupJob{cfg: l.cfg, log: l.cfg.Log, b: tunnel.GrantBackup{Job: tunnel.BackupJobCluster, Host: l.sock, Port: n.port,
		Name: "postgres", AdminUser: "postgres", Cluster: &g}, started: time.Now()}
	return j.cluster(l.ctx)
}

func (l *pgLab) mustStep(n *labNode, g tunnel.GrantCluster) tunnel.PGClusterProbe {
	l.t.Helper()
	r := l.step(n, g)
	if !r.OK || r.Cluster == nil {
		l.t.Fatalf("%s on %s: %s (%s)", g.Op, n.name, r.Error, r.Stage)
	}
	return *r.Cluster
}

// rejoin runs a rejoin of n as a replica of to, the go already given.
func (l *pgLab) rejoin(n, to *labNode) tunnel.BackupResult {
	l.t.Helper()
	l.sql(to, "SELECT count(*)::text FROM (SELECT pg_create_physical_replication_slot('argus_replica_"+n.name+"', true)) s")
	// What replica-prepare makes on the primary from the verifier.
	l.exec(to, "CREATE ROLE argus_repl_"+n.name+" REPLICATION LOGIN")
	j := &backupJob{cfg: l.cfg, log: l.cfg.Log, stream: discardStream{}, started: time.Now(), goOn: make(chan struct{}, 1),
		b: tunnel.GrantBackup{Job: tunnel.BackupJobReplicaClone, Host: l.sock, Port: n.port, Name: "postgres", AdminUser: "postgres",
			Replica: &tunnel.GrantReplica{PGReplica: tunnel.PGReplica{Name: n.name}, PrimaryHost: "127.0.0.1",
				PrimaryPort: to.port, PrimaryVersion: l.major, Rejoin: true}}}
	j.goOn <- struct{}{}
	return j.replicaClone(l.ctx)
}

func (l *pgLab) waitFor(what string, ok func() bool) {
	l.t.Helper()
	for i := 0; i < 150; i++ {
		if ok() {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	l.t.Fatalf("timed out waiting for %s", what)
}

// A planned switchover: the primary is fenced cleanly, the most advanced
// replica promoted, the other replica follows it, and the old primary
// rejoins as it is, without a copy.
func TestClusterSwitchoverFollowAndRejoin(t *testing.T) {
	l := newPGLab(t)
	a := l.primary("a")
	b := l.replica("b", a)
	c := l.replica("c", a)
	l.exec(a, "CREATE TABLE orders (id int)")
	l.exec(a, "INSERT INTO orders SELECT generate_series(1, 10)")

	pa := l.mustStep(a, tunnel.GrantCluster{Op: tunnel.ClusterProbe})
	if !pa.Running || pa.InRecovery || pa.Streaming != 2 || len(pa.Slots) != 2 || pa.Unit != a.unit() {
		t.Fatalf("probe of the primary: %+v", pa)
	}
	l.waitFor("b to stream", func() bool {
		p := l.mustStep(b, tunnel.GrantCluster{Op: tunnel.ClusterProbe})
		return p.InRecovery && p.Receiving && p.SenderPort == a.port && p.LSN > 0
	})

	// A lease that runs out while replicas stream must not fence: that is
	// the control plane being away, not the primary being cut off.
	l.mustStep(a, tunnel.GrantCluster{Op: tunnel.ClusterLease, Term: 1, LeaseUntil: time.Now().Add(300 * time.Millisecond)})
	time.Sleep(2 * time.Second)
	if p := l.mustStep(a, tunnel.GrantCluster{Op: tunnel.ClusterProbe}); !p.Running || p.Fenced {
		t.Fatalf("the guard fenced a primary its replicas still stream from: %+v", p)
	}
	if r := l.step(b, tunnel.GrantCluster{Op: tunnel.ClusterLease, Term: 1, LeaseUntil: time.Now().Add(time.Minute)}); r.OK {
		t.Fatal("a replica took a lease")
	}

	f := l.mustStep(a, tunnel.GrantCluster{Op: tunnel.ClusterFence, Term: 1})
	if f.Running || !f.Fenced || f.FencedTerm != 1 {
		t.Fatalf("fence: %+v", f)
	}
	if r := l.step(a, tunnel.GrantCluster{Op: tunnel.ClusterStart, Term: 2}); r.OK {
		t.Fatal("started a fenced primary in a later term, when a replica may have been promoted")
	}

	p := l.mustStep(b, tunnel.GrantCluster{Op: tunnel.ClusterPromote, Term: 2})
	if p.InRecovery || p.Done != "promoted" {
		t.Fatalf("promote: %+v", p)
	}
	if p := l.mustStep(b, tunnel.GrantCluster{Op: tunnel.ClusterPromote, Term: 2}); p.Done != "already a primary" {
		t.Fatalf("a second promote: %+v", p)
	}
	l.exec(b, "INSERT INTO orders SELECT generate_series(11, 15)")

	l.mustStep(b, tunnel.GrantCluster{Op: tunnel.ClusterSlot, Slot: "argus_replica_c"})
	fl := l.mustStep(c, tunnel.GrantCluster{Op: tunnel.ClusterFollow, PrimaryHost: "127.0.0.1", PrimaryPort: b.port, Slot: "argus_replica_c"})
	if !strings.HasPrefix(fl.Done, "following") {
		t.Fatalf("follow: %+v", fl)
	}
	l.waitFor("c to stream from b with b's writes", func() bool {
		n, err := l.query(c, "SELECT count(*)::text FROM orders")
		return err == nil && n == "15"
	})

	r := l.rejoin(a, b)
	if !r.OK || r.Cluster == nil || !r.Cluster.Receiving {
		t.Fatalf("rejoin: %s (%s) %+v", r.Error, r.Stage, r.Cluster)
	}
	var cl tunnel.PGReplicaCloned
	_ = json.Unmarshal(r.Replica, &cl)
	if cl.Kept != "" || cl.CopyMS != 0 {
		t.Fatalf("after a clean switchover the old primary should follow as it is, not be copied: %+v", cl)
	}
	if _, ok := l.leases.read(a.port); ok {
		t.Fatal("the lease file stayed after the rejoin")
	}
	l.waitFor("a to have b's writes", func() bool {
		n, err := l.query(a, "SELECT count(*)::text FROM orders")
		return err == nil && n == "15"
	})
}

// A crash: the primary wrote what its replica never received, so it cannot
// follow the promoted replica's timeline and is copied afresh, its old data
// kept aside.
func TestClusterRejoinAfterDivergenceCopiesAfresh(t *testing.T) {
	l := newPGLab(t)
	a := l.primary("a")
	b := l.replica("b", a)
	l.exec(a, "CREATE TABLE orders (id int)")
	l.waitFor("b to have the table", func() bool {
		_, err := l.query(b, "SELECT count(*)::text FROM orders")
		return err == nil
	})
	// Cut b off, then write on a alone.
	l.exec(b, "ALTER SYSTEM SET primary_conninfo = ''")
	l.sql(b, "SELECT pg_reload_conf()::text")
	l.waitFor("b to stop receiving", func() bool {
		return !l.mustStep(b, tunnel.GrantCluster{Op: tunnel.ClusterProbe}).Receiving
	})
	l.exec(a, "INSERT INTO orders SELECT generate_series(1, 100)")
	l.sql(a, "SELECT pg_switch_wal()::text")

	if f := l.mustStep(a, tunnel.GrantCluster{Op: tunnel.ClusterFence, Term: 4}); f.Running {
		t.Fatalf("fence: %+v", f)
	}
	// Started again behind Argus's back as a primary, the guard stops it.
	// (Here, since even that start and stop writes WAL the replica never
	// sees, which is a divergence of its own.)
	l.as(l.bin+"pg_ctl", "-D", a.data, "-o", l.opts(a), "-l", a.data+".log", "-w", "start")
	l.waitFor("the guard to stop the fenced primary again", func() bool {
		_, err := os.Stat(filepath.Join(a.data, "postmaster.pid"))
		return err != nil
	})
	l.mustStep(b, tunnel.GrantCluster{Op: tunnel.ClusterPromote, Term: 5})

	r := l.rejoin(a, b)
	if !r.OK {
		t.Fatalf("rejoin: %s (%s)", r.Error, r.Stage)
	}
	var cl tunnel.PGReplicaCloned
	_ = json.Unmarshal(r.Replica, &cl)
	if cl.Kept == "" || cl.CopyMS == 0 {
		t.Fatalf("a diverged primary must be copied afresh: %+v", cl)
	}
	if _, err := os.Stat(filepath.Join(cl.Kept, "PG_VERSION")); err != nil {
		t.Fatalf("the old data directory was not kept at %s: %v", cl.Kept, err)
	}
	if n := l.sql(a, "SELECT count(*)::text FROM orders"); n != "0" {
		t.Fatalf("the rejoined server has %s rows; it should have b's history, without what b never received", n)
	}
	if p := l.mustStep(a, tunnel.GrantCluster{Op: tunnel.ClusterProbe}); !p.InRecovery || !p.Receiving || p.SenderPort != b.port {
		t.Fatalf("after the copy: %+v", p)
	}
}

// discardStream takes a job's progress frames.
type discardStream struct{}

func (discardStream) Read([]byte) (int, error)         { return 0, io.EOF }
func (discardStream) Write(p []byte) (int, error)      { return len(p), nil }
func (discardStream) Close() error                     { return nil }
func (discardStream) SetDeadline(time.Time) error      { return nil }
func (discardStream) SetReadDeadline(time.Time) error  { return nil }
func (discardStream) SetWriteDeadline(time.Time) error { return nil }
