package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Clusters: a Postgres primary and the streaming replicas Argus made of it,
failing over to one another.

	db_cluster.go         the rows
	db_cluster_watch.go   every few seconds: probe each member, cast the
	                      ballots, renew the primary's lease, ask nextar's
	                      pkg/ha what to do
	db_cluster_run.go     failover, switchover, rejoin, start
	db_cluster_routes.go  the console's routes

The voters are Argus itself (the witness) and every member's agent, so a
primary and one replica are three voters and survive losing either server.
A member's agent votes the primary reachable when, from its own server, it
sees it: the primary's agent when its Postgres answers as a primary, a
replica's when its WAL receiver streams. Argus votes it reachable when the
primary's agent answers and says so.

Automatic failover is off until a person turns it on. While it is on, the
primary holds a lease Argus renews while a majority sees it, and the
agent there stops Postgres itself when the lease runs out with no replica
streaming from it (agent/pgcluster_job.go). That is what makes it safe to
promote a replica of a primary Argus cannot reach: it has stopped writing.
*/

// DatabaseCluster is one cluster, as the console shows it.
type DatabaseCluster struct {
	ID                string          `json:"id"`
	PrimaryDatabaseID string          `json:"primaryDatabaseId"`
	AutoFailover      bool            `json:"autoFailover"`
	FailoverAfterS    int             `json:"failoverAfterS"`
	MaxLagBytes       int64           `json:"maxLagBytes"`
	AutoFailback      bool            `json:"autoFailback"`
	FailbackWindow    string          `json:"failbackWindow"`
	Term              int64           `json:"term"`
	LeaseUntil        *time.Time      `json:"leaseUntil,omitempty"`
	PrimaryLSN        int64           `json:"primaryLsn"`
	WitnessReachable  bool            `json:"witnessReachable"`
	WitnessDownSince  *time.Time      `json:"witnessDownSince,omitempty"`
	State             string          `json:"state"`
	Reason            string          `json:"reason"`
	DecidedAt         *time.Time      `json:"decidedAt,omitempty"`
	BusySince         *time.Time      `json:"busySince,omitempty"`
	CreatedBy         string          `json:"createdBy"`
	CreatedAt         time.Time       `json:"createdAt"`
	Members           []ClusterMember `json:"members"`
	// Upgrade is the latest rolling upgrade, running or finished.
	Upgrade ClusterUpgrade `json:"upgrade"`
	// Connect is a connection string that always reaches the primary,
	// whichever member it is: every member, and target_session_attrs.
	Connect string `json:"connect"`
}

// ClusterMember is one member.
type ClusterMember struct {
	DatabaseID string                 `json:"databaseId"`
	AssetID    string                 `json:"assetId"`
	Hostname   string                 `json:"hostname"`
	Port       int                    `json:"port"`
	DBName     string                 `json:"dbname"`
	Name       string                 `json:"name"`
	Address    string                 `json:"address"`
	Priority   int                    `json:"priority"`
	Preferred  bool                   `json:"preferred"`
	Role       string                 `json:"role"`
	Connected  bool                   `json:"connected"`
	ProbedAt   *time.Time             `json:"probedAt,omitempty"`
	ProbeError string                 `json:"probeError,omitempty"`
	Probe      *tunnel.PGClusterProbe `json:"probe,omitempty"`
	Reachable  bool                   `json:"reachable"`
	DownSince  *time.Time             `json:"downSince,omitempty"`
	// LagBytes is how far behind the primary's last known position it is.
	LagBytes int64 `json:"lagBytes"`

	db Database
}

// IsPrimary says whether m is the cluster's primary.
func (c DatabaseCluster) member(id string) (ClusterMember, bool) {
	for _, m := range c.Members {
		if m.DatabaseID == id || m.Name == id {
			return m, true
		}
	}
	return ClusterMember{}, false
}

func (c DatabaseCluster) primary() (ClusterMember, bool) { return c.member(c.PrimaryDatabaseID) }

