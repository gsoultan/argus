package control

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The changes a cluster goes through. Each claims the cluster first, so only
one runs, and records every step in the audit log.

	failover    fence the primary (stop it), promote the replica, point the
	            other replicas at it, give it the old primary's access. The
	            old primary is left fenced until it rejoins.
	switchover  the same, planned: the primary stops cleanly first and the
	            replica must have everything it wrote before it is promoted,
	            so nothing is lost; the old primary then rejoins at once.
	rejoin      a fenced former primary becomes a replica of the new one.
	start       a primary that fenced itself, in a term in which nothing was
	            promoted, is started again.
*/

// errClusterBusy is a cluster already in the middle of a change.
var errClusterBusy = errors.New("the cluster is in the middle of another change; wait for it to finish")

// switchoverCatchUp bounds the wait for the replica to have everything.
const switchoverCatchUp = 30 * time.Second

// runFailover promotes to in place of the primary. confirmed is a person
// who said the old primary is down and losing what it had is acceptable;
// without it, an old primary that cannot be fenced stops the failover
// unless the decision already allowed for it.
func (a *API) runFailover(ctx context.Context, c DatabaseCluster, to, by, why string, confirmed bool) error {
	ok, err := a.store.claimCluster(ctx, c.ID, "failing_over", why)
	if err != nil {
		return err
	}
	if !ok {
		return errClusterBusy
	}
	return a.failover(ctx, c, to, by, why, confirmed)
}

// failover is runFailover on a cluster already claimed.
func (a *API) failover(ctx context.Context, c DatabaseCluster, to, by, why string, confirmed bool) error {
	old, _ := c.primary()
	cand, found := c.member(to)
	if !found || cand.DatabaseID == old.DatabaseID {
		_ = a.store.releaseCluster(ctx, c.ID, "refused", "no such replica to fail over to: "+to)
		return errors.New("no such replica in this cluster: " + to)
	}
	a.auditDB(ctx, "db.cluster_failover_started", "warning", by, cand.Hostname,
		fmt.Sprintf("Failing over %s from %s to %s (term %d): %s", old.DBName, old.Hostname, cand.Hostname, c.Term+1, why))

	_, fenceErr := a.clusterStep(ctx, by, old.db, tunnel.GrantCluster{Op: tunnel.ClusterFence, Term: uint64(c.Term)})
	if fenceErr != nil {
		a.auditDB(ctx, "db.cluster_fence_failed", "warning", by, old.Hostname,
			fmt.Sprintf("Could not stop %s's %s before the failover: %v", old.Hostname, clusterServer(old.db), fenceErr))
		if by != "system" && !confirmed {
			_ = a.store.releaseCluster(ctx, c.ID, "refused", "Argus could not stop "+old.Hostname+": "+fenceErr.Error())
			return fmt.Errorf("Argus could not stop %s (%v); make sure it is down, then confirm", old.Hostname, fenceErr)
		}
	}
	if err := a.promote(ctx, c, old, cand, by, fenceErr == nil); err != nil {
		return err
	}
	_ = a.store.releaseCluster(ctx, c.ID, "degraded", fmt.Sprintf("failed over to %s in term %d; %s is fenced and must rejoin", cand.Hostname, c.Term+1, old.Hostname))
	a.raiseAlert(ctx, ConsoleAlert{Kind: AlertBackup, Severity: "warning", Audience: AudienceAdmins,
		Title:  fmt.Sprintf("%s failed over from %s to %s", old.DBName, old.Hostname, cand.Hostname),
		Detail: why + ". " + old.Hostname + " is stopped; rejoin it as a replica from the cluster page.",
		Link:   "/databases/" + cand.DatabaseID, Subject: "cluster-failover:" + c.ID})
	a.closeAlerts(ctx, "cluster-down:"+c.ID, "Failed over to "+cand.Hostname)
	return nil
}

