package control

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

func TestUpgradePlan(t *testing.T) {
	prim := ClusterMember{DatabaseID: "p", Name: "p", Hostname: "db-1", Role: "primary", Preferred: true}
	r1 := ClusterMember{DatabaseID: "r1", Name: "r1", Hostname: "db-2", Role: "replica", Priority: 50}
	r2 := ClusterMember{DatabaseID: "r2", Name: "r2", Hostname: "db-3", Role: "replica", Priority: 10}
	c := DatabaseCluster{PrimaryDatabaseID: "p", Members: []ClusterMember{prim, r1, r2}}
	words := func(steps []UpgradeStep) string {
		var out []string
		for _, s := range steps {
			out = append(out, s.Action+" "+s.Member+" "+s.State)
		}
		return strings.Join(out, ", ")
	}
	pg := []string{"libpq5", "postgresql-16"}

	// The least preferred replica first, a switchover to the best one, the
	// old primary as a replica, and back to it because it is preferred.
	steps, err := upgradePlan(c, map[string][]string{"p": pg, "r1": pg, "r2": pg})
	if err != nil {
		t.Fatal(err)
	}
	if got := words(steps); got != "upgrade r2 waiting, upgrade r1 waiting, switchover r1 waiting, upgrade p waiting, switchback p waiting" {
		t.Fatalf("plan: %s", got)
	}
	// A member already current is skipped; a primary already current needs
	// no switchover at all.
	steps, _ = upgradePlan(c, map[string][]string{"r1": pg})
	if got := words(steps); got != "upgrade r2 skipped, upgrade r1 waiting" {
		t.Fatalf("plan: %s", got)
	}
	if _, err := upgradePlan(c, map[string][]string{}); err == nil || !strings.Contains(err.Error(), "up to date") {
		t.Fatalf("nothing to do: %v", err)
	}
	// The primary cannot be upgraded without a replica to take over.
	alone := DatabaseCluster{PrimaryDatabaseID: "p", Members: []ClusterMember{prim}}
	if _, err := upgradePlan(alone, map[string][]string{"p": pg}); err == nil {
		t.Fatal("a lone primary was planned for")
	}
	// A member that is not a replica stops it before anything starts.
	fenced := c
	fenced.Members = []ClusterMember{prim, {DatabaseID: "r1", Name: "r1", Hostname: "db-2", Role: "fenced"}}
	if _, err := upgradePlan(fenced, map[string][]string{"r1": pg}); err == nil || !strings.Contains(err.Error(), "fenced") {
		t.Fatalf("fenced member: %v", err)
	}

	r := pkgReport(time.Now(), PackageUpdate{Name: "postgresql-16"}, PackageUpdate{Name: "postgresql-client-16"},
		PackageUpdate{Name: "libpq5"}, PackageUpdate{Name: "postgresql16-server"}, PackageUpdate{Name: "vim"},
		PackageUpdate{Name: "postgresql-17", New: true}, PackageUpdate{Name: "pgbouncer"})
	if got := clusterPackageUpdates(tunnel.EnginePostgres, r); !slices.Equal(got, []string{"libpq5", "postgresql-16", "postgresql-client-16", "postgresql16-server"}) {
		t.Fatalf("postgres updates: %v", got)
	}

	// Each engine installs its own server's packages and nothing else's:
	// MySQL's and MariaDB's, from the distribution or their own
	// repositories, and SQL Server's. A new major version (a package the
	// update would newly install) is never one of them.
	all := pkgReport(time.Now(), PackageUpdate{Name: "postgresql-16"}, PackageUpdate{Name: "mysql-server-8.0"},
		PackageUpdate{Name: "mysql-community-server-core"}, PackageUpdate{Name: "mysql-common"}, PackageUpdate{Name: "libmysqlclient21"},
		PackageUpdate{Name: "mariadb-server-10.11"}, PackageUpdate{Name: "mariadb-plugin-provider-lz4"}, PackageUpdate{Name: "MariaDB-server"},
		PackageUpdate{Name: "libmariadb3"}, PackageUpdate{Name: "galera-4"}, PackageUpdate{Name: "mariadb-server-11.4", New: true},
		PackageUpdate{Name: "mysql-workbench"}, PackageUpdate{Name: "mssql-server"}, PackageUpdate{Name: "mssql-server-fts"},
		PackageUpdate{Name: "mssql-tools18"}, PackageUpdate{Name: "vim"})
	want := map[string][]string{
		tunnel.EngineMySQL: {"MariaDB-server", "galera-4", "libmariadb3", "libmysqlclient21", "mariadb-plugin-provider-lz4",
			"mariadb-server-10.11", "mysql-common", "mysql-community-server-core", "mysql-server-8.0"},
		tunnel.EngineMSSQL:      {"mssql-server", "mssql-server-fts"},
		tunnel.EngineClickHouse: nil,
	}
	for engine, w := range want {
		if got := clusterPackageUpdates(engine, all); !slices.Equal(got, w) {
			t.Fatalf("%s updates: %v", engine, got)
		}
	}
}

