package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
What a node Argus made of a Postgres is for. Asked when the node is added,
and changed later from its row:

  - standby: a copy that keeps up and takes reads, never promoted. It may
    apply the primary's changes late (recovery_min_apply_delay), so that a
    table dropped or rows updated by mistake on the primary can still be read
    on it for that long: pause it before the mistake is applied, read what
    is needed off it, write it back on the primary, resume. A delayed
    standby is kept out of the read endpoint, since what it shows is old on
    purpose, and its lag counts as behind only past its delay.
  - failover: a member of the database's cluster (db_cluster*.go), which
    Argus may promote when the primary is lost. It is never delayed or
    paused. Added to the cluster once it streams, or made into one with the
    primary when there is none.

	PUT  /api/v1/databases/{id}/replicas/{replica}         {"purpose", "applyDelayS"}
	GET  /api/v1/databases/{id}/replicas/{replica}/replay  where the standby is, from the standby
	POST /api/v1/databases/{id}/replicas/{replica}/pause   stop applying changes
	POST /api/v1/databases/{id}/replicas/{replica}/resume  apply them again

The delay, pause and resume run on the standby's own server through its agent
(agent/pgstandby.go), which refuses a server not in recovery. What the row
says about the delay is what the standby read back, never only what was
asked for.
*/

// What a node is for.
const (
	PurposeStandby  = "standby"
	PurposeFailover = "failover"
)

// checkPurpose says what is wrong with a purpose and delay, or nil.
func checkPurpose(purpose string, delayS int) error {
	switch purpose {
	case PurposeStandby:
	case PurposeFailover:
		if delayS != 0 {
			return errors.New("a failover node applies changes as they come: one that is behind on purpose cannot take over")
		}
	default:
		return errors.New("say what the node is for: standby or failover")
	}
	if delayS < 0 || delayS > tunnel.MaxApplyDelayS {
		return errors.New("a standby's delay is between none and a week")
	}
	return nil
}

// purposeWords names a purpose, for approvals and the audit log.
func purposeWords(purpose string, delayS int) string {
	switch {
	case purpose == PurposeFailover:
		return "a failover node"
	case delayS > 0:
		return "a standby applying changes " + delayWords(delayS) + " late"
	}
	return "a standby"
}

// delayWords is a delay in seconds in words: "30 min", "1 h", "90 s".
func delayWords(s int) string {
	switch {
	case s >= 3600 && s%3600 == 0:
		return fmt.Sprintf("%d h", s/3600)
	case s >= 60 && s%60 == 0:
		return fmt.Sprintf("%d min", s/60)
	}
	return fmt.Sprintf("%d s", s)
}

