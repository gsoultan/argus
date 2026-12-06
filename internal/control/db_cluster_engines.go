package control

import (
	"context"
	"fmt"
	"net/netip"
	"strings"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
What a cluster does differently on each engine. The voting, the lease, the
terms and the order of a failover or a switchover are the same everywhere
(db_cluster_run.go); the agent carries out each step in its engine's way.

Postgres     members are replicas Argus made (db_replica.go), each with a
             slot and a pg_hba.conf line on the primary; a former primary
             rejoins through the replica machinery, copied afresh if it
             cannot follow as it is.
MySQL and    members are servers Argus knows that already replicate from the
MariaDB      primary by GTID. Making the cluster gives every member a
             replication account of its own (its password stays on its
             server; the primary gets only a verifier) and points each
             replica at the primary with it, so a failover needs nothing
             new on the new primary. A former primary rejoins by following
             the new one, refused when it holds transactions the new primary
             never got. Positions are transaction counts, not bytes.
SQL Server   availability groups (db_cluster_mssql.go).
*/

// clusterEngines are the engines whose databases can be clustered.
var clusterEngines = []string{tunnel.EnginePostgres, tunnel.EngineMySQL, tunnel.EngineMSSQL}

// clusterServer is what a person calls the member's server software.
func clusterServer(db Database) string {
	switch db.Engine {
	case tunnel.EngineMySQL:
		return "MySQL"
	case tunnel.EngineMSSQL:
		return "SQL Server"
	}
	return "Postgres"
}

// clusterProblem is why m, as probe p reads it, cannot be in a cluster
// with the role it is given; empty when it can.
func clusterProblem(m ClusterMember, p *tunnel.PGClusterProbe) string {
	h, server := m.db.Hostname, clusterServer(m.db)
	switch {
	case !p.Running:
		return h + "'s " + server + " does not answer"
	case p.Unit == "":
		return h + "'s " + server + " is not run by a systemd service, so Argus could not stop it to fence it"
	case m.Role == "primary" && p.InRecovery:
		return h + " is not a primary"
	case m.Role == "replica" && !p.InRecovery:
		return h + " is not a replica any more"
	}
	switch m.db.Engine {
	case tunnel.EngineMySQL:
		mariadb := p.Engine == "mariadb"
		switch {
		case mariadb && p.VersionNum < 100500:
			return fmt.Sprintf("%s runs MariaDB %d.%d; a cluster needs 10.5 or later", h, p.VersionNum/10000, p.VersionNum/100%100)
		case !mariadb && p.VersionNum < 80000:
			return fmt.Sprintf("%s runs MySQL %d.%d; a cluster needs 8.0 or later", h, p.VersionNum/10000, p.VersionNum/100%100)
		case !p.GTID && mariadb:
			return h + " replicates by binary log position; switch it to GTID (CHANGE MASTER TO MASTER_USE_GTID = slave_pos) first"
		case !p.GTID:
			return h + " does not replicate by GTID; turn on gtid_mode and SOURCE_AUTO_POSITION first"
		}
	case tunnel.EngineMSSQL:
		return mssqlClusterProblem(m, p)
	default:
		if p.VersionNum < 130000 {
			return fmt.Sprintf("%s runs Postgres %d; a cluster needs 13 or later", h, p.VersionNum/10000)
		}
	}
	return ""
}

// myClusterAccount is a member's replication account name.
func myClusterAccount(member string) string {
	n := strings.ReplaceAll(member, "-", "_")
	if len(n) > 21 {
		n = n[:21]
	}
	return "argus_repl_" + n
}

// myClusterCandidate finds the servers Argus knows that replicate from db's
// server by GTID: other MySQL entries, one per server, whose replication
// source is db's server.
func (a *API) myClusterCandidate(ctx context.Context, db Database) ClusterCandidate {
	out := ClusterCandidate{Replicas: []DatabaseReplica{}}
	prim, err := a.store.AssetByID(ctx, db.AssetID)
	if err != nil {
		out.Why = err.Error()
		return out
	}
	p, err := a.clusterStep(ctx, "system", db, tunnel.GrantCluster{Op: tunnel.ClusterProbe})
	switch {
	case err != nil:
		out.Why = err.Error()
		return out
	case p.InRecovery:
		out.Why = "this server replicates from " + p.SenderHost + "; make the cluster from its primary"
		return out
	}
	names := map[string]bool{strings.ToLower(db.Hostname): true, strings.ToLower(prim.Address): true}
	all, err := a.store.Databases(ctx, "")
	if err != nil {
		out.Why = err.Error()
		return out
	}
	seen := map[string]bool{}
	taken := map[string]bool{}
	for _, d := range all {
		key := d.AssetID + fmt.Sprint(d.Port)
		if d.Engine != tunnel.EngineMySQL || d.AssetID == db.AssetID || !d.TunnelConnected || seen[key] {
			continue
		}
		rp, err := a.clusterStep(ctx, "system", d, tunnel.GrantCluster{Op: tunnel.ClusterProbe})
		if err != nil || !rp.InRecovery || rp.SenderPort != db.Port || !names[strings.ToLower(rp.SenderHost)] {
			continue
		}
		seen[key] = true
		asset, err := a.store.AssetByID(ctx, d.AssetID)
		if err != nil {
			continue
		}
		id := d.ID
		name := clusterMemberName(d.Hostname, taken)
		taken[name] = true
		primAddr := rp.SenderHost
		if _, err := netip.ParseAddr(primAddr); err != nil {
			primAddr = prim.Address
		}
		out.Replicas = append(out.Replicas, DatabaseReplica{DatabaseID: db.ID, DBName: d.Name, AssetID: d.AssetID, Hostname: d.Hostname,
			Name: name, ReplicaAddress: asset.Address, PrimaryAddress: primAddr, State: "done", ReplicaDatabaseID: &id})
	}
	if len(out.Replicas) == 0 {
		out.Why = "a cluster needs at least one replica that Argus knows and that replicates from this server by GTID; add its server as a database first"
		return out
	}
	out.Eligible = true
	return out
}

// myClusterAccounts gives every member its replication account on the
// primary and points each replica at the primary with its own, so that any
// member can follow any other after a failover.
func (a *API) myClusterAccounts(ctx context.Context, by string, members []ClusterMember) error {
	prim := members[0]
	for _, m := range members {
		acct := myClusterAccount(m.Name)
		p, err := a.clusterStep(ctx, by, m.db, tunnel.GrantCluster{Op: tunnel.ClusterAccount, Account: acct})
		if err != nil {
			return fmt.Errorf("%s's replication account: %w", m.db.Hostname, err)
		}
		if _, err := a.clusterStep(ctx, by, prim.db, tunnel.GrantCluster{Op: tunnel.ClusterGrant, Account: acct, Verifier: p.Verifier}); err != nil {
			return fmt.Errorf("making %s's account on %s: %w", m.db.Hostname, prim.db.Hostname, err)
		}
	}
	for _, m := range members[1:] {
		if _, err := a.clusterStep(ctx, by, m.db, tunnel.GrantCluster{Op: tunnel.ClusterFollow, PrimaryHost: prim.Address, PrimaryPort: prim.db.Port}); err != nil {
			return fmt.Errorf("pointing %s at %s with its own account: %w", m.db.Hostname, prim.db.Hostname, err)
		}
	}
	return nil
}

// myRejoin makes the fenced former primary m follow the cluster's primary.
func (a *API) myRejoin(ctx context.Context, c DatabaseCluster, m ClusterMember, by string) {
	a.rejoinByStep(ctx, c, m, by, myClusterAccount(m.Name))
}

// rejoinByStep is a rejoin the member's agent does in one step, given
// what the primary holds (MySQL's transactions, where SQL Server's log
// began), so it can refuse when the member holds what the primary lacks.
func (a *API) rejoinByStep(ctx context.Context, c DatabaseCluster, m ClusterMember, by, account string) {
	prim, _ := c.primary()
	done := func(state, reason string) { _ = a.store.releaseCluster(ctx, c.ID, state, reason) }
	pp, err := a.clusterStep(ctx, by, prim.db, tunnel.GrantCluster{Op: tunnel.ClusterProbe})
	if err != nil {
		done("degraded", m.Hostname+" did not rejoin: reading "+prim.Hostname+": "+err.Error())
		return
	}
	if pp.Executed == "" {
		done("degraded", m.Hostname+" did not rejoin: "+prim.Hostname+" does not say what it holds, so nothing shows "+
			m.Hostname+" holds nothing more; rejoin it by hand")
		return
	}
	_ = a.store.setMemberRole(ctx, c.ID, m.DatabaseID, "rejoining")
	if _, err := a.clusterStep(ctx, by, m.db, tunnel.GrantCluster{Op: tunnel.ClusterRejoin, Term: uint64(c.Term), Account: account,
		PrimaryHost: prim.Address, PrimaryPort: prim.db.Port, PrimaryExecuted: pp.Executed}); err != nil {
		_ = a.store.setMemberRole(ctx, c.ID, m.DatabaseID, "fenced")
		a.auditDB(ctx, "db.cluster_rejoin_failed", "warning", by, m.Hostname, m.Hostname+" did not rejoin: "+err.Error())
		done("degraded", m.Hostname+" did not rejoin: "+err.Error())
		return
	}
	_ = a.store.setMemberRole(ctx, c.ID, m.DatabaseID, "replica")
	a.auditDB(ctx, "db.cluster_rejoined", "notice", by, m.Hostname, m.Hostname+" rejoined as a replica of "+prim.Hostname)
	done("healthy", m.Hostname+" rejoined as a replica of "+prim.Hostname)
}