// promote makes cand the primary in a new term: the step, the rows, the
// lease, the other replicas, the access. A promotion that fails starts the
// old primary again when Argus had stopped it.
func (a *API) promote(ctx context.Context, c DatabaseCluster, old, cand ClusterMember, by string, oldStopped bool) error {
	term := c.Term + 1
	if _, err := a.clusterStep(ctx, by, cand.db, tunnel.GrantCluster{Op: tunnel.ClusterPromote, Term: uint64(term)}); err != nil {
		reason := fmt.Sprintf("promoting %s failed: %v", cand.Hostname, err)
		if oldStopped {
			if _, serr := a.clusterStep(ctx, by, old.db, tunnel.GrantCluster{Op: tunnel.ClusterStart, Term: uint64(c.Term)}); serr == nil {
				reason += "; " + old.Hostname + " was started again and is still the primary"
			} else {
				reason += "; starting " + old.Hostname + " again failed too: " + serr.Error()
			}
		}
		_ = a.store.releaseCluster(ctx, c.ID, "refused", reason)
		a.auditDB(ctx, "db.cluster_failover_failed", "warning", by, cand.Hostname, reason)
		a.clusterDownAlert(ctx, c, reason)
		return errors.New(reason)
	}
	if err := a.store.promoted(ctx, c, old, cand, term); err != nil {
		a.log.Error("cluster: recording a promotion failed", "cluster", c.ID, "error", err)
	}
	if c.AutoFailover {
		until := time.Now().Add(leaseFor(c))
		if _, err := a.clusterStep(ctx, by, cand.db, tunnel.GrantCluster{Op: tunnel.ClusterLease, Term: uint64(term), LeaseUntil: until}); err == nil {
			_, _ = a.store.db(ctx).Exec(ctx, `UPDATE database_clusters SET lease_until = $2 WHERE id = $1::uuid`, c.ID, until)
		}
	}
	var followed []string
	for _, m := range c.Members {
		if m.DatabaseID == old.DatabaseID || m.DatabaseID == cand.DatabaseID || m.Role != "replica" {
			continue
		}
		if err := a.follow(ctx, cand, m, by); err != nil {
			a.auditDB(ctx, "db.cluster_follow_failed", "warning", by, m.Hostname,
				fmt.Sprintf("%s could not be pointed at the new primary %s: %v", m.Hostname, cand.Hostname, err))
			continue
		}
		followed = append(followed, m.Hostname)
	}
	given := a.copyAccessAs(ctx, old.DatabaseID, cand.db, by, func(l string) string { return l })
	msg := fmt.Sprintf("%s's %s is the primary of %s in term %d, in place of %s.", cand.Hostname, clusterServer(cand.db), cand.DBName, term, old.Hostname)
	if len(followed) > 0 {
		msg += " Streaming from it now: " + strings.Join(followed, ", ") + "."
	}
	if len(given) > 0 {
		msg += " It took " + old.Hostname + "'s access: " + strings.Join(given, ", ") + "."
	}
	a.auditDB(ctx, "db.cluster_promoted", "warning", by, cand.Hostname, msg)
	return nil
}

// follow points replica m at the new primary p: its slot and its line in
// pg_hba.conf there, then its connection.
func (a *API) follow(ctx context.Context, p, m ClusterMember, by string) error {
	if m.db.Engine == tunnel.EngineMySQL || m.db.Engine == tunnel.EngineMSSQL {
		// Their accounts are on every member already (or, on SQL Server,
		// the availability group's endpoints): only the pointing is left.
		_, err := a.clusterStep(ctx, by, m.db, tunnel.GrantCluster{Op: tunnel.ClusterFollow, PrimaryHost: p.Address, PrimaryPort: p.Port})
		return err
	}
	slot := tunnel.PGReplica{Name: m.Name}.Slot()
	if _, err := a.clusterStep(ctx, by, p.db, tunnel.GrantCluster{Op: tunnel.ClusterSlot, Slot: slot}); err != nil {
		return fmt.Errorf("its slot on %s: %w", p.Hostname, err)
	}
	if err := a.primaryOp(ctx, DatabaseReplica{Name: m.Name, ReplicaAddress: m.Address, RequestedBy: by}, p.db, tunnel.ReplicaAllow, "", nil); err != nil {
		return fmt.Errorf("letting it in on %s: %w", p.Hostname, err)
	}
	_, err := a.clusterStep(ctx, by, m.db, tunnel.GrantCluster{Op: tunnel.ClusterFollow, PrimaryHost: p.Address, PrimaryPort: p.Port, Slot: slot})
	return err
}

