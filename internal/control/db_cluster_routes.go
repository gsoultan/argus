package control

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
	GET    /api/v1/databases/{id}/cluster             the cluster the database is in, or what making one needs
	POST   /api/v1/databases/{id}/cluster             make one of a primary and its replicas
	PUT    /api/v1/databases/{id}/cluster             its settings
	DELETE /api/v1/databases/{id}/cluster             stop treating them as a cluster
	POST   /api/v1/databases/{id}/cluster/switchover  {"to": member}
	POST   /api/v1/databases/{id}/cluster/failover    {"to": member, "confirm": true}
	POST   /api/v1/databases/{id}/cluster/rejoin      {"member": member}
	POST   /api/v1/databases/{id}/cluster/start       start a primary that fenced itself

Reading is for anyone who may read the database; every change is DBA work.
*/

// ClusterCandidate is what making a cluster of a database needs, when it is
// in none.
type ClusterCandidate struct {
	Eligible bool `json:"eligible"`
	// Why not, in words.
	Why      string            `json:"why,omitempty"`
	Replicas []DatabaseReplica `json:"replicas"`
}

// GET: the cluster, or {"cluster": null, "candidate": ...}.
func (a *API) getCluster(w http.ResponseWriter, r *http.Request, _ string, db Database, _ string) {
	ctx := r.Context()
	c, err := a.store.ClusterOf(ctx, db.ID)
	if err == nil {
		writeJSON(w, http.StatusOK, map[string]any{"cluster": c})
		return
	}
	cand := a.clusterCandidate(ctx, db)
	writeJSON(w, http.StatusOK, map[string]any{"cluster": nil, "candidate": cand})
}

