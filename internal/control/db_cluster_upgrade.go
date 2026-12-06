package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
A rolling upgrade installs the server package updates a cluster's members
have waiting, one member at a time, so the database keeps taking writes
throughout:

 1. every replica, least preferred first;
 2. a switchover to the most preferred replica, which is already upgraded;
 3. the old primary, now a replica;
 4. a switchover back, when the old primary is the preferred member.

Each install is an ordinary package run ("selected", the member's own
server packages and nothing else, clusterPackages), so the approval policy, the run's log
and its audit are the ones a person gets on the server's Updates tab. A
member must stream again before the next one starts, and the primary is
never upgraded while it is the primary. Anything unexpected stops the
upgrade where it is: what was done stays done, and the cluster is as healthy
as its members are.

A major version is not this. pg_upgradecluster rewrites the data directory
and every replica would have to be copied again, so a postgres_upgrade run
is refused on a server in a cluster. On MySQL, MariaDB and SQL Server a new
major version is a new package, which the upgrade never installs.
*/

// ClusterUpgrade is a rolling upgrade and how far it got.
type ClusterUpgrade struct {
	Running    bool          `json:"running"`
	StartedBy  string        `json:"startedBy,omitempty"`
	StartedAt  *time.Time    `json:"startedAt,omitempty"`
	FinishedAt *time.Time    `json:"finishedAt,omitempty"`
	Error      string        `json:"error,omitempty"`
	Steps      []UpgradeStep `json:"steps,omitempty"`
}

// UpgradeStep is one step of a rolling upgrade.
type UpgradeStep struct {
	// Action is upgrade, switchover or switchback.
	Action   string   `json:"action"`
	Member   string   `json:"member"`
	Hostname string   `json:"hostname"`
	Packages []string `json:"packages,omitempty"`
	RunID    string   `json:"runId,omitempty"`
	// State is waiting, running, done, failed or skipped.
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
}

const (
	upgradeInstall    = "upgrade"
	upgradeSwitchover = "switchover"
	upgradeSwitchback = "switchback"
)

// How long the upgrade waits. Variables so a test can shorten them.
var (
	upgradePoll = 2 * time.Second
	// A run waits for approval, a turn in its batch and apt itself.
	upgradeRunWait = 4 * time.Hour
	// A member restarted by its packages must stream again within this.
	upgradeSettle = 5 * time.Minute
)

// clusterPackages is, by engine, the packages of a member's server
// software and its client libraries that a rolling upgrade installs:
//
//	Postgres    postgresql-16, postgresql-client-16, postgresql-common,
//	            libpq5; postgresql16-server on RPM systems
//	MySQL       mysql-server-8.0, mysql-community-server, mysql-common,
//	            libmysqlclient21; MariaDB's mariadb-server-10.11,
//	            mariadb-plugin-*, MariaDB-server (its own repository),
//	            libmariadb3 and galera-4
//	SQL Server  mssql-server and its mssql-server-* add-ons
var clusterPackages = map[string]*regexp.Regexp{
	tunnel.EnginePostgres: regexp.MustCompile(`^(postgresql[0-9]*(-[a-z0-9.+-]+)?|libpq[0-9]*(-dev)?)$`),
	tunnel.EngineMySQL: regexp.MustCompile(`^(mysql-(server|client|common|community|router|libs)[a-z0-9.+-]*|libmysqlclient[0-9]+|` +
		`(mariadb|MariaDB)-[A-Za-z0-9.+-]+|libmariadb[0-9]*|galera(-[0-9]+)?)$`),
	tunnel.EngineMSSQL: regexp.MustCompile(`^mssql-server(-[a-z0-9.+-]+)?$`),
}