// runSwitchover moves the primary to to without losing anything.
func (a *API) runSwitchover(ctx context.Context, c DatabaseCluster, to, by, why string) error {
	old, _ := c.primary()
	cand, found := c.member(to)
	if !found || cand.DatabaseID == old.DatabaseID || cand.Role != "replica" {
		return errors.New("switch over to a replica of this cluster")
	}
	ok, err := a.store.claimCluster(ctx, c.ID, "switching", why)
	if err != nil {
		return err
	}
	if !ok {
		return errClusterBusy
	}
	return a.switchover(ctx, c, old, cand, by, why)
}

// switchover is runSwitchover on a cluster already claimed.
func (a *API) switchover(ctx context.Context, c DatabaseCluster, old, cand ClusterMember, by, why string) error {
	fail := func(reason string) error {
		_ = a.store.releaseCluster(ctx, c.ID, "degraded", reason)
		a.auditDB(ctx, "db.cluster_switchover_failed", "warning", by, cand.Hostname, reason)
		return errors.New(reason)
	}
	before, err := a.clusterStep(ctx, by, old.db, tunnel.GrantCluster{Op: tunnel.ClusterProbe})
	if err != nil || !before.Running || before.InRecovery {
		return fail("the primary " + old.Hostname + " must be running to switch over from it")
	}
	if p, err := a.clusterStep(ctx, by, cand.db, tunnel.GrantCluster{Op: tunnel.ClusterProbe}); err != nil || !p.Receiving {
		return fail(cand.Hostname + " must be streaming to switch over to it")
	}
	a.auditDB(ctx, "db.cluster_switchover_started", "notice", by, cand.Hostname,
		fmt.Sprintf("Switching %s over from %s to %s: %s", old.DBName, old.Hostname, cand.Hostname, why))
	if _, err := a.clusterStep(ctx, by, old.db, tunnel.GrantCluster{Op: tunnel.ClusterFence, Term: uint64(c.Term)}); err != nil {
		return fail("stopping " + old.Hostname + " failed: " + err.Error())
	}
	// The replica must have all the old primary wrote, up to its shutdown.
	caught := false
	for deadline := time.Now().Add(switchoverCatchUp); time.Now().Before(deadline); time.Sleep(time.Second) {
		if p, err := a.clusterStep(ctx, by, cand.db, tunnel.GrantCluster{Op: tunnel.ClusterProbe}); err == nil && p.ReceiveLSN >= before.LSN {
			caught = true
			break
		}
	}
	if !caught {
		reason := cand.Hostname + " did not catch up with " + old.Hostname + " in time; nothing was promoted"
		if _, err := a.clusterStep(ctx, by, old.db, tunnel.GrantCluster{Op: tunnel.ClusterStart, Term: uint64(c.Term)}); err != nil {
			reason += ", and starting " + old.Hostname + " again failed: " + err.Error()
		} else {
			reason += ", and " + old.Hostname + " is running again as the primary"
		}
		return fail(reason)
	}
	if err := a.promote(ctx, c, old, cand, by, true); err != nil {
		return err
	}
	// Rejoin the old primary straight away: it stopped cleanly, so it
	// follows as it is.
	// The cluster stays claimed through it.
	nc, err := a.store.Cluster(ctx, c.ID)
	m, ok := nc.member(old.DatabaseID)
	if err != nil || !ok {
		_ = a.store.releaseCluster(ctx, c.ID, "degraded", "switched over to "+cand.Hostname+"; "+old.Hostname+" must rejoin")
		return nil
	}
	_, _ = a.store.db(ctx).Exec(ctx, `UPDATE database_clusters SET state = 'rejoining', reason = $2 WHERE id = $1::uuid`,
		c.ID, "switched over to "+cand.Hostname+"; "+old.Hostname+" is rejoining as a replica")
	a.rejoin(ctx, nc, m, by)
	return nil
}

