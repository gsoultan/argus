package control

import (
	"context"
	"fmt"
	"strings"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
SQL Server clusters are availability groups that nothing else fails over:
CLUSTER_TYPE = NONE. (A WSFC or EXTERNAL group has Windows Server Failover
Clustering or Pacemaker for that, and two managers would fight.) Argus does
not make the group, whose endpoints and certificates are the administrator's
choice; it takes one that runs, with the database in it on every replica it
knows as a database entry, and runs its failovers: the agent's steps are in
mscluster.go. A failover moves the whole group, every database in it.

The members need no setup: a NONE group's replicas already connect to
whichever is primary. A former primary rejoins as a secondary, refused when
it committed past where the new primary's log went its own way.
*/

// mssqlClusterCandidate finds the other replicas of db's availability
// group that Argus knows: SQL Server entries for the same database whose
// server is a secondary of the same group.
func (a *API) mssqlClusterCandidate(ctx context.Context, db Database) ClusterCandidate {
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
	case p.Group == "":
		out.Why = db.Name + " is not in an availability group; a SQL Server cluster is an availability group with CLUSTER_TYPE = NONE"
		return out
	case p.ClusterType != "NONE":
		out.Why = "availability group " + p.Group + " is CLUSTER_TYPE = " + p.ClusterType + ", so its cluster manager fails it over; Argus runs only NONE groups"
		return out
	case p.InRecovery:
		out.Why = "this server is a secondary of availability group " + p.Group + "; make the cluster from its primary, " + p.SenderHost
		return out
	}
	all, err := a.store.Databases(ctx, "")
	if err != nil {
		out.Why = err.Error()
		return out
	}
	seen, taken := map[string]bool{}, map[string]bool{}
	for _, d := range all {
		key := d.AssetID + fmt.Sprint(d.Port)
		if d.Engine != tunnel.EngineMSSQL || d.AssetID == db.AssetID || !d.TunnelConnected || seen[key] || !strings.EqualFold(d.Name, db.Name) {
			continue
		}
		rp, err := a.clusterStep(ctx, "system", d, tunnel.GrantCluster{Op: tunnel.ClusterProbe})
		if err != nil || !rp.InRecovery || rp.Group != p.Group {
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
		out.Replicas = append(out.Replicas, DatabaseReplica{DatabaseID: db.ID, DBName: d.Name, AssetID: d.AssetID, Hostname: d.Hostname,
			Name: name, ReplicaAddress: asset.Address, PrimaryAddress: prim.Address, State: "done", ReplicaDatabaseID: &id})
	}
	if len(out.Replicas) == 0 {
		out.Why = "a cluster needs at least one other replica of availability group " + p.Group +
			" that Argus knows; add " + db.Name + " on its server as a database first"
		return out
	}
	out.Eligible = true
	return out
}

// mssqlClusterProblem is why m cannot be in a SQL Server cluster.
func mssqlClusterProblem(m ClusterMember, p *tunnel.PGClusterProbe) string {
	h := m.db.Hostname
	switch {
	case p.VersionNum < 140000:
		return h + " runs a SQL Server older than 2017, which has no CLUSTER_TYPE = NONE availability groups"
	case p.Group == "":
		return h + "'s " + m.db.Name + " is not in an availability group"
	case p.ClusterType != "NONE":
		return h + "'s availability group " + p.Group + " is CLUSTER_TYPE = " + p.ClusterType + "; its cluster manager fails it over, not Argus"
	}
	return ""
}

// mssqlClusterSetup checks every member is a replica of the primary's
// group; there is nothing to make.
func (a *API) mssqlClusterSetup(ctx context.Context, by string, members []ClusterMember) error {
	var group string
	for i, m := range members {
		p, err := a.clusterStep(ctx, by, m.db, tunnel.GrantCluster{Op: tunnel.ClusterProbe})
		if err != nil {
			return fmt.Errorf("%s: %w", m.db.Hostname, err)
		}
		if i == 0 {
			group = p.Group
			continue
		}
		if p.Group != group {
			return fmt.Errorf("%s is in availability group %q, not %s's %q", m.db.Hostname, p.Group, members[0].db.Hostname, group)
		}
	}
	return nil
}

// mssqlRejoin makes the fenced former primary m a secondary again.
func (a *API) mssqlRejoin(ctx context.Context, c DatabaseCluster, m ClusterMember, by string) {
	a.rejoinByStep(ctx, c, m, by, "")
}