// failoverRefusal says why a failover node cannot be added to db, or "".
func (a *API) failoverRefusal(ctx context.Context, db Database) string {
	var isReplica bool
	_ = a.store.db(ctx).QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM database_replicas WHERE replica_database_id = $1::uuid AND state = 'done')`,
		db.ID).Scan(&isReplica)
	if isReplica {
		return db.Hostname + " is a replica itself; add a failover node from its primary"
	}
	if c, err := a.store.ClusterOf(ctx, db.ID); err == nil && c.PrimaryDatabaseID != db.ID {
		p, _ := c.primary()
		return db.Hostname + " is a replica in its cluster; add a failover node from the primary, " + p.Hostname
	}
	return ""
}

// onStandby runs one operation on the standby's own server.
func (a *API) onStandby(ctx context.Context, email string, rep DatabaseReplica, standby Database, op string, delayS int) (tunnel.PGReplicaReplay, error) {
	var out tunnel.PGReplicaReplay
	res, err := a.replicaJob(ctx, email, standby, tunnel.GrantBackup{Job: tunnel.BackupJobReplicaPrimary,
		Replica: &tunnel.GrantReplica{Op: op, PGReplica: tunnel.PGReplica{Name: rep.Name, ApplyDelayS: delayS, By: email}},
		Reason:  "standby " + rep.Name}, nil)
	if err != nil {
		return out, err
	}
	if !res.OK {
		return out, errors.New(res.Error)
	}
	if len(res.Replica) > 0 {
		err = json.Unmarshal(res.Replica, &out)
	}
	return out, err
}

// settlePurpose gives a node that has just started streaming what it was
// asked for: its delay, or its place in the cluster. It answers what to add
// to the node's detail. Neither failing undoes the node: it stays a standby
// that applies changes as they come, and its row says why.
func (a *API) settlePurpose(ctx context.Context, rep DatabaseReplica, primary, standby Database) string {
	switch {
	case rep.Purpose == PurposeFailover:
		note, err := a.joinCluster(ctx, rep.RequestedBy, primary, rep, standby)
		if err != nil {
			_ = a.store.setReplicaPurpose(ctx, rep.ID, PurposeStandby, 0)
			a.auditDB(ctx, "db.replica_purpose", "warning", rep.RequestedBy, rep.Hostname,
				fmt.Sprintf("%s (%s) was asked for as a failover node of %s, but joining the cluster failed, so it is a standby: %v",
					rep.Hostname, rep.Name, rep.PrimaryHostname, err))
			return "asked for failover, but joining the cluster failed, so it is a standby for now: " + err.Error()
		}
		return note
	case rep.ApplyDelayS > 0:
		got, err := a.onStandby(ctx, rep.RequestedBy, rep, standby, tunnel.ReplicaDelay, rep.ApplyDelayS)
		if err != nil {
			_ = a.store.setReplicaPurpose(ctx, rep.ID, PurposeStandby, got.ApplyDelayS)
			a.auditDB(ctx, "db.replica_delay", "warning", rep.RequestedBy, rep.Hostname,
				fmt.Sprintf("Setting %s (%s) to apply changes %s late failed: %v", rep.Hostname, rep.Name, delayWords(rep.ApplyDelayS), err))
			return fmt.Sprintf("asked to apply changes %s late, but setting that failed: %v", delayWords(rep.ApplyDelayS), err)
		}
		_ = a.store.setReplicaPurpose(ctx, rep.ID, PurposeStandby, got.ApplyDelayS)
		a.auditDB(ctx, "db.replica_delay", "notice", rep.RequestedBy, rep.Hostname,
			fmt.Sprintf("%s (%s) applies %s's changes %s late.", rep.Hostname, rep.Name, rep.PrimaryHostname, delayWords(got.ApplyDelayS)))
		return "applies changes " + delayWords(got.ApplyDelayS) + " late"
	}
	return ""
}

// joinCluster puts a failover node in its primary's cluster, or makes one
// of the primary and its failover nodes when there is none.
func (a *API) joinCluster(ctx context.Context, email string, primary Database, rep DatabaseReplica, standby Database) (string, error) {
	c, err := a.store.ClusterOf(ctx, primary.ID)
	if err != nil {
		if _, _, err := a.makeCluster(ctx, email, primary); err != nil {
			return "", err
		}
		return "made a cluster of " + primary.Hostname + " and it; automatic failover stays off until it is turned on under Cluster", nil
	}
	switch {
	case c.PrimaryDatabaseID != primary.ID:
		return "", errors.New(primary.Hostname + " is not the cluster's primary any more")
	case c.BusySince != nil:
		return "", errors.New("the cluster is " + c.State + "; try again once it has finished")
	}
	if _, ok := c.member(standby.ID); ok {
		return "in the cluster", nil
	}
	if _, ok := c.member(rep.Name); ok {
		return "", errors.New("the cluster has a member called " + rep.Name + " already")
	}
	m := ClusterMember{DatabaseID: standby.ID, Name: rep.Name, Address: rep.ReplicaAddress, Role: "replica", db: standby}
	if why := a.memberProblem(ctx, email, m); why != "" {
		return "", errors.New(why)
	}
	if err := a.store.addClusterMember(ctx, c.ID, m); err != nil {
		return "", err
	}
	a.auditDB(ctx, "db.cluster_member_added", "notice", email, primary.Hostname,
		fmt.Sprintf("%s (%s) joined the cluster of %s on %s as a failover node.", standby.Hostname, rep.Name, primary.Name, primary.Hostname))
	return "joined the cluster", nil
}

// leaveCluster takes a failover node out of its cluster, refusing when it is
// the primary or the last replica.
func (a *API) leaveCluster(ctx context.Context, email string, rep DatabaseReplica, standby Database) error {
	c, err := a.store.ClusterOf(ctx, standby.ID)
	if err != nil {
		return nil
	}
	m, _ := c.member(standby.ID)
	switch {
	case m.Role == "primary" || c.PrimaryDatabaseID == standby.ID:
		return errors.New(standby.Hostname + " is the cluster's primary now")
	case c.BusySince != nil:
		return errors.New("the cluster is " + c.State + "; try again once it has finished")
	case len(c.Members) <= 2:
		return errors.New(standby.Hostname + " is the cluster's only replica; stop treating them as a cluster under Cluster first")
	}
	if err := a.store.removeClusterMember(ctx, c.ID, standby.ID); err != nil {
		return err
	}
	p, _ := c.primary()
	a.auditDB(ctx, "db.cluster_member_removed", "notice", email, p.Hostname,
		fmt.Sprintf("%s (%s) left the cluster of %s on %s and is a standby: Argus will not promote it.", standby.Hostname, rep.Name, p.DBName, p.Hostname))
	return nil
}

/* ── Routes ──────────────────────────────────────────────────────────────── */

// standbyOf is the finished node {replica} of db and its database in Argus.
func (a *API) standbyOf(w http.ResponseWriter, r *http.Request, db Database) (DatabaseReplica, Database, bool) {
	rep, err := a.store.Replica(r.Context(), r.PathValue("replica"))
	if err != nil || rep.DatabaseID != db.ID {
		writeErr(w, http.StatusNotFound, ErrReplicaNotFound.Error())
		return rep, Database{}, false
	}
	if rep.State != "done" || rep.ReplicaDatabaseID == nil {
		writeErr(w, http.StatusConflict, "the node on "+rep.Hostname+" is not streaming yet")
		return rep, Database{}, false
	}
	standby, err := a.store.Database(r.Context(), *rep.ReplicaDatabaseID)
	if err != nil {
		writeErr(w, http.StatusConflict, "the node on "+rep.Hostname+" is no longer in Argus")
		return rep, Database{}, false
	}
	return rep, standby, true
}

// PUT: what a node is for, and a standby's delay.
func (a *API) putReplica(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	var in struct {
		Purpose     string `json:"purpose"`
		ApplyDelayS *int   `json:"applyDelayS"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	rep, standby, ok := a.standbyOf(w, r, db)
	if !ok {
		return
	}
	ctx := r.Context()
	purpose, delay := rep.Purpose, rep.ApplyDelayS
	if in.Purpose != "" {
		purpose = in.Purpose
	}
	if in.ApplyDelayS != nil {
		delay = *in.ApplyDelayS
	} else if purpose == PurposeFailover {
		delay = 0
	}
	if err := checkPurpose(purpose, delay); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if purpose == PurposeFailover && rep.Purpose != PurposeFailover {
		if why := a.failoverRefusal(ctx, db); why != "" {
			writeErr(w, http.StatusConflict, why)
			return
		}
	}
	// Leaving the cluster comes first: refused, nothing has changed.
	if purpose == PurposeStandby && rep.Purpose == PurposeFailover {
		if err := a.leaveCluster(ctx, email, rep, standby); err != nil {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		_ = a.store.setReplicaPurpose(ctx, rep.ID, PurposeStandby, rep.ApplyDelayS)
	}
	// A node that will take over must be current: a pause is lifted with
	// the delay.
	if purpose == PurposeFailover && rep.PausedAt != nil {
		if _, err := a.onStandby(ctx, email, rep, standby, tunnel.ReplicaResume, 0); err != nil {
			writeErr(w, http.StatusBadGateway, "resuming "+rep.Hostname+" first failed: "+err.Error())
			return
		}
		_ = a.store.setReplicaPaused(ctx, rep.ID, nil, "")
	}
	if delay != rep.ApplyDelayS {
		got, err := a.onStandby(ctx, email, rep, standby, tunnel.ReplicaDelay, delay)
		if err != nil {
			writeErr(w, http.StatusBadGateway, "setting the delay on "+rep.Hostname+" failed: "+err.Error())
			return
		}
		_ = a.store.setReplicaPurpose(ctx, rep.ID, PurposeStandby, got.ApplyDelayS)
		words := "applies changes as they come"
		if got.ApplyDelayS > 0 {
			words = "applies changes " + delayWords(got.ApplyDelayS) + " late"
		}
		a.auditDB(ctx, "db.replica_delay", "notice", email, rep.Hostname,
			fmt.Sprintf("%s (%s), a standby of %s, %s (was %s).", rep.Hostname, rep.Name, rep.PrimaryHostname, words, delayWordsOrNone(rep.ApplyDelayS)))
	}
	if purpose == PurposeFailover && rep.Purpose != PurposeFailover {
		note, err := a.joinCluster(ctx, email, db, rep, standby)
		if err != nil {
			msg := "joining the cluster failed, so " + rep.Hostname + " stays a standby: " + err.Error()
			if delay != rep.ApplyDelayS {
				msg = "its delay is off now, but " + msg
			}
			writeErr(w, http.StatusConflict, msg)
			return
		}
		_ = a.store.setReplicaPurpose(ctx, rep.ID, PurposeFailover, 0)
		a.auditDB(ctx, "db.replica_purpose", "notice", email, rep.Hostname,
			fmt.Sprintf("%s (%s) is a failover node of %s now: %s.", rep.Hostname, rep.Name, rep.PrimaryHostname, note))
	}
	if purpose == PurposeStandby && rep.Purpose == PurposeFailover {
		a.auditDB(ctx, "db.replica_purpose", "notice", email, rep.Hostname,
			fmt.Sprintf("%s (%s) is a standby of %s now; Argus will not promote it.", rep.Hostname, rep.Name, rep.PrimaryHostname))
	}
	out, _ := a.store.Replica(ctx, rep.ID)
	writeJSON(w, http.StatusOK, out)
}