// runRejoin makes the fenced member m a replica of the primary.
func (a *API) runRejoin(ctx context.Context, c DatabaseCluster, m ClusterMember, by string) error {
	if m.Role != "fenced" {
		return errors.New(m.Hostname + " is not a fenced former primary")
	}
	ok, err := a.store.claimCluster(ctx, c.ID, "rejoining", m.Hostname+" is rejoining as a replica")
	if err != nil {
		return err
	}
	if !ok {
		return errClusterBusy
	}
	go a.rejoin(context.WithoutCancel(ctx), c, m, by)
	return nil
}

// rejoin runs a claimed rejoin to its end, through the replica machinery.
func (a *API) rejoin(ctx context.Context, c DatabaseCluster, m ClusterMember, by string) {
	switch m.db.Engine {
	case tunnel.EngineMySQL:
		a.myRejoin(ctx, c, m, by)
		return
	case tunnel.EngineMSSQL:
		a.mssqlRejoin(ctx, c, m, by)
		return
	}
	prim, _ := c.primary()
	done := func(state, reason string) {
		_ = a.store.releaseCluster(ctx, c.ID, state, reason)
	}
	if _, err := a.store.db(ctx).Exec(ctx, `DELETE FROM database_replicas WHERE database_id = $1::uuid AND name = $2
		AND state IN ('promoted', 'failed', 'cancelled', 'denied')`, prim.DatabaseID, m.Name); err != nil {
		done("degraded", "rejoining "+m.Hostname+": "+err.Error())
		return
	}
	rep, err := a.store.CreateReplica(ctx, DatabaseReplica{DatabaseID: prim.DatabaseID, AssetID: m.AssetID, Name: m.Name,
		ReplicaAddress: m.Address, PrimaryAddress: prim.Address, RequestedBy: by, Reason: "rejoin after the primary moved to " + prim.Hostname,
		Purpose: PurposeFailover})
	if err != nil {
		done("degraded", "rejoining "+m.Hostname+": "+err.Error())
		return
	}
	if _, err := a.store.db(ctx).Exec(ctx, `UPDATE database_replicas SET rejoin = true, replica_database_id = $2::uuid WHERE id = $1::uuid`,
		rep.ID, m.DatabaseID); err != nil {
		done("degraded", "rejoining "+m.Hostname+": "+err.Error())
		return
	}
	_ = a.store.setMemberRole(ctx, c.ID, m.DatabaseID, "rejoining")
	rep, _ = a.store.Replica(ctx, rep.ID)
	a.RunReplica(ctx, rep)
	rep, _ = a.store.Replica(ctx, rep.ID)
	if rep.State != "done" {
		_ = a.store.setMemberRole(ctx, c.ID, m.DatabaseID, "fenced")
		done("degraded", m.Hostname+" did not rejoin: "+rep.Error)
		return
	}
	_ = a.store.setMemberRole(ctx, c.ID, m.DatabaseID, "replica")
	done("healthy", m.Hostname+" rejoined as a replica of "+prim.Hostname)
}

// runStart starts a primary that fenced itself, when nothing was promoted.
func (a *API) runStart(ctx context.Context, c DatabaseCluster, by string) error {
	prim, _ := c.primary()
	ok, err := a.store.claimCluster(ctx, c.ID, "switching", "starting "+prim.Hostname+" again")
	if err != nil {
		return err
	}
	if !ok {
		return errClusterBusy
	}
	_, err = a.clusterStep(ctx, by, prim.db, tunnel.GrantCluster{Op: tunnel.ClusterStart, Term: uint64(c.Term)})
	if err != nil {
		_ = a.store.releaseCluster(ctx, c.ID, "refused", "starting "+prim.Hostname+" failed: "+err.Error())
		return err
	}
	a.auditDB(ctx, "db.cluster_started", "notice", by, prim.Hostname,
		fmt.Sprintf("Started %s's %s again as the primary of %s in term %d, after it fenced itself.", prim.Hostname, clusterServer(prim.db), prim.DBName, c.Term))
	_ = a.store.releaseCluster(ctx, c.ID, "healthy", prim.Hostname+" was started again")
	return nil
}
