package agent

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
A switchover between two MySQL or MariaDB servers, through the cluster
steps the control plane sends: accounts made from verifiers, a replica that
follows by GTID, a promotion that applies the relay log first, the former
primary following the new one, and a rejoin refused for a transaction only
the former primary holds.

ARGUS_TEST_MYSQL_PAIR names two throwaway servers, socket:port,socket:port,
each with binary logging and (MySQL) gtid_mode ON. Their replication and
GTID history are reset, so never point it at a server that matters.
*/

func myPair(t *testing.T) [2]clusterLease {
	t.Helper()
	env := os.Getenv("ARGUS_TEST_MYSQL_PAIR")
	if env == "" {
		t.Skip("ARGUS_TEST_MYSQL_PAIR is not set")
	}
	var out [2]clusterLease
	parts := strings.Split(env, ",")
	if len(parts) != 2 {
		t.Fatalf("ARGUS_TEST_MYSQL_PAIR is socket:port,socket:port, not %q", env)
	}
	for i, p := range parts {
		sock, port, _ := strings.Cut(p, ":")
		n, _ := strconv.Atoi(port)
		out[i] = clusterLease{Engine: tunnel.EngineMySQL, Host: sock, Port: n}
	}
	return out
}

func myMust(t *testing.T, c clusterLease) *mysqlAdmin {
	t.Helper()
	a, err := myClusterAdmin(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	return a
}

func myExecAll(t *testing.T, a *mysqlAdmin, qs ...string) {
	t.Helper()
	for _, q := range qs {
		if err := a.exec(t.Context(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// myUntil waits for ok, failing with what the last probe said.
func myUntil(t *testing.T, a *mysqlAdmin, what string, ok func(tunnel.PGClusterProbe) bool) tunnel.PGClusterProbe {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		p, _ := myProbe(t.Context(), a)
		if ok(p) {
			return p
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %+v", what, p)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestMySQLClusterSwitchover(t *testing.T) {
	pair := myPair(t)
	ctx := t.Context()
	conf := t.TempDir()
	defer func(d []string) { myConfDirs = d }(myConfDirs)
	myConfDirs = []string{conf}
	dir := t.TempDir()
	one, two := myMust(t, pair[0]), myMust(t, pair[1])
	words, _ := myReplicaWords(one)
	reset := []string{"STOP " + words, "RESET " + words + " ALL", "SET GLOBAL read_only = OFF", "DROP DATABASE IF EXISTS argus_t_cluster", "RESET MASTER"}
	if one.mariaDB() {
		reset = append(reset, "SET GLOBAL gtid_slave_pos = ''")
	} else {
		reset = append([]string{"SET GLOBAL super_read_only = OFF"}, reset...)
	}
	for _, a := range []*mysqlAdmin{one, two} {
		for _, q := range reset {
			_ = a.exec(ctx, q)
		}
	}

	// Accounts: each member makes its password and sends up the verifier.
	ports := [2]int{pair[0].Port, pair[1].Port}
	for i, a := range []*mysqlAdmin{one, two} {
		name := "argus_repl_m" + strconv.Itoa(i+1)
		acc, err := myAccountFor(filepath.Join(dir, strconv.Itoa(i)), ports[i], name)
		if err != nil {
			t.Fatal(err)
		}
		v, err := myVerifier(a, acc)
		if err != nil || !tunnel.ValidMyVerifier(v) {
			t.Fatalf("verifier %q: %v", v, err)
		}
		if strings.Contains(v, acc.Password) {
			t.Fatal("the verifier holds the password")
		}
		again, _ := myAccountFor(filepath.Join(dir, strconv.Itoa(i)), ports[i], name)
		if again.Password != acc.Password {
			t.Fatal("a second account step made a new password")
		}
		if _, err := myGrant(ctx, one, name, v); err != nil {
			t.Fatal(err)
		}
	}
	acc2, _ := myReadAccount(filepath.Join(dir, "1"), ports[1])
	acc1, _ := myReadAccount(filepath.Join(dir, "0"), ports[0])

	// The second server follows the first.
	if _, err := myFollow(ctx, two, "127.0.0.1", ports[0], acc2); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(conf, myROFile)); err != nil || !strings.Contains(string(b), "read_only = ON") {
		t.Fatalf("the read-only option file: %q %v", b, err)
	}
	myExecAll(t, one, "CREATE DATABASE argus_t_cluster", "CREATE TABLE argus_t_cluster.t (id INT PRIMARY KEY)", "INSERT INTO argus_t_cluster.t VALUES (1)")
	p1, _ := myProbe(ctx, one)
	if p1.InRecovery || !p1.GTID || p1.ReadOnly {
		t.Fatalf("the primary: %+v", p1)
	}
	p2 := myUntil(t, two, "the replica catches up", func(p tunnel.PGClusterProbe) bool {
		return p.InRecovery && p.Receiving && p.GTID && p.ReadOnly && p.ReplayLSN == p1.LSN
	})
	if p2.SenderPort != ports[0] {
		t.Fatalf("follows %s:%d", p2.SenderHost, p2.SenderPort)
	}
	myUntil(t, one, "the primary counts its replica", func(p tunnel.PGClusterProbe) bool { return p.Streaming == 1 })

	// Switchover: the primary stops taking writes, the replica is promoted,
	// and the former primary follows it.
	if err := myReadOnly(ctx, one, one.db, true); err != nil {
		t.Fatal(err)
	}
	if done, err := myPromote(ctx, two); err != nil || done != "promoted" {
		t.Fatalf("promote: %q %v", done, err)
	}
	if done, _ := myPromote(ctx, two); done != "already the primary" {
		t.Fatalf("a second promote: %q", done)
	}
	p2, _ = myProbe(ctx, two)
	if p2.InRecovery || p2.ReadOnly {
		t.Fatalf("the promoted server: %+v", p2)
	}
	errant, err := myErrant(p1, p2.Executed)
	if err != nil || errant != "" {
		t.Fatalf("after a clean switchover the former primary holds %q (%v)", errant, err)
	}
	if _, err := myFollow(ctx, one, "127.0.0.1", ports[1], acc1); err != nil {
		t.Fatal(err)
	}
	myExecAll(t, two, "INSERT INTO argus_t_cluster.t VALUES (2)")
	p2, _ = myProbe(ctx, two)
	myUntil(t, one, "the former primary replicates from the new one", func(p tunnel.PGClusterProbe) bool {
		return p.InRecovery && p.Receiving && p.ReplayLSN == p2.LSN
	})

	// A transaction only the first server holds stops a rejoin.
	myExecAll(t, one, "STOP "+words)
	if err := myReadOnly(ctx, one, one.db, false); err != nil {
		t.Fatal(err)
	}
	myExecAll(t, one, "INSERT INTO argus_t_cluster.t VALUES (99)")
	p1, _ = myProbe(ctx, one)
	if errant, err := myErrant(p1, p2.Executed); err != nil || errant == "" {
		t.Fatalf("a transaction only the former primary holds was not found: %q %v", errant, err)
	}
	_ = one.exec(ctx, "DROP DATABASE IF EXISTS argus_t_cluster")
}