func delayWordsOrNone(s int) string {
	if s == 0 {
		return "no delay"
	}
	return delayWords(s) + " late"
}

// StandbyReplay is where a standby is, with its row.
type StandbyReplay struct {
	Replica DatabaseReplica        `json:"replica"`
	Replay  tunnel.PGReplicaReplay `json:"replay"`
}

// GET: where the standby is, as it says itself. A pause made outside Argus
// is recorded as found.
func (a *API) getReplicaReplay(w http.ResponseWriter, r *http.Request, _ string, db Database, _ string) {
	rep, standby, ok := a.standbyOf(w, r, db)
	if !ok {
		return
	}
	ctx := r.Context()
	got, err := a.onStandby(ctx, "system", rep, standby, tunnel.ReplicaReplay, 0)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "reading "+rep.Hostname+": "+err.Error())
		return
	}
	switch {
	case got.Paused && rep.PausedAt == nil:
		now := time.Now().UTC()
		_ = a.store.setReplicaPaused(ctx, rep.ID, &now, "outside Argus")
	case !got.Paused && rep.PausedAt != nil:
		_ = a.store.setReplicaPaused(ctx, rep.ID, nil, "")
	}
	if got.ApplyDelayS != rep.ApplyDelayS && rep.Purpose == PurposeStandby {
		_ = a.store.setReplicaPurpose(ctx, rep.ID, PurposeStandby, got.ApplyDelayS)
	}
	rep, _ = a.store.Replica(ctx, rep.ID)
	writeJSON(w, http.StatusOK, StandbyReplay{Replica: rep, Replay: got})
}