// A rolling upgrade of a primary and a replica: the replica's packages, a
// switchover, the old primary's as a replica, and a switchover back to it.
// Each install is an ordinary package run with the member's own Postgres
// packages, and a major version is refused on a member.
func TestClusterRollingUpgrade(t *testing.T) {
	a, s, h, admin := enrollAPI(t)
	ctx := context.Background()
	pub, key, _ := ed25519.GenerateKey(nil)
	a.Tunnels = &TunnelHub{GrantKey: key}
	f := &clusterAgents{t: t, pub: pub, servers: map[string]*labServer{}}
	a.openAgent = f.open
	poll := upgradePoll
	upgradePoll = 10 * time.Millisecond
	t.Cleanup(func() { upgradePoll = poll })

	pa, pcred := enrolledAsset(t, s, h)
	ra, rcred := enrolledAsset(t, s, h)
	beatWith(t, h, pcred, pa.Hostname, "1.2.0", "")
	beatWith(t, h, rcred, ra.Hostname, "1.2.0", "")
	_, _ = s.pool.Exec(ctx, `UPDATE assets SET address = '10.0.3.10' WHERE id::text = $1`, pa.ID)
	_, _ = s.pool.Exec(ctx, `UPDATE assets SET address = '10.0.3.20' WHERE id::text = $1`, ra.ID)
	if _, err := s.pool.Exec(ctx, `UPDATE agent_credentials SET tunnel_seen_at = now() WHERE lower(hostname) IN (lower($1), lower($2))`,
		pa.Hostname, ra.Hostname); err != nil {
		t.Fatal(err)
	}
	f.servers[pa.Hostname] = &labServer{running: true, lsn: 5000}
	f.servers[ra.Hostname] = &labServer{running: true, recovery: true, receiving: true, lsn: 5000, receive: 5000, sender: "10.0.3.10"}
	primary, err := s.CreateDatabase(ctx, Database{AssetID: pa.ID, Engine: "postgres", Host: "/var/run/postgresql", Port: 5432, Name: "ledger"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	replica, err := s.CreateDatabase(ctx, Database{AssetID: ra.ID, Engine: "postgres", Host: "/var/run/postgresql", Port: 5432, Name: "ledger"}, admin)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := s.CreateReplica(ctx, DatabaseReplica{DatabaseID: primary.ID, AssetID: ra.ID, Name: "r1", ReplicaAddress: "10.0.3.20", Purpose: PurposeFailover,
		PrimaryAddress: "10.0.3.10", RequestedBy: admin, Reason: "reads"})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.pool.Exec(ctx, `UPDATE database_replicas SET state = 'done', replica_database_id = $2::uuid WHERE id = $1::uuid`, rep.ID, replica.ID)
	path := "/api/v1/databases/" + primary.ID + "/cluster"
	if w := do(t, h, http.MethodPost, path, "admin-token", "{}"); w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	a.WatchClusters(ctx, time.Now().UTC())
	f.take()

	plan := func() (steps []UpgradeStep, why string) {
		t.Helper()
		w := do(t, h, http.MethodGet, path+"/upgrade", "admin-token", "")
		var out struct {
			Plan []UpgradeStep `json:"plan"`
			Why  string        `json:"why"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatalf("upgrade view: %d %s", w.Code, w.Body)
		}
		return out.Plan, out.Why
	}
	// No package reports yet: nothing is known to install.
	if _, why := plan(); !strings.Contains(why, "not reported") {
		t.Fatalf("before any report: %q", why)
	}
	now := time.Now().UTC()
	pg := PackageUpdate{Name: "postgresql-16", Installed: "16.4-1", Available: "16.6-1", Security: true}
	lib := PackageUpdate{Name: "libpq5", Installed: "16.4-1", Available: "16.6-1"}
	for host, r := range map[string]*PackageReport{pa.Hostname: pkgReport(now, pg, vim), ra.Hostname: pkgReport(now, pg, lib, openssl)} {
		agent, err := s.AgentHostname(ctx, host)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.recordPackageBeat(ctx, agent, PackageBeat{Supported: true, Report: r}); err != nil {
			t.Fatal(err)
		}
	}
	steps, why := plan()
	if len(steps) != 4 || why != "" || !slices.Equal(steps[0].Packages, []string{"libpq5", "postgresql-16"}) ||
		steps[1].Action != upgradeSwitchover || !slices.Equal(steps[2].Packages, []string{"postgresql-16"}) || steps[3].Action != upgradeSwitchback {
		t.Fatalf("plan: %+v %q", steps, why)
	}

	// A new major version on a member is refused: it would cut off the
	// replica.
	if w := do(t, h, http.MethodPost, "/api/v1/assets/"+pa.ID+"/packages/runs", "admin-token",
		`{"mode":"postgres_upgrade","expect":"16/main:17"}`); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "in a cluster") {
		t.Fatalf("major upgrade of a member: %d %s", w.Code, w.Body)
	}

	// The servers' agents: each run asked for is installed, and the server
	// restarts streaming as it was.
	type install struct{ host, packages string }
	var installed []install
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
			var host string
			var pkgs []string
			err := s.pool.QueryRow(ctx, `UPDATE package_runs SET state = 'done', started_at = now(), finished_at = now()
				 WHERE id = (SELECT id FROM package_runs WHERE state = 'queued' AND lower(asset_hostname) IN (lower($1), lower($2)) LIMIT 1)
				 RETURNING asset_hostname, packages`, pa.Hostname, ra.Hostname).Scan(&host, &pkgs)
			if err == nil {
				installed = append(installed, install{host, strings.Join(pkgs, " ")})
			}
		}
	}()
	defer func() { close(stop); <-done }()

	f.mu.Lock()
	// Both caught up, so each switchover finds its replica has everything.
	f.servers[pa.Hostname].lsn, f.servers[pa.Hostname].receive = 7000, 7000
	f.servers[ra.Hostname].lsn, f.servers[ra.Hostname].receive = 7000, 7000
	f.mu.Unlock()
	w := do(t, h, http.MethodPost, path+"/upgrade", "admin-token", "{}")
	if w.Code != http.StatusAccepted {
		t.Fatalf("upgrade: %d %s", w.Code, w.Body)
	}
	if w := do(t, h, http.MethodPost, path+"/upgrade", "admin-token", "{}"); w.Code != http.StatusConflict {
		t.Fatalf("a second upgrade at once: %d %s", w.Code, w.Body)
	}
	// While it runs the watch does not take it for one a restart left.
	a.WatchClusters(ctx, time.Now().UTC())

	var c DatabaseCluster
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if c, err = s.Cluster(ctx, mustCluster(t, s, primary.ID)); err != nil {
			t.Fatal(err)
		}
		if !c.Upgrade.Running || time.Now().After(deadline) {
			break
		}
	}
	if c.Upgrade.Running || c.Upgrade.Error != "" {
		t.Fatalf("upgrade did not finish cleanly: %+v", c.Upgrade)
	}
	for _, st := range c.Upgrade.Steps {
		if st.State != "done" {
			t.Fatalf("step %+v", st)
		}
	}
	if c.PrimaryDatabaseID != primary.ID || c.State != "healthy" || c.Term != 3 {
		t.Fatalf("after: primary %s state %s term %d", c.PrimaryDatabaseID, c.State, c.Term)
	}
	if len(installed) != 2 || installed[0] != (install{ra.Hostname, "libpq5 postgresql-16"}) || installed[1] != (install{pa.Hostname, "postgresql-16"}) {
		t.Fatalf("installs: %+v", installed)
	}
	ops := strings.Join(f.take(), ",")
	for _, want := range []string{pa.Hostname + " fence", ra.Hostname + " promote", ra.Hostname + " fence", pa.Hostname + " promote"} {
		if !strings.Contains(ops, want) {
			t.Fatalf("steps %s lack %s", ops, want)
		}
	}
	if e := lastAuditOn(t, s, pa.Hostname); e.Action != "db.cluster_upgrade_done" {
		t.Fatalf("audit: %+v", e)
	}

	// One a restart left behind is ended, not resumed.
	c.Upgrade.Running, c.Upgrade.Error = true, ""
	if err := s.saveUpgrade(ctx, c.ID, c.Upgrade); err != nil {
		t.Fatal(err)
	}
	a.WatchClusters(ctx, time.Now().UTC())
	if c, _ = s.Cluster(ctx, c.ID); c.Upgrade.Running || !strings.Contains(c.Upgrade.Error, "restarted") {
		t.Fatalf("abandoned upgrade: %+v", c.Upgrade)
	}
}

func mustCluster(t *testing.T, s *Store, dbID string) string {
	t.Helper()
	c, err := s.ClusterOf(context.Background(), dbID)
	if err != nil {
		t.Fatal(err)
	}
	return c.ID
}
