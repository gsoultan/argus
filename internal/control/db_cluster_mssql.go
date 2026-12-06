package control

import (
	"context"
	"errors"

	"github.com/gsoultan/argus/internal/tunnel"
)

// SQL Server availability groups: being written.

func (a *API) mssqlClusterCandidate(ctx context.Context, db Database) ClusterCandidate {
	return ClusterCandidate{Replicas: []DatabaseReplica{}, Why: "SQL Server clusters are not ready yet"}
}

func mssqlClusterProblem(m ClusterMember, p *tunnel.PGClusterProbe) string { return "" }

func (a *API) mssqlClusterSetup(ctx context.Context, by string, members []ClusterMember) error {
	return errors.New("SQL Server clusters are not ready yet")
}

func (a *API) mssqlRejoin(ctx context.Context, c DatabaseCluster, m ClusterMember, by string) {
	_ = a.store.releaseCluster(ctx, c.ID, "degraded", m.Hostname+" did not rejoin: SQL Server clusters are not ready yet")
}