// POST pause and resume.
func (a *API) postReplicaPause(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	a.pauseStandby(w, r, email, db, true)
}

func (a *API) postReplicaResume(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	a.pauseStandby(w, r, email, db, false)
}

func (a *API) pauseStandby(w http.ResponseWriter, r *http.Request, email string, db Database, pause bool) {
	rep, standby, ok := a.standbyOf(w, r, db)
	if !ok {
		return
	}
	if pause && rep.Purpose == PurposeFailover {
		writeErr(w, http.StatusConflict, rep.Hostname+" is a failover node, kept current to take over; switch it to standby first")
		return
	}
	ctx := r.Context()
	op := tunnel.ReplicaResume
	if pause {
		op = tunnel.ReplicaPause
	}
	got, err := a.onStandby(ctx, email, rep, standby, op, 0)
	if err != nil {
		writeErr(w, http.StatusBadGateway, op+" on "+rep.Hostname+" failed: "+err.Error())
		return
	}
	if pause {
		now := time.Now().UTC()
		_ = a.store.setReplicaPaused(ctx, rep.ID, &now, email)
		shows := "no change applied since it started"
		if got.ReplayedAt != "" {
			shows = "the primary as it was at " + got.ReplayedAt
		}
		a.auditDB(ctx, "db.replica_paused", "warning", email, rep.Hostname,
			fmt.Sprintf("Paused replay on %s (%s), a standby of %s: it shows %s until it is resumed. Changes keep arriving and wait on its disk.",
				rep.Hostname, rep.Name, rep.PrimaryHostname, shows))
	} else {
		_ = a.store.setReplicaPaused(ctx, rep.ID, nil, "")
		a.auditDB(ctx, "db.replica_resumed", "notice", email, rep.Hostname,
			fmt.Sprintf("Resumed replay on %s (%s), a standby of %s.", rep.Hostname, rep.Name, rep.PrimaryHostname))
	}
	rep, _ = a.store.Replica(ctx, rep.ID)
	writeJSON(w, http.StatusOK, StandbyReplay{Replica: rep, Replay: got})
}