func (a *API) clusterCandidate(ctx context.Context, db Database) ClusterCandidate {
	switch db.Engine {
	case tunnel.EngineMySQL:
		return a.myClusterCandidate(ctx, db)
	case tunnel.EngineMSSQL:
		return a.mssqlClusterCandidate(ctx, db)
	}
	out := ClusterCandidate{Replicas: []DatabaseReplica{}}
	var isReplica bool
	_ = a.store.db(ctx).QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM database_replicas WHERE replica_database_id = $1::uuid AND state = 'done')`,
		db.ID).Scan(&isReplica)
	if isReplica {
		out.Why = "this is a replica; make the cluster from its primary"
		return out
	}
	reps, err := a.store.Replicas(ctx, db.ID)
	if err != nil {
		out.Why = err.Error()
		return out
	}
	standbys := 0
	for _, rep := range reps {
		if rep.State != "done" || rep.ReplicaDatabaseID == nil {
			continue
		}
		// A standby is never promoted: only failover nodes are members.
		if rep.Purpose != PurposeFailover {
			standbys++
			continue
		}
		out.Replicas = append(out.Replicas, rep)
	}
	if len(out.Replicas) == 0 {
		out.Why = "a cluster needs at least one failover node; add one under Replication first"
		if standbys > 0 {
			out.Why = "a cluster needs at least one failover node; add one under Replication, or switch a standby there to failover"
		}
		return out
	}
	out.Eligible = true
	return out
}

// POST: make the cluster.
func (a *API) postCluster(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	c, code, err := a.makeCluster(r.Context(), email, db)
	if err != nil {
		if code == http.StatusInternalServerError {
			a.fail(w, "cluster", err)
			return
		}
		writeErr(w, code, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"cluster": c})
}

// makeCluster makes a cluster of db and its failover replicas. A refusal
// comes with the status to answer it with.
func (a *API) makeCluster(ctx context.Context, email string, db Database) (DatabaseCluster, int, error) {
	if _, err := a.store.ClusterOf(ctx, db.ID); err == nil {
		return DatabaseCluster{}, http.StatusConflict, errors.New("this database is in a cluster already")
	}
	cand := a.clusterCandidate(ctx, db)
	if !cand.Eligible {
		return DatabaseCluster{}, http.StatusConflict, errors.New(cand.Why)
	}
	asset, err := a.store.AssetByID(ctx, db.AssetID)
	if err != nil {
		return DatabaseCluster{}, http.StatusInternalServerError, err
	}
	// The primary's address as its replicas reach it.
	addr := cand.Replicas[0].PrimaryAddress
	if _, err := netip.ParseAddr(addr); err != nil {
		addr = asset.Address
	}
	if _, err := netip.ParseAddr(addr); err != nil {
		return DatabaseCluster{}, http.StatusConflict, errors.New("Argus does not know " + db.Hostname + "'s IP address, which a former primary rejoins with")
	}
	taken := map[string]bool{}
	for _, rep := range cand.Replicas {
		taken[rep.Name] = true
	}
	members := []ClusterMember{{DatabaseID: db.ID, Name: clusterMemberName(db.Hostname, taken), Address: addr, Role: "primary", Preferred: true, db: db}}
	for _, rep := range cand.Replicas {
		rdb, err := a.store.Database(ctx, *rep.ReplicaDatabaseID)
		if err != nil {
			return DatabaseCluster{}, http.StatusInternalServerError, err
		}
		members = append(members, ClusterMember{DatabaseID: rdb.ID, Name: rep.Name, Address: rep.ReplicaAddress, Role: "replica", db: rdb})
	}
	// Every member must answer, and be able to do each step.
	var problems []string
	for _, m := range members {
		if why := a.memberProblem(ctx, email, m); why != "" {
			problems = append(problems, why)
		}
	}
	if len(problems) > 0 {
		return DatabaseCluster{}, http.StatusConflict, errors.New("not yet: " + strings.Join(problems, "; "))
	}
	var setup error
	switch db.Engine {
	case tunnel.EngineMySQL:
		setup = a.myClusterAccounts(ctx, email, members)
	case tunnel.EngineMSSQL:
		setup = a.mssqlClusterSetup(ctx, email, members)
	}
	if setup != nil {
		return DatabaseCluster{}, http.StatusConflict, errors.New("not yet: " + setup.Error())
	}
	id, err := a.store.createCluster(ctx, db.ID, email, members)
	if err != nil {
		return DatabaseCluster{}, http.StatusInternalServerError, err
	}
	names := make([]string, 0, len(members)-1)
	for _, m := range members[1:] {
		names = append(names, m.db.Hostname)
	}
	a.auditDB(ctx, "db.cluster_created", "notice", email, db.Hostname,
		fmt.Sprintf("Made %s on %s a cluster with its replicas on %s. Automatic failover is off until it is turned on.",
			db.Name, db.Hostname, strings.Join(names, ", ")))
	c, err := a.store.Cluster(ctx, id)
	if err != nil {
		return c, http.StatusInternalServerError, err
	}
	return c, http.StatusCreated, nil
}

// memberProblem probes m through its agent and says why it cannot be a
// member, or "".
func (a *API) memberProblem(ctx context.Context, email string, m ClusterMember) string {
	p, err := a.clusterStep(ctx, email, m.db, tunnel.GrantCluster{Op: tunnel.ClusterProbe})
	if err != nil {
		return m.db.Hostname + ": " + err.Error()
	}
	return clusterProblem(m, p)
}

// PUT: settings.
func (a *API) putCluster(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	ctx := r.Context()
	c, err := a.store.ClusterOf(ctx, db.ID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	var in ClusterSettings
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := checkClusterSettings(c, in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.store.setClusterSettings(ctx, c, in); err != nil {
		a.fail(w, "cluster", err)
		return
	}
	a.auditDB(ctx, "db.cluster_settings", "notice", email, db.Hostname, clusterSettingsText(c, in))
	c, _ = a.store.Cluster(ctx, c.ID)
	writeJSON(w, http.StatusOK, map[string]any{"cluster": c})
}

func checkClusterSettings(c DatabaseCluster, in ClusterSettings) error {
	if in.FailoverAfterS != nil && (*in.FailoverAfterS < 10 || *in.FailoverAfterS > 240) {
		return errors.New("fail over after between 10 and 240 seconds")
	}
	if in.MaxLagBytes != nil && *in.MaxLagBytes < 0 {
		return errors.New("the most a replica may be behind cannot be negative")
	}
	if in.FailbackWindow != nil && *in.FailbackWindow != "" {
		from, to, ok := strings.Cut(*in.FailbackWindow, "-")
		if !ok || !validHHMM(from) || !validHHMM(to) {
			return errors.New("give the failback window as HH:MM-HH:MM, in UTC")
		}
	}
	if in.Preferred != nil && *in.Preferred != "" {
		if _, ok := c.member(*in.Preferred); !ok {
			return errors.New("no member called " + *in.Preferred)
		}
	}
	for name, p := range in.Priorities {
		if _, ok := c.member(name); !ok {
			return errors.New("no member called " + name)
		}
		if p < -1 || p > 100 {
			return errors.New("a priority is between -1 (never promoted automatically) and 100")
		}
	}
	if in.AutoFailback != nil && *in.AutoFailback {
		pref := in.Preferred
		has := pref != nil && *pref != ""
		for _, m := range c.Members {
			has = has || (pref == nil && m.Preferred)
		}
		if !has {
			return errors.New("failing back needs a preferred member to go back to")
		}
	}
	return nil
}

func validHHMM(s string) bool {
	if len(s) != 5 || s[2] != ':' {
		return false
	}
	h, m := (int(s[0]-'0'))*10+int(s[1]-'0'), (int(s[3]-'0'))*10+int(s[4]-'0')
	return s[0] >= '0' && s[0] <= '2' && s[1] >= '0' && s[1] <= '9' && s[3] >= '0' && s[3] <= '5' && s[4] >= '0' && s[4] <= '9' && h < 24 && m < 60
}

func clusterSettingsText(c DatabaseCluster, in ClusterSettings) string {
	var parts []string
	if in.AutoFailover != nil {
		parts = append(parts, fmt.Sprintf("automatic failover %s", onOff(*in.AutoFailover)))
	}
	if in.FailoverAfterS != nil {
		parts = append(parts, fmt.Sprintf("fail over after %d s", *in.FailoverAfterS))
	}
	if in.MaxLagBytes != nil {
		parts = append(parts, "promote only within "+bytesWords(*in.MaxLagBytes))
	}
	if in.AutoFailback != nil {
		parts = append(parts, fmt.Sprintf("automatic failback %s", onOff(*in.AutoFailback)))
	}
	if in.FailbackWindow != nil {
		w := *in.FailbackWindow
		if w == "" {
			w = "any time"
		}
		parts = append(parts, "failback window "+w)
	}
	if in.Preferred != nil {
		parts = append(parts, "preferred "+*in.Preferred)
	}
	for n, p := range in.Priorities {
		parts = append(parts, fmt.Sprintf("%s priority %d", n, p))
	}
	prim, _ := c.primary()
	return "Changed the " + prim.DBName + " cluster: " + strings.Join(parts, ", ") + "."
}

// DELETE: the members go on as a primary and replicas; Argus stops
// deciding for them, and releases the primary's lease.
func (a *API) deleteCluster(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	ctx := r.Context()
	c, err := a.store.ClusterOf(ctx, db.ID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if c.BusySince != nil {
		writeErr(w, http.StatusConflict, errClusterBusy.Error())
		return
	}
	var left []string
	for _, m := range c.Members {
		p, err := a.clusterStep(ctx, email, m.db, tunnel.GrantCluster{Op: tunnel.ClusterRelease})
		if err == nil && p != nil && strings.Contains(p.Done, "stays stopped") {
			left = append(left, m.Hostname)
		}
	}
	if err := a.store.deleteCluster(ctx, c.ID); err != nil {
		a.fail(w, "cluster", err)
		return
	}
	msg := fmt.Sprintf("Stopped treating %s as a cluster; its servers go on as they are.", db.Name)
	if len(left) > 0 {
		msg += " Still stopped, as fenced: " + strings.Join(left, ", ") + "."
	}
	a.auditDB(ctx, "db.cluster_removed", "notice", email, db.Hostname, msg)
	writeJSON(w, http.StatusOK, map[string]any{"cluster": nil, "stopped": left})
}

// POST switchover.
func (a *API) postClusterSwitchover(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	c, ok := a.clusterFor(w, r, db)
	if !ok {
		return
	}
	var in struct {
		To string `json:"to"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	m, found := c.member(in.To)
	if !found || m.Role != "replica" || m.DatabaseID == c.PrimaryDatabaseID {
		writeErr(w, http.StatusBadRequest, "switch over to one of the cluster's replicas")
		return
	}
	old, _ := c.primary()
	why := "asked by " + email
	ok, err := a.store.claimCluster(r.Context(), c.ID, "switching", why)
	if err != nil || !ok {
		writeErr(w, http.StatusConflict, errClusterBusy.Error())
		return
	}
	go func() { _ = a.switchover(context.WithoutCancel(r.Context()), c, old, m, email, why) }()
	writeJSON(w, http.StatusAccepted, map[string]any{"switching": m.Name})
}