// clusterPackageUpdates is the packages of engine's server that r has an
// update waiting for. A package the update would newly install, such as a
// new major version, is left to the package manager to pull in.
func clusterPackageUpdates(engine string, r *PackageReport) []string {
	re, ok := clusterPackages[engine]
	if r == nil || !ok {
		return nil
	}
	var out []string
	for _, u := range r.Updates {
		if !u.New && re.MatchString(u.Name) {
			out = append(out, u.Name)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// server is what a person calls the cluster's server software.
func (c DatabaseCluster) server() string {
	prim, _ := c.primary()
	return clusterServer(prim.db)
}

// upgradePlan is the steps of a rolling upgrade of c, given each member's
// waiting server updates by member name, or why there is none to make.
func upgradePlan(c DatabaseCluster, updates map[string][]string) ([]UpgradeStep, error) {
	prim, ok := c.primary()
	if !ok {
		return nil, errors.New("the cluster has no primary")
	}
	var replicas []ClusterMember
	for _, m := range c.Members {
		if m.DatabaseID == prim.DatabaseID {
			continue
		}
		if m.Role != "replica" {
			return nil, fmt.Errorf("%s is %s; every member must be a replica or the primary", m.Hostname, m.Role)
		}
		replicas = append(replicas, m)
	}
	// Least preferred first: the one a failover would pick goes last
	// among the replicas, so the best candidate is the newest software.
	slices.SortStableFunc(replicas, func(x, y ClusterMember) int {
		if x.Preferred != y.Preferred {
			if x.Preferred {
				return 1
			}
			return -1
		}
		if x.Priority != y.Priority {
			return x.Priority - y.Priority
		}
		return strings.Compare(x.Name, y.Name)
	})
	var steps []UpgradeStep
	work := false
	for _, m := range replicas {
		s := UpgradeStep{Action: upgradeInstall, Member: m.Name, Hostname: m.Hostname, Packages: updates[m.Name], State: "waiting"}
		if len(s.Packages) == 0 {
			s.State, s.Detail = "skipped", "no "+c.server()+" updates waiting"
		} else {
			work = true
		}
		steps = append(steps, s)
	}
	if pkgs := updates[prim.Name]; len(pkgs) > 0 {
		if len(replicas) == 0 {
			return nil, errors.New("a cluster with no replica cannot be upgraded without stopping its primary")
		}
		to := replicas[len(replicas)-1]
		work = true
		steps = append(steps,
			UpgradeStep{Action: upgradeSwitchover, Member: to.Name, Hostname: to.Hostname, State: "waiting",
				Detail: "so " + prim.Hostname + " is upgraded as a replica"},
			UpgradeStep{Action: upgradeInstall, Member: prim.Name, Hostname: prim.Hostname, Packages: pkgs, State: "waiting"})
		if prim.Preferred {
			steps = append(steps, UpgradeStep{Action: upgradeSwitchback, Member: prim.Name, Hostname: prim.Hostname,
				State: "waiting", Detail: "back to the preferred member"})
		}
	}
	if !work {
		return nil, errors.New("every member's " + c.server() + " packages are up to date")
	}
	return steps, nil
}

// clusterUpdates is each member's waiting server updates, by name, from
// the package reports their agents sent.
func (a *API) clusterUpdates(ctx context.Context, c DatabaseCluster) (map[string][]string, error) {
	out := map[string][]string{}
	for _, m := range c.Members {
		t, err := a.memberPackages(ctx, m)
		if err != nil {
			return nil, err
		}
		if !t.view.Supported || !t.view.Reported || !t.view.Enrolled {
			why := t.view.Reason
			if why == "" {
				why = "its agent has not reported its packages yet"
			}
			return nil, fmt.Errorf("%s: %s", m.Hostname, why)
		}
		if why := unfinishedRefusal(t.view.Report); why != "" {
			return nil, fmt.Errorf("%s: %s", m.Hostname, why)
		}
		out[m.Name] = clusterPackageUpdates(m.db.Engine, t.view.Report)
	}
	return out, nil
}

func (a *API) memberPackages(ctx context.Context, m ClusterMember) (packageTarget, error) {
	asset, err := a.store.AssetByID(ctx, m.AssetID)
	if err != nil {
		return packageTarget{}, fmt.Errorf("%s: %w", m.Hostname, err)
	}
	return a.packagesFor(ctx, asset)
}

// startUpgrade records u on the cluster if no upgrade or other change is
// running there.
func (s *Store) startUpgrade(ctx context.Context, id string, u ClusterUpgrade) (bool, error) {
	b, err := json.Marshal(u)
	if err != nil {
		return false, err
	}
	tag, err := s.db(ctx).Exec(ctx, `UPDATE database_clusters SET upgrade = $2::jsonb
		 WHERE id = $1::uuid AND busy_since IS NULL AND NOT coalesce((upgrade->>'running')::boolean, false)`, id, b)
	return err == nil && tag.RowsAffected() == 1, err
}

func (s *Store) saveUpgrade(ctx context.Context, id string, u ClusterUpgrade) error {
	b, err := json.Marshal(u)
	if err != nil {
		return err
	}
	_, err = s.db(ctx).Exec(ctx, `UPDATE database_clusters SET upgrade = $2::jsonb WHERE id = $1::uuid`, id, b)
	return err
}

// beginUpgrade plans and starts a rolling upgrade of c, returning the plan.
// The steps run on their own; the cluster's page follows them.
func (a *API) beginUpgrade(ctx context.Context, c DatabaseCluster, by string) (ClusterUpgrade, error) {
	if c.BusySince != nil || c.Upgrade.Running {
		return ClusterUpgrade{}, errClusterBusy
	}
	if c.State != "healthy" {
		return ClusterUpgrade{}, errors.New("upgrade a healthy cluster: it is " + c.State + " (" + c.Reason + ")")
	}
	for _, m := range c.Members {
		if !m.Connected {
			return ClusterUpgrade{}, errors.New("the agent on " + m.Hostname + " is not connected")
		}
	}
	updates, err := a.clusterUpdates(ctx, c)
	if err != nil {
		return ClusterUpgrade{}, err
	}
	steps, err := upgradePlan(c, updates)
	if err != nil {
		return ClusterUpgrade{}, err
	}
	now := time.Now().UTC()
	u := ClusterUpgrade{Running: true, StartedBy: by, StartedAt: &now, Steps: steps}
	// Ours before it is recorded, so the watch never takes it for one a
	// restart left behind.
	if _, taken := a.upgrading.LoadOrStore(c.ID, true); taken {
		return u, errClusterBusy
	}
	ok, err := a.store.startUpgrade(ctx, c.ID, u)
	if err != nil || !ok {
		a.upgrading.Delete(c.ID)
		if err == nil {
			err = errClusterBusy
		}
		return u, err
	}
	prim, _ := c.primary()
	a.auditDB(ctx, "db.cluster_upgrade_started", "notice", by, prim.Hostname,
		fmt.Sprintf("Started a rolling upgrade of %s's %s packages: %s.", prim.DBName, c.server(), upgradeText(steps)))
	return u, nil
}

// upgradeText is the plan in words, for the audit log.
func upgradeText(steps []UpgradeStep) string {
	var parts []string
	for _, s := range steps {
		switch {
		case s.State == "skipped":
		case s.Action == upgradeInstall:
			parts = append(parts, "install "+strings.Join(s.Packages, ", ")+" on "+s.Hostname)
		default:
			parts = append(parts, "switch over to "+s.Hostname)
		}
	}
	return strings.Join(parts, ", then ")
}

// runUpgrade carries out the cluster's recorded upgrade, step by step.
func (a *API) runUpgrade(ctx context.Context, id, by string) {
	defer a.upgrading.Delete(id)
	c, err := a.store.Cluster(ctx, id)
	if err != nil {
		return
	}
	u := c.Upgrade
	finish := func(why string) {
		now := time.Now().UTC()
		u.Running, u.FinishedAt, u.Error = false, &now, why
		_ = a.store.saveUpgrade(ctx, id, u)
		prim, _ := c.primary()
		if why != "" {
			a.auditDB(ctx, "db.cluster_upgrade_failed", "warning", by, prim.Hostname,
				fmt.Sprintf("The rolling upgrade of %s stopped: %s", prim.DBName, why))
			return
		}
		a.auditDB(ctx, "db.cluster_upgrade_done", "notice", by, prim.Hostname,
			fmt.Sprintf("Finished the rolling upgrade of %s's %s packages; %s is the primary.", prim.DBName, c.server(), prim.Hostname))
	}
	for i := range u.Steps {
		s := &u.Steps[i]
		if s.State != "waiting" {
			continue
		}
		s.State = "running"
		_ = a.store.saveUpgrade(ctx, id, u)
		var err error
		c, err = a.store.Cluster(ctx, id)
		if err == nil {
			err = a.upgradeStep(ctx, c, s, by, func() { _ = a.store.saveUpgrade(ctx, id, u) })
		}
		if err != nil {
			s.State, s.Detail = "failed", err.Error()
			c, _ = a.store.Cluster(ctx, id)
			finish(s.Hostname + ": " + err.Error())
			return
		}
		s.State = "done"
		_ = a.store.saveUpgrade(ctx, id, u)
	}
	c, _ = a.store.Cluster(ctx, id)
	finish("")
}

// upgradeStep runs one step; saved records a change in s as it goes.
func (a *API) upgradeStep(ctx context.Context, c DatabaseCluster, s *UpgradeStep, by string, saved func()) error {
	m, ok := c.member(s.Member)
	if !ok {
		return errors.New("is no longer in the cluster")
	}
	if c.BusySince != nil || c.State != "healthy" {
		return errors.New("the cluster is " + c.State + " (" + c.Reason + "); the upgrade does not go on from there")
	}
	if s.Action != upgradeInstall {
		return a.upgradeSwitch(ctx, c, m, by)
	}
	if m.DatabaseID == c.PrimaryDatabaseID {
		return errors.New("is the primary; it is upgraded only as a replica")
	}
	t, err := a.memberPackages(ctx, m)
	if err != nil {
		return err
	}
	dr := directRuns{}
	n := a.newManualRun(ctx, t, runRequest{Mode: "selected", Packages: s.Packages, Reboot: "never"}, by, dr)
	runs, err := a.store.CreatePackageRuns(ctx, []newRun{n})
	if err != nil {
		return fmt.Errorf("asking for the install: %w", err)
	}
	a.recordDirectPackageRuns(ctx, dr, by, runs)
	s.RunID = runs[0].ID
	if runs[0].State == RunAwaitingApproval {
		s.Detail = "waiting for another admin to approve the install"
	}
	saved()
	a.auditDB(ctx, "db.cluster_upgrade_install", "notice", by, m.Hostname,
		fmt.Sprintf("Installing %s on %s, a replica of %s (run %s).", strings.Join(s.Packages, ", "), m.Hostname, m.DBName, s.RunID))
	run, err := a.waitRun(ctx, s.RunID)
	if err != nil {
		return err
	}
	if run.State != RunDone {
		why := run.Message
		if why == "" {
			why = "the install ended " + run.State
		}
		return errors.New(why)
	}
	s.Detail = ""
	saved()
	return a.waitStreaming(ctx, m, by)
}

// upgradeSwitch switches the primary over to m, as the upgrade's own step.
func (a *API) upgradeSwitch(ctx context.Context, c DatabaseCluster, m ClusterMember, by string) error {
	old, _ := c.primary()
	if old.DatabaseID == m.DatabaseID {
		return nil
	}
	why := "the rolling upgrade started by " + by
	ok, err := a.store.claimCluster(ctx, c.ID, "switching", why)
	if err != nil {
		return err
	}
	if !ok {
		return errClusterBusy
	}
	if err := a.switchover(ctx, c, old, m, by, why); err != nil {
		return err
	}
	nc, err := a.store.Cluster(ctx, c.ID)
	if err != nil {
		return err
	}
	if nc.PrimaryDatabaseID != m.DatabaseID {
		return errors.New("did not become the primary")
	}
	if back, ok := nc.member(old.DatabaseID); !ok || back.Role != "replica" {
		return errors.New("became the primary, but " + old.Hostname + " did not rejoin as a replica")
	}
	return nil
}

// waitRun waits for a package run to end.
func (a *API) waitRun(ctx context.Context, id string) (PackageRun, error) {
	deadline := time.Now().Add(upgradeRunWait)
	for {
		run, err := a.store.PackageRunByID(ctx, id)
		if err != nil {
			return run, err
		}
		if runFinished(run.State) {
			return run, nil
		}
		if time.Now().After(deadline) {
			return run, fmt.Errorf("the install (run %s) did not finish within %s", id, upgradeRunWait)
		}
		select {
		case <-ctx.Done():
			return run, ctx.Err()
		case <-time.After(upgradePoll):
		}
	}
}

// waitStreaming waits for the replica m to stream from its primary again.
func (a *API) waitStreaming(ctx context.Context, m ClusterMember, by string) error {
	deadline := time.Now().Add(upgradeSettle)
	for {
		p, err := a.clusterStep(ctx, by, m.db, tunnel.GrantCluster{Op: tunnel.ClusterProbe})
		if err == nil && p.Running && p.InRecovery && p.Receiving {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("installed, but it is not streaming again after %s", upgradeSettle)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(upgradePoll):
		}
	}
}

// abandonedUpgrade ends an upgrade the cluster says is running but this
// process is not running: the control plane restarted in the middle of it.
// The install a step asked for may still be going; it is the server's own
// run and finishes or fails there.
func (a *API) abandonedUpgrade(ctx context.Context, c DatabaseCluster) {
	if !c.Upgrade.Running {
		return
	}
	if _, ours := a.upgrading.Load(c.ID); ours {
		return
	}
	u := c.Upgrade
	now := time.Now().UTC()
	u.Running, u.FinishedAt = false, &now
	u.Error = "the control plane restarted during the upgrade; start it again to finish the members left"
	for i := range u.Steps {
		if u.Steps[i].State == "running" {
			u.Steps[i].State = "failed"
		}
	}
	_ = a.store.saveUpgrade(ctx, c.ID, u)
}

// clusterMemberAsset reports whether a Postgres on the asset is in a cluster.
func (s *Store) clusterMemberAsset(ctx context.Context, assetID string) (bool, error) {
	var in bool
	err := s.db(ctx).QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM database_cluster_members m
		JOIN databases d ON d.id = m.database_id WHERE d.asset_id = $1::uuid AND d.engine = $2)`, assetID, tunnel.EnginePostgres).Scan(&in)
	return in, err
}

// clusterAllows refuses a major Postgres upgrade of a server in a cluster:
// it rewrites the data directory, and every replica would stop following.
func (a *API) clusterAllows(w http.ResponseWriter, r *http.Request, asset Asset, in runRequest) bool {
	if in.Mode != PackagesPostgresUpgrade {
		return true
	}
	in2, err := a.store.clusterMemberAsset(r.Context(), asset.ID)
	if err != nil {
		a.fail(w, "cluster", err)
		return false
	}
	if in2 {
		writeErr(w, http.StatusConflict, asset.Hostname+"'s Postgres is in a cluster: a new major version would stop "+
			"its replicas following it. Remove the cluster first, upgrade, then make the replicas again.")
		return false
	}
	return true
}

// GET upgrade: what a rolling upgrade would do now, and the latest one.
func (a *API) getClusterUpgrade(w http.ResponseWriter, r *http.Request, _ string, db Database, _ string) {
	c, err := a.store.ClusterOf(r.Context(), db.ID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	out := map[string]any{"upgrade": c.Upgrade}
	if updates, err := a.clusterUpdates(r.Context(), c); err != nil {
		out["why"] = err.Error()
	} else if steps, err := upgradePlan(c, updates); err != nil {
		out["why"] = err.Error()
	} else {
		out["plan"] = steps
	}
	writeJSON(w, http.StatusOK, out)
}

// POST upgrade: start a rolling upgrade. It installs packages on servers,
// so it takes an admin of the organization as well as a DBA of the database.
func (a *API) postClusterUpgrade(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !a.privileged(w, sess, "a rolling upgrade, which installs packages on the servers,", "admin", "owner") {
		return
	}
	c, ok := a.clusterFor(w, r, db)
	if !ok {
		return
	}
	u, err := a.beginUpgrade(r.Context(), c, email)
	if errors.Is(err, errClusterBusy) {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	go a.runUpgrade(context.WithoutCancel(r.Context()), c.ID, email)
	writeJSON(w, http.StatusAccepted, map[string]any{"upgrade": u})
}