/* ── Store ──────────────────────────────────────────────────────────────── */

func (s *Store) setReplicaPurpose(ctx context.Context, id, purpose string, delayS int) error {
	_, err := s.db(ctx).Exec(ctx, `UPDATE database_replicas SET purpose = $2, apply_delay_s = $3 WHERE id = $1::uuid`, id, purpose, delayS)
	return err
}

func (s *Store) setReplicaPaused(ctx context.Context, id string, at *time.Time, by string) error {
	_, err := s.db(ctx).Exec(ctx, `UPDATE database_replicas SET paused_at = $2, paused_by = $3 WHERE id = $1::uuid`, id, at, by)
	return err
}

func (s *Store) addClusterMember(ctx context.Context, clusterID string, m ClusterMember) error {
	_, err := s.db(ctx).Exec(ctx, `INSERT INTO database_cluster_members (cluster_id, database_id, name, address, role, preferred)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, false)`, clusterID, m.DatabaseID, m.Name, m.Address, m.Role)
	return err
}

func (s *Store) removeClusterMember(ctx context.Context, clusterID, databaseID string) error {
	_, err := s.db(ctx).Exec(ctx, `DELETE FROM database_cluster_members WHERE cluster_id = $1::uuid AND database_id = $2::uuid AND role <> 'primary'`,
		clusterID, databaseID)
	return err
}
