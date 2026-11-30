package control

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/gsoultan/nextar/pkg/ha"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The cluster watch: every ClusterWatchInterval, for each cluster not busy
with a change,

 1. probe every member through its agent (in parallel, each bounded)
 2. turn the probes into ballots, Argus's own as the witness among them
 3. renew the primary's lease while a majority sees it, when automatic
    failover is on (and release it when it is off)
 4. ask ha.Decide, then ha.DecideFailback, and act or say why not
*/

const (
	// ClusterWatchInterval is how often clusters are looked at.
	ClusterWatchInterval = 5 * time.Second
	// clusterProbeWait bounds one member's probe.
	clusterProbeWait = 8 * time.Second
	// clusterBusyMax is how long a change may hold a cluster before the
	// watch takes it back, saying so.
	clusterBusyMax = time.Hour
	// witness names Argus among the voters.
	witness = "argus"
)

// RunClusterWatch watches every organization's clusters until ctx ends.
func (a *API) RunClusterWatch(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		err := a.store.ForEachTenant(ctx, func(tctx context.Context, _ *Tenant) {
			a.WatchClusters(tctx, time.Now().UTC())
		})
		if err != nil {
			a.log.Error("cluster watch", "error", err)
		}
	}
}

// WatchClusters looks at every cluster of the organization on ctx once.
func (a *API) WatchClusters(ctx context.Context, now time.Time) {
	ids, err := a.store.clustersToWatch(ctx)
	if err != nil {
		a.log.Error("cluster watch: cannot list clusters", "error", err)
		return
	}
	for _, id := range ids {
		a.watchCluster(ctx, id, now)
	}
}

// clusterProbe is one member's answer, or why there was none.
type clusterProbe struct {
	p   *tunnel.PGClusterProbe
	err string
}

func (a *API) watchCluster(ctx context.Context, id string, now time.Time) {
	c, err := a.store.Cluster(ctx, id)
	if err != nil {
		return
	}
	a.abandonedUpgrade(ctx, c)
	if c.BusySince != nil {
		if now.Sub(*c.BusySince) > clusterBusyMax {
			_ = a.store.releaseCluster(ctx, c.ID, "refused", "a change did not finish within an hour; look at the members before acting")
		}
		return
	}
	probes := a.probeMembers(ctx, c)
	for _, m := range c.Members {
		pr := probes[m.DatabaseID]
		reach, since := memberVote(c, m, pr, now)
		_ = a.store.setMemberProbe(ctx, c.ID, m.DatabaseID, pr.p, pr.err, reach, since, now)
	}
	hc, ballots, reading := clusterBallots(c, probes, now)
	cfg := clusterConfig(c)

	// The lease.
	if prim, ok := c.primary(); ok {
		pp := probes[prim.DatabaseID].p
		switch {
		case c.AutoFailover:
			if until, ok := a.renewLease(ctx, c, prim, hc, ballots, now); ok {
				reading.LeaseUntil = &until
				hc.Lease.Until = until
			}
		case pp != nil && pp.LeaseTerm > 0 && !pp.Fenced:
			// Off: nothing will be promoted without a person, so nothing
			// needs to stop by itself.
			_, _ = a.clusterStep(ctx, "system", prim.db, tunnel.GrantCluster{Op: tunnel.ClusterRelease})
		}
	}

	d := ha.Decide(hc, ballots, cfg, now)
	reading.State, reading.Reason = "healthy", ""
	switch d.Action {
	case ha.Stay:
		reading.State, reading.Reason = clusterHealth(c, probes)
		a.closeAlerts(ctx, "cluster-down:"+c.ID, "The primary is back")
	case ha.Wait:
		reading.State, reading.Reason = "waiting", d.Reason
	case ha.Refuse:
		reading.State, reading.Reason = "refused", d.Reason
		a.clusterDownAlert(ctx, c, d.Reason)
	case ha.Promote:
		why := ""
		switch {
		case !c.AutoFailover:
			why = fmt.Sprintf("the primary is down and Argus would promote %s, but automatic failover is off: fail over from the console", d.Candidate)
		case c.LeaseUntil == nil && !fencedByVoters(ballots):
			why = "the primary is down, but it never held a lease, so Argus cannot know it stopped writing; fail over from the console once it is off"
		}
		if why != "" {
			reading.State, reading.Reason = "refused", why
			a.clusterDownAlert(ctx, c, why)
			break
		}
		reading.State, reading.Reason = "waiting", d.Reason
		_ = a.store.setClusterReading(ctx, c.ID, reading, now)
		why = fmt.Sprintf("%s (%s may be lost)", d.Reason, bytesWords(int64(d.LostBytes)))
		// Claimed here, so the next round sees it busy.
		if ok, err := a.store.claimCluster(ctx, c.ID, "failing_over", why); err == nil && ok {
			go func() { _ = a.failover(context.WithoutCancel(ctx), c, d.Candidate, "system", why, false) }()
		}
		return
	}
	_ = a.store.setClusterReading(ctx, c.ID, reading, now)

	if reading.State == "healthy" && c.AutoFailback {
		fd := ha.DecideFailback(hc, ballots, cfg, failbackWindow(c.FailbackWindow), now)
		if fd.Action == ha.Switchover {
			old, _ := c.primary()
			cand, found := c.member(fd.Candidate)
			why := "failback: " + fd.Reason
			if found && cand.Role == "replica" {
				if ok, err := a.store.claimCluster(ctx, c.ID, "switching", why); err == nil && ok {
					go func() { _ = a.switchover(context.WithoutCancel(ctx), c, old, cand, "system", why) }()
				}
			}
		}
	}
}

