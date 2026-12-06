package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
A switchover and an unplanned failover between two replicas of a SQL Server
availability group, through the steps the control plane sends: a fence
that demotes the primary, a forced failover once the candidate holds all
its log, the former primary resuming as a secondary, and a rejoin refused
for log only the former primary hardened.

ARGUS_TEST_MSSQL_AG names the two, host:port,host:port, the first the
group's primary; ARGUS_TEST_MSSQL_AG_DB their database in it (agdb), and
ARGUS_TEST_MSSQL_SA_PASSWORD sa's password on both. The group must be
CLUSTER_TYPE = NONE with synchronous commit. It is failed over and back,
so never point it at one that matters.
*/

func msPair(t *testing.T) ([2]clusterLease, string) {
	t.Helper()
	env := os.Getenv("ARGUS_TEST_MSSQL_AG")
	if env == "" {
		t.Skip("ARGUS_TEST_MSSQL_AG is not set")
	}
	db := os.Getenv("ARGUS_TEST_MSSQL_AG_DB")
	conf := filepath.Join(t.TempDir(), "admin.conf")
	if err := os.WriteFile(conf, []byte("user = sa\npassword = "+os.Getenv("ARGUS_TEST_MSSQL_SA_PASSWORD")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out [2]clusterLease
	parts := strings.Split(env, ",")
	if len(parts) != 2 || db == "" {
		t.Fatalf("ARGUS_TEST_MSSQL_AG is host:port,host:port and ARGUS_TEST_MSSQL_AG_DB a database, not %q, %q", env, db)
	}
	for i, p := range parts {
		host, port, _ := strings.Cut(p, ":")
		n, _ := strconv.Atoi(port)
		out[i] = clusterLease{Engine: tunnel.EngineMSSQL, Host: host, Port: n, ConfigPath: conf, Database: db}
	}
	return out, db
}

func msMust(t *testing.T, c clusterLease) *mssqlAdmin {
	t.Helper()
	a, err := msClusterAdmin(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	return a
}

// msUntil waits for ok, failing with what the last probe said.
func msUntil(t *testing.T, a *mssqlAdmin, db, what string, ok func(tunnel.PGClusterProbe) bool) tunnel.PGClusterProbe {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		p, _ := msProbe(t.Context(), a, db)
		if ok(p) {
			return p
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %+v", what, p)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// msSwitch fences from, promotes to once it holds all from's log, and
// makes from follow: a switchover, as the control plane runs one.
func msSwitch(t *testing.T, from, to *mssqlAdmin, db string) {
	t.Helper()
	ctx := t.Context()
	before, _ := msProbe(ctx, from, db)
	if done, err := msDemote(ctx, from, db); err != nil || !strings.HasPrefix(done, "fenced") {
		t.Fatalf("fence: %q %v", done, err)
	}
	if done, _ := msDemote(ctx, from, db); done != "already not the primary" {
		t.Fatalf("a second fence: %q", done)
	}
	msUntil(t, to, db, "the candidate holds the demoted primary's log", func(p tunnel.PGClusterProbe) bool { return p.ReceiveLSN >= before.LSN })
	done, began, err := msPromote(ctx, to, db)
	if err != nil || !strings.HasPrefix(done, "promoted") || began == "" {
		t.Fatalf("promote: %q %q %v", done, began, err)
	}
	if done, _, _ := msPromote(ctx, to, db); done != "already the primary" {
		t.Fatalf("a second promote: %q", done)
	}
	now, _ := msProbe(ctx, to, db)
	if now.InRecovery || now.ReadOnly {
		t.Fatalf("the promoted replica: %+v", now)
	}
	old, _ := msProbe(ctx, from, db)
	if errant, err := msErrant(old, began); err != nil || errant != "" {
		t.Fatalf("after a clean switchover the former primary holds %q (%v)", errant, err)
	}
	if _, err := msFollow(ctx, from, db); err != nil {
		t.Fatal(err)
	}
}

func TestMSSQLClusterSwitchover(t *testing.T) {
	pair, db := msPair(t)
	ctx := t.Context()
	one, two := msMust(t, pair[0]), msMust(t, pair[1])
	t1 := "[" + db + "].dbo.argus_t_cluster"
	_ = one.exec(ctx, "DROP TABLE IF EXISTS "+t1)

	p1, _ := msProbe(ctx, one, db)
	if p1.InRecovery || p1.Group == "" || p1.ClusterType != "NONE" || p1.VersionNum < 140000 {
		t.Fatalf("the primary: %+v", p1)
	}
	if err := one.exec(ctx, "CREATE TABLE "+t1+" (id int PRIMARY KEY); INSERT INTO "+t1+" VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	p1, _ = msProbe(ctx, one, db)
	p2 := msUntil(t, two, db, "the secondary catches up", func(p tunnel.PGClusterProbe) bool {
		return p.InRecovery && p.Receiving && p.ReadOnly && p.ReceiveLSN >= p1.LSN
	})
	if p2.SenderHost == "" || p2.Group != p1.Group {
		t.Fatalf("the secondary: %+v", p2)
	}
	msUntil(t, one, db, "the primary counts its secondary", func(p tunnel.PGClusterProbe) bool { return p.Streaming == 1 })

	// Over to the second, a write there, and back.
	msSwitch(t, one, two, db)
	if err := two.exec(ctx, "INSERT INTO "+t1+" VALUES (2)"); err != nil {
		t.Fatal(err)
	}
	p2, _ = msProbe(ctx, two, db)
	msUntil(t, one, db, "the former primary follows the new one", func(p tunnel.PGClusterProbe) bool {
		return p.InRecovery && p.Receiving && p.ReceiveLSN >= p2.LSN
	})
	msSwitch(t, two, one, db)

	// An unplanned failover: the primary's log stops reaching the second,
	// it writes on alone, and the second is forced to primary. The first
	// must then not be resumed, which would throw its write away.
	msUntil(t, two, db, "the second follows again", func(p tunnel.PGClusterProbe) bool { return p.Receiving })
	if err := one.exec(ctx, "ALTER DATABASE ["+db+"] SET HADR SUSPEND"); err != nil {
		t.Fatal(err)
	}
	if err := one.exec(ctx, "INSERT INTO "+t1+" VALUES (99)"); err != nil {
		t.Fatal(err)
	}
	_, began, err := msPromote(ctx, two, db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := msDemote(ctx, one, db); err != nil {
		t.Fatal(err)
	}
	old, _ := msProbe(ctx, one, db)
	errant, err := msErrant(old, began)
	if err != nil || errant == "" {
		t.Fatalf("a commit only the former primary holds was not found: %q %v (old %s, new began %s)", errant, err, old.Executed, began)
	}
	fmt.Println("refused rejoin:", errant)

	// Leave the group as it was: the first primary, the second following.
	if _, err := msFollow(ctx, one, db); err != nil {
		t.Fatal(err)
	}
	msSwitch(t, two, one, db)
	msUntil(t, two, db, "the second follows at the end", func(p tunnel.PGClusterProbe) bool { return p.Receiving })
	_ = one.exec(ctx, "DROP TABLE IF EXISTS "+t1)
}