// POST failover: a person promotes a replica of a primary that is down.
func (a *API) postClusterFailover(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	c, ok := a.clusterFor(w, r, db)
	if !ok {
		return
	}
	var in struct {
		To      string `json:"to"`
		Confirm bool   `json:"confirm"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	m, found := c.member(in.To)
	if !found || m.Role != "replica" || m.DatabaseID == c.PrimaryDatabaseID {
		writeErr(w, http.StatusBadRequest, "fail over to one of the cluster's replicas")
		return
	}
	if !in.Confirm {
		writeErr(w, http.StatusBadRequest, "confirm that the primary is down and that what the replica has not received may be lost")
		return
	}
	if err := a.runFailover(r.Context(), c, m.Name, email, "asked by "+email, true); err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	c, _ = a.store.Cluster(r.Context(), c.ID)
	writeJSON(w, http.StatusOK, map[string]any{"cluster": c})
}

// POST rejoin.
func (a *API) postClusterRejoin(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	c, ok := a.clusterFor(w, r, db)
	if !ok {
		return
	}
	var in struct {
		Member string `json:"member"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	m, found := c.member(in.Member)
	if !found {
		writeErr(w, http.StatusBadRequest, "no such member")
		return
	}
	if err := a.runRejoin(r.Context(), c, m, email); err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"rejoining": m.Name})
}

// POST start.
func (a *API) postClusterStart(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	c, ok := a.clusterFor(w, r, db)
	if !ok {
		return
	}
	if err := a.runStart(r.Context(), c, email); err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	c, _ = a.store.Cluster(r.Context(), c.ID)
	writeJSON(w, http.StatusOK, map[string]any{"cluster": c})
}

func (a *API) clusterFor(w http.ResponseWriter, r *http.Request, db Database) (DatabaseCluster, bool) {
	c, err := a.store.ClusterOf(r.Context(), db.ID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return c, false
	}
	if c.BusySince != nil {
		writeErr(w, http.StatusConflict, errClusterBusy.Error())
		return c, false
	}
	return c, true
}