// probeMembers asks every member's agent at once.
func (a *API) probeMembers(ctx context.Context, c DatabaseCluster) map[string]clusterProbe {
	out := make(map[string]clusterProbe, len(c.Members))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, m := range c.Members {
		wg.Go(func() {
			pctx, cancel := context.WithTimeout(ctx, clusterProbeWait)
			defer cancel()
			p, err := a.clusterStep(pctx, "system", m.db, tunnel.GrantCluster{Op: tunnel.ClusterProbe})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				out[m.DatabaseID] = clusterProbe{err: err.Error()}
				return
			}
			out[m.DatabaseID] = clusterProbe{p: p}
		})
	}
	wg.Wait()
	return out
}

// clusterStep runs one step on a member's server.
func (a *API) clusterStep(ctx context.Context, by string, db Database, g tunnel.GrantCluster) (*tunnel.PGClusterProbe, error) {
	if !db.TunnelConnected {
		return nil, fmt.Errorf("the agent on %s is not connected", db.Hostname)
	}
	res, err := a.replicaJob(ctx, by, db, tunnel.GrantBackup{Job: tunnel.BackupJobCluster, Cluster: &g, Reason: "cluster " + g.Op}, nil)
	if err != nil {
		return nil, err
	}
	if !res.OK {
		return res.Cluster, fmt.Errorf("%s", res.Error)
	}
	if res.Cluster == nil {
		return nil, fmt.Errorf("the agent on %s did not say how the server is", db.Hostname)
	}
	return res.Cluster, nil
}

// memberVote is whether m's agent sees the primary, and since when not.
func memberVote(c DatabaseCluster, m ClusterMember, pr clusterProbe, now time.Time) (bool, *time.Time) {
	reach := false
	if p := pr.p; p != nil {
		if m.DatabaseID == c.PrimaryDatabaseID {
			reach = p.Running && !p.InRecovery && !p.Fenced
		} else {
			reach = p.Running && p.Receiving
		}
	}
	if reach {
		return true, nil
	}
	if m.DownSince != nil {
		return false, m.DownSince
	}
	return false, &now
}

// clusterBallots is the cluster as ha sees it, and every ballot cast now.
func clusterBallots(c DatabaseCluster, probes map[string]clusterProbe, now time.Time) (ha.Cluster, []ha.Ballot, clusterReading) {
	prim, _ := c.primary()
	hc := ha.Cluster{Voters: []string{witness}, Primary: prim.Name, Term: uint64(c.Term), PrimaryLSN: uint64(max(c.PrimaryLSN, 0))}
	if c.LeaseUntil != nil {
		hc.Lease = ha.Lease{Holder: prim.Name, Term: uint64(c.Term), Until: *c.LeaseUntil}
	}
	reading := clusterReading{WitnessReachable: c.WitnessReachable, WitnessDownSince: c.WitnessDownSince, PrimaryLSN: c.PrimaryLSN}
	replicas := map[string]uint64{}
	var ballots []ha.Ballot
	for _, m := range c.Members {
		priority := m.Priority
		if m.Role != "replica" {
			// Fenced or rejoining: it has no history to be promoted with.
			priority = -1
		}
		hc.Members = append(hc.Members, ha.Member{ID: m.Name, Priority: priority, Preferred: m.Preferred})
		hc.Voters = append(hc.Voters, m.Name)
		pr := probes[m.DatabaseID]
		if pr.p == nil {
			continue // its agent said nothing: no ballot
		}
		reach, since := memberVote(c, m, pr, now)
		b := ha.Ballot{Voter: m.Name, Term: uint64(c.Term), At: now, PrimaryReachable: reach}
		if since != nil {
			b.DownSince = *since
		}
		if m.DatabaseID != c.PrimaryDatabaseID && pr.p.Running && m.Role == "replica" {
			b.Replicas = map[string]uint64{m.Name: pr.p.LSN}
			replicas[m.Name] = pr.p.LSN
		}
		if m.DatabaseID == c.PrimaryDatabaseID && pr.p.Running && !pr.p.InRecovery {
			reading.PrimaryLSN = max(reading.PrimaryLSN, int64(pr.p.LSN))
			hc.PrimaryLSN = uint64(reading.PrimaryLSN)
		}
		ballots = append(ballots, b)
	}
	// Argus's own: it reaches the primary when the agent there answers and
	// its Postgres runs as the primary. A fence the agent there reports
	// for this term is confirmed: it keeps that server down.
	pp := probes[prim.DatabaseID].p
	w := ha.Ballot{Voter: witness, Term: uint64(c.Term), At: now, Replicas: replicas}
	w.PrimaryReachable = pp != nil && pp.Running && !pp.InRecovery && !pp.Fenced
	w.Fenced = pp != nil && pp.Fenced && pp.FencedTerm >= uint64(c.Term)
	if w.PrimaryReachable {
		reading.WitnessReachable, reading.WitnessDownSince = true, nil
	} else {
		if reading.WitnessDownSince == nil || reading.WitnessReachable {
			reading.WitnessDownSince = &now
		}
		reading.WitnessReachable = false
		w.DownSince = *reading.WitnessDownSince
	}
	ballots = append(ballots, w)
	return hc, ballots, reading
}