const clusterCols = `c.id::text, c.primary_database_id::text, c.auto_failover, c.failover_after_s, c.max_lag_bytes,
	c.auto_failback, c.failback_window, c.term, c.lease_until, c.primary_lsn, c.witness_reachable, c.witness_down_since,
	c.state, c.reason, c.decided_at, c.busy_since, c.created_by, c.created_at, c.upgrade`

func scanCluster(row rowScanner) (DatabaseCluster, error) {
	var c DatabaseCluster
	var up []byte
	err := row.Scan(&c.ID, &c.PrimaryDatabaseID, &c.AutoFailover, &c.FailoverAfterS, &c.MaxLagBytes,
		&c.AutoFailback, &c.FailbackWindow, &c.Term, &c.LeaseUntil, &c.PrimaryLSN, &c.WitnessReachable, &c.WitnessDownSince,
		&c.State, &c.Reason, &c.DecidedAt, &c.BusySince, &c.CreatedBy, &c.CreatedAt, &up)
	if err == nil && len(up) > 0 {
		err = json.Unmarshal(up, &c.Upgrade)
	}
	return c, err
}

// ErrNoCluster is a database in no cluster.
var ErrNoCluster = errors.New("this database is not in a cluster")

// Cluster is the cluster id is in, with its members.
func (s *Store) Cluster(ctx context.Context, id string) (DatabaseCluster, error) {
	c, err := scanCluster(s.db(ctx).QueryRow(ctx, `SELECT `+clusterCols+` FROM database_clusters c WHERE c.id = $1::uuid`, id))
	if err != nil {
		return c, ErrNoCluster
	}
	return c, s.clusterMembers(ctx, &c)
}

// ClusterOf is the cluster a database is a member of.
func (s *Store) ClusterOf(ctx context.Context, databaseID string) (DatabaseCluster, error) {
	var id string
	if err := s.db(ctx).QueryRow(ctx, `SELECT cluster_id::text FROM database_cluster_members WHERE database_id = $1::uuid`,
		databaseID).Scan(&id); err != nil {
		return DatabaseCluster{}, ErrNoCluster
	}
	return s.Cluster(ctx, id)
}

