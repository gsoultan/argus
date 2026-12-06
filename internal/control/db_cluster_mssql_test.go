package control

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// A SQL Server availability group's primary and a secondary Argus knows,
// made a cluster: a WSFC group is refused, a NONE group needs nothing set
// up, a switchover fences the primary, promotes the secondary and rejoins
// the old primary as a secondary, and a rejoin is refused for a server that
// committed past where the new primary's log went its own way.
func TestMSSQLClusterMadeAndSwitchedOver(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	pub, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	f := &clusterAgents{t: t, pub: pub, servers: map[string]*labServer{}}
	a.openAgent = f.open

	pa, _ := enrolledAsset(t, s, h)
	ra, _ := enrolledAsset(t, s, h)
	_, _ = s.pool.Exec(ctx, `UPDATE assets SET address = '10.0.3.10' WHERE id::text = $1`, pa.ID)
	_, _ = s.pool.Exec(ctx, `UPDATE assets SET address = '10.0.3.20' WHERE id::text = $1`, ra.ID)
	if _, err := s.pool.Exec(ctx, `UPDATE agent_credentials SET tunnel_seen_at = now() WHERE lower(hostname) IN (lower($1), lower($2))`,
		pa.Hostname, ra.Hostname); err != nil {
		t.Fatal(err)
	}
	f.servers[pa.Hostname] = &labServer{engine: tunnel.EngineMSSQL, running: true, lsn: 7000, group: "ag1", clusterType: "WSFC"}
	f.servers[ra.Hostname] = &labServer{engine: tunnel.EngineMSSQL, running: true, recovery: true, receiving: true, lsn: 7000, receive: 7000,
		sender: "SQL1", group: "ag1", clusterType: "WSFC", executed: "40000000090000004"}

	primary, err := s.CreateDatabase(ctx, Database{AssetID: pa.ID, Engine: tunnel.EngineMSSQL, Host: "127.0.0.1", Port: 1433, Name: "shop"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	replica, err := s.CreateDatabase(ctx, Database{AssetID: ra.ID, Engine: tunnel.EngineMSSQL, Host: "127.0.0.1", Port: 1433, Name: "shop"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/databases/" + primary.ID + "/cluster"
	get := func() DatabaseCluster {
		t.Helper()
		w := do(t, h, http.MethodGet, path, "admin-token", "")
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

	// Windows Server Failover Clustering fails a WSFC group over itself.
	if w := do(t, h, http.MethodGet, path, "admin-token", ""); !strings.Contains(w.Body.String(), "CLUSTER_TYPE = WSFC") {
		t.Fatalf("a WSFC group's candidate: %s", w.Body)
	}
	f.server(pa.Hostname).clusterType, f.server(ra.Hostname).clusterType = "NONE", "NONE"
	w := do(t, h, http.MethodGet, path, "admin-token", "")
	if !strings.Contains(w.Body.String(), `"eligible":true`) || !strings.Contains(w.Body.String(), replica.ID) {
		t.Fatalf("candidate: %s", w.Body)
	}
	if w := do(t, h, http.MethodGet, "/api/v1/databases/"+replica.ID+"/cluster", "admin-token", ""); !strings.Contains(w.Body.String(), "make the cluster from its primary") {
		t.Fatalf("the replica's candidate: %s", w.Body)
	}
	f.take()
	if w := do(t, h, http.MethodPost, path, "admin-token", "{}"); w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	c := get()
	if len(c.Members) != 2 || c.Members[0].Role != "primary" || c.Connect != "" {
		t.Fatalf("made: %+v", c)
	}
	// A NONE group's replicas follow whichever is primary already.
	if ops := f.take(); len(ops) != 0 {
		t.Fatalf("making it did %v", ops)
	}

	// A switchover: the primary is fenced, the replica promoted, and the
	// old primary follows it at once, as a replica.
	if w := do(t, h, http.MethodPost, path+"/switchover", "admin-token", `{"to":"`+c.Members[1].Name+`"}`); w.Code != http.StatusAccepted {
		t.Fatalf("switchover: %d %s", w.Code, w.Body)
	}
	c = settle(c.ID)
	if c.PrimaryDatabaseID != replica.ID || c.State != "healthy" {
		t.Fatalf("after the switchover: %+v", c)
	}
	if ops := strings.Join(f.take(), ","); !strings.Contains(ops, pa.Hostname+" fence,"+ra.Hostname+" promote") ||
		!strings.Contains(ops, pa.Hostname+" rejoin") || strings.Contains(ops, " slot") {
		t.Fatalf("switchover steps: %s", ops)
	}
	if m, _ := c.member(primary.ID); m.Role != "replica" {
		t.Fatalf("the old primary is %s", m.Role)
	}
	if srv := f.server(pa.Hostname); !srv.recovery || !srv.receiving {
		t.Fatalf("the old primary is not a secondary: %+v", srv)
	}

	// Back again, but the server committed past where the new primary's
	// log went its own way:
	// it stays fenced, and the cluster says why.
	f.server(ra.Hostname).errant = true
	back, _ := c.member(primary.ID)
	if w := do(t, h, http.MethodPost, "/api/v1/databases/"+replica.ID+"/cluster/switchover", "admin-token", `{"to":"`+back.Name+`"}`); w.Code != http.StatusAccepted {
		t.Fatalf("switchback: %d %s", w.Code, w.Body)
	}
	c = settle(c.ID)
	if c.PrimaryDatabaseID != primary.ID || c.State != "degraded" || !strings.Contains(c.Reason, "committed up to") {
		t.Fatalf("after a refused rejoin: %s %s %s", c.PrimaryDatabaseID, c.State, c.Reason)
	}
	if m, _ := c.member(replica.ID); m.Role != "fenced" {
		t.Fatalf("the refused member is %s", m.Role)
	}
}