func fencedByVoters(ballots []ha.Ballot) bool {
	for _, b := range ballots {
		if b.Fenced {
			return true
		}
	}
	return false
}

func clusterConfig(c DatabaseCluster) ha.Config {
	return ha.Config{FailoverAfter: time.Duration(c.FailoverAfterS) * time.Second, MaxLagBytes: uint64(max(c.MaxLagBytes, 0))}.WithDefaults()
}

// leaseFor is how long a renewal grants: two failover periods, so one
// missed round does not fence a healthy primary.
func leaseFor(c DatabaseCluster) time.Duration {
	return 2 * time.Duration(c.FailoverAfterS) * time.Second
}

// renewLease grants the primary its lease again when a majority sees it and
// half of it is used, and says until when the agent confirmed it.
func (a *API) renewLease(ctx context.Context, c DatabaseCluster, prim ClusterMember, hc ha.Cluster, ballots []ha.Ballot, now time.Time) (time.Time, bool) {
	if c.LeaseUntil != nil && c.LeaseUntil.Sub(now) > leaseFor(c)/2 {
		return time.Time{}, false
	}
	acks := 0
	cfg := clusterConfig(c)
	for _, b := range ballots {
		if b.PrimaryReachable && b.Term == hc.Term && now.Sub(b.At) <= cfg.BallotMaxAge {
			acks++
		}
	}
	l := hc.Lease
	if l.Holder == "" {
		l = ha.Lease{Holder: hc.Primary, Term: hc.Term}
	}
	renewed := l.Renew(now, leaseFor(c), acks, len(hc.Voters))
	if !renewed.Until.After(l.Until) {
		return time.Time{}, false
	}
	lctx, cancel := context.WithTimeout(ctx, clusterProbeWait)
	defer cancel()
	if _, err := a.clusterStep(lctx, "system", prim.db, tunnel.GrantCluster{Op: tunnel.ClusterLease, Term: hc.Term,
		LeaseUntil: renewed.Until}); err != nil {
		a.log.Warn("cluster: lease not renewed", "cluster", c.ID, "error", err)
		return time.Time{}, false
	}
	return renewed.Until, true
}

// clusterHealth words a cluster with nothing to decide.
func clusterHealth(c DatabaseCluster, probes map[string]clusterProbe) (string, string) {
	var issues []string
	for _, m := range c.Members {
		pr := probes[m.DatabaseID]
		switch {
		case pr.p == nil:
			issues = append(issues, m.Hostname+": "+pr.err)
		case m.Role == "fenced":
			issues = append(issues, m.Hostname+" is fenced and must rejoin")
		case m.DatabaseID == c.PrimaryDatabaseID && pr.p.Fenced:
			issues = append(issues, m.Hostname+" fenced itself: "+pr.p.FenceReason)
		case m.DatabaseID != c.PrimaryDatabaseID && !pr.p.Receiving:
			issues = append(issues, m.Hostname+" is not streaming")
		}
	}
	if len(issues) == 0 {
		return "healthy", ""
	}
	return "degraded", strings.Join(issues, "; ")
}

func (a *API) clusterDownAlert(ctx context.Context, c DatabaseCluster, why string) {
	prim, _ := c.primary()
	a.raiseAlert(ctx, ConsoleAlert{Kind: AlertBackup, Severity: "critical", Audience: AudienceAdmins,
		Title: fmt.Sprintf("The primary of the %s cluster on %s is down", prim.DBName, prim.Hostname), Detail: why,
		Link: "/databases/" + prim.DatabaseID, Subject: "cluster-down:" + c.ID})
}

// failbackWindow reads "HH:MM-HH:MM" (UTC); empty is all day.
func failbackWindow(s string) ha.Window {
	all := ha.Window{Start: 0, End: 24 * time.Hour}
	from, to, ok := strings.Cut(s, "-")
	if !ok {
		return all
	}
	parse := func(v string) (time.Duration, bool) {
		t, err := time.Parse("15:04", v)
		if err != nil {
			return 0, false
		}
		return time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute, true
	}
	f, ok1 := parse(from)
	e, ok2 := parse(to)
	if !ok1 || !ok2 {
		return all
	}
	return ha.Window{Start: f, End: e}
}