func (s *Store) clusterMembers(ctx context.Context, c *DatabaseCluster) error {
	rows, err := s.db(ctx).Query(ctx, `SELECT m.database_id::text, m.name, m.address, m.priority, m.preferred, m.role,
		m.probed_at, m.probe_error, m.probe, m.reachable, m.down_since
		FROM database_cluster_members m WHERE m.cluster_id = $1::uuid ORDER BY m.role <> 'primary', m.name`, c.ID)
	if err != nil {
		return err
	}
	var ms []ClusterMember
	for rows.Next() {
		var m ClusterMember
		var probe []byte
		if err := rows.Scan(&m.DatabaseID, &m.Name, &m.Address, &m.Priority, &m.Preferred, &m.Role,
			&m.ProbedAt, &m.ProbeError, &probe, &m.Reachable, &m.DownSince); err != nil {
			rows.Close()
			return err
		}
		var p tunnel.PGClusterProbe
		if len(probe) > 2 && json.Unmarshal(probe, &p) == nil {
			m.Probe = &p
		}
		ms = append(ms, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	c.Members = c.Members[:0]
	hosts := []string{}
	for _, m := range ms {
		db, err := s.Database(ctx, m.DatabaseID)
		if err != nil {
			continue
		}
		m.db = db
		m.AssetID, m.Hostname, m.Port, m.DBName, m.Connected = db.AssetID, db.Hostname, db.Port, db.Name, db.TunnelConnected
		if m.Probe != nil && c.PrimaryLSN > 0 && uint64(c.PrimaryLSN) > m.Probe.LSN {
			m.LagBytes = c.PrimaryLSN - int64(m.Probe.LSN)
		}
		c.Members = append(c.Members, m)
		hosts = append(hosts, fmt.Sprintf("%s:%d", m.Address, db.Port))
	}
	// Postgres clients find the primary among every member themselves.
	// MySQL and SQL Server clients have no such standard (SQL Server's is
	// the availability group's listener, which Argus does not make), so
	// nothing is offered for them.
	if len(c.Members) > 0 && (c.Members[0].db.Engine == tunnel.EnginePostgres || c.Members[0].db.Engine == "") {
		c.Connect = fmt.Sprintf("postgresql://%s/%s?target_session_attrs=read-write", strings.Join(hosts, ","), c.Members[0].DBName)
	}
	return nil
}

// createCluster records a new cluster and its members in one go.
func (s *Store) createCluster(ctx context.Context, primaryID, by string, members []ClusterMember) (string, error) {
	tx, err := s.db(ctx).Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var id string
	if err := tx.QueryRow(ctx, `INSERT INTO database_clusters (primary_database_id, created_by) VALUES ($1::uuid, $2) RETURNING id::text`,
		primaryID, by).Scan(&id); err != nil {
		return "", err
	}
	for _, m := range members {
		if _, err := tx.Exec(ctx, `INSERT INTO database_cluster_members (cluster_id, database_id, name, address, role, preferred)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6)`, id, m.DatabaseID, m.Name, m.Address, m.Role, m.Preferred); err != nil {
			return "", err
		}
	}
	return id, tx.Commit(ctx)
}

// ClusterSettings is what a person may change.
type ClusterSettings struct {
	AutoFailover   *bool          `json:"autoFailover"`
	FailoverAfterS *int           `json:"failoverAfterS"`
	MaxLagBytes    *int64         `json:"maxLagBytes"`
	AutoFailback   *bool          `json:"autoFailback"`
	FailbackWindow *string        `json:"failbackWindow"`
	Preferred      *string        `json:"preferred"`
	Priorities     map[string]int `json:"priorities"`
}

func (s *Store) setClusterSettings(ctx context.Context, c DatabaseCluster, in ClusterSettings) error {
	tx, err := s.db(ctx).Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `UPDATE database_clusters SET auto_failover = coalesce($2, auto_failover),
		failover_after_s = coalesce($3, failover_after_s), max_lag_bytes = coalesce($4, max_lag_bytes),
		auto_failback = coalesce($5, auto_failback), failback_window = coalesce($6, failback_window)
		WHERE id = $1::uuid`, c.ID, in.AutoFailover, in.FailoverAfterS, in.MaxLagBytes, in.AutoFailback, in.FailbackWindow); err != nil {
		return err
	}
	if in.Preferred != nil {
		if _, err := tx.Exec(ctx, `UPDATE database_cluster_members SET preferred = (name = $2) WHERE cluster_id = $1::uuid`,
			c.ID, *in.Preferred); err != nil {
			return err
		}
	}
	for name, p := range in.Priorities {
		if _, err := tx.Exec(ctx, `UPDATE database_cluster_members SET priority = $3 WHERE cluster_id = $1::uuid AND name = $2`,
			c.ID, name, p); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// clusterReading is what one round of the watch stores.
type clusterReading struct {
	WitnessReachable bool
	WitnessDownSince *time.Time
	PrimaryLSN       int64
	LeaseUntil       *time.Time
	State, Reason    string
}

func (s *Store) setClusterReading(ctx context.Context, id string, r clusterReading, now time.Time) error {
	_, err := s.db(ctx).Exec(ctx, `UPDATE database_clusters SET witness_reachable = $2, witness_down_since = $3,
		primary_lsn = greatest(primary_lsn, $4), lease_until = coalesce($5, lease_until),
		decided_at = CASE WHEN state <> $6 OR reason <> $7 THEN $8 ELSE decided_at END, state = $6, reason = $7
		WHERE id = $1::uuid AND busy_since IS NULL`, id, r.WitnessReachable, r.WitnessDownSince, r.PrimaryLSN, r.LeaseUntil, r.State, r.Reason, now)
	return err
}

func (s *Store) setMemberProbe(ctx context.Context, clusterID, dbID string, p *tunnel.PGClusterProbe, probeErr string,
	reachable bool, downSince *time.Time, now time.Time) error {
	b := []byte("{}")
	if p != nil {
		b, _ = json.Marshal(p)
	}
	_, err := s.db(ctx).Exec(ctx, `UPDATE database_cluster_members SET probed_at = $3, probe_error = $4,
		probe = CASE WHEN $5::jsonb = '{}'::jsonb THEN probe ELSE $5::jsonb END, reachable = $6, down_since = $7
		WHERE cluster_id = $1::uuid AND database_id = $2::uuid`, clusterID, dbID, now, clip(probeErr, 500), b, reachable, downSince)
	return err
}

func (s *Store) setMemberRole(ctx context.Context, clusterID, dbID, role string) error {
	_, err := s.db(ctx).Exec(ctx, `UPDATE database_cluster_members SET role = $3 WHERE cluster_id = $1::uuid AND database_id = $2::uuid`,
		clusterID, dbID, role)
	return err
}

// claimCluster marks it busy, so only one change runs at a time.
func (s *Store) claimCluster(ctx context.Context, id, state, reason string) (bool, error) {
	tag, err := s.db(ctx).Exec(ctx, `UPDATE database_clusters SET busy_since = now(), state = $2, reason = $3, decided_at = now()
		WHERE id = $1::uuid AND busy_since IS NULL`, id, state, reason)
	return tag.RowsAffected() == 1, err
}

func (s *Store) releaseCluster(ctx context.Context, id, state, reason string) error {
	_, err := s.db(ctx).Exec(ctx, `UPDATE database_clusters SET busy_since = NULL, state = $2, reason = $3, decided_at = now()
		WHERE id = $1::uuid`, id, state, reason)
	return err
}

// promoted records a promotion: the new term and primary, the old primary
// fenced, and the replica rows moved to the new primary.
func (s *Store) promoted(ctx context.Context, c DatabaseCluster, from, to ClusterMember, term int64) error {
	tx, err := s.db(ctx).Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	steps := []struct {
		sql  string
		args []any
	}{
		{`UPDATE database_clusters SET term = $2, primary_database_id = $3::uuid, lease_until = NULL, witness_reachable = true,
			witness_down_since = NULL WHERE id = $1::uuid`, []any{c.ID, term, to.DatabaseID}},
		{`UPDATE database_cluster_members SET role = CASE WHEN database_id = $2::uuid THEN 'primary'
			WHEN database_id = $3::uuid THEN 'fenced' ELSE role END, down_since = NULL, reachable = true
			WHERE cluster_id = $1::uuid`, []any{c.ID, to.DatabaseID, from.DatabaseID}},
		// The promoted replica's row stays, as history.
		{`UPDATE database_replicas SET state = 'promoted', detail = $3, finished_at = now()
			WHERE replica_database_id = $1::uuid AND database_id = $2::uuid AND state = 'done'`,
			[]any{to.DatabaseID, from.DatabaseID, fmt.Sprintf("promoted to primary in term %d", term)}},
		// The other replicas stream from the new primary now.
		{`UPDATE database_replicas SET database_id = $2::uuid, primary_address = $3
			WHERE database_id = $1::uuid AND state = 'done' AND replica_database_id IN
			  (SELECT database_id FROM database_cluster_members WHERE cluster_id = $4::uuid)`,
			[]any{from.DatabaseID, to.DatabaseID, to.Address, c.ID}},
	}
	for _, st := range steps {
		if _, err := tx.Exec(ctx, st.sql, st.args...); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *Store) deleteCluster(ctx context.Context, id string) error {
	_, err := s.db(ctx).Exec(ctx, `DELETE FROM database_clusters WHERE id = $1::uuid`, id)
	return err
}

// clustersToWatch is every cluster's id, for the organization on ctx.
func (s *Store) clustersToWatch(ctx context.Context) ([]string, error) {
	rows, err := s.db(ctx).Query(ctx, `SELECT id::text FROM database_clusters ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// clusterMemberName is a member name made from a server's name, for the
// primary, which has no replica row to take one from.
func clusterMemberName(hostname string, taken map[string]bool) string {
	var b strings.Builder
	for _, r := range strings.ToLower(hostname) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_' || r == '.':
			b.WriteByte('_')
		}
	}
	n := strings.Trim(b.String(), "_")
	if n == "" || n[0] < 'a' || n[0] > 'z' {
		n = "db_" + n
	}
	if len(n) > 36 {
		n = n[:36]
	}
	base := n
	for i := 2; taken[n]; i++ {
		n = fmt.Sprintf("%s_%d", base, i)
	}
	return n
}
