package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
A SQL Server cluster is an availability group with CLUSTER_TYPE = NONE: one
whose failover nothing else manages, so Argus may. (WSFC and EXTERNAL groups
belong to Windows Server Failover Clustering and Pacemaker, which fail them
over themselves.) The cluster's database is one of the group's; a step acts
on the whole group, as SQL Server only fails over groups.

	probe    the group's local state for the database: role, the primary
	         replica's name, synchronization, hardened and redone log
	fence    the group taken OFFLINE on the primary: it takes no writes, and
	         its replica waits RESOLVING; stopped only when that fails
	promote  FORCE_FAILOVER_ALLOW_DATA_LOSS, the only failover a NONE group
	         has; a switchover is safe because the demoted primary's log is
	         all on the candidate first (the control plane waits for it)
	follow   a fenced former primary made SET (ROLE = SECONDARY), then SET
	         HADR RESUME on the group's databases here, which a forced
	         failover leaves suspended on every secondary

That is Microsoft's planned failover for a NONE group (Configure a SQL
Server Availability Group for read-scale on Linux): offline on the primary,
forced failover on the target once it is synchronized, the old primary
made a secondary, data movement resumed. A fenced primary that no one was
promoted over takes the group back with the same forced failover.
	rejoin   follow, refused when the former primary committed past where
	         the new primary's log went its own way: resuming would throw
	         those transactions away. SQL Server keeps no such point for a
	         forced failover, so promote reads it first (how far the
	         candidate's log was hardened, which ends at the next block:
	         a commit before it is on the new primary) and the lease file
	         keeps it. A secondary's own last_commit_lsn trails its log,
	         so it is not the point.

Positions are log sequence numbers, laid out as bytes by tunnel.MSLSN.
*/

// msClusterAdmin signs in as the admin login. A variable, so a test can
// reach a server the agent does not run beside.
var msClusterAdmin = func(ctx context.Context, c clusterLease) (*mssqlAdmin, error) {
	return mssqlAdminConn(ctx, c.Host, c.Port, c.ConfigPath)
}

// msGroupState is the local replica of the database's availability group.
type msGroupState struct {
	group, clusterType, role, primary string
	sync, connected                   string
	suspended                         bool
	hardened, redone, commit          string
}

const msGroupStateSQL = `SELECT ag.name, UPPER(ISNULL(ag.cluster_type_desc, '')), ISNULL(ars.role_desc, ''),
  ISNULL(ags.primary_replica, ''), ISNULL(drs.synchronization_state_desc, ''), ISNULL(ars.connected_state_desc, ''),
  ISNULL(drs.is_suspended, 0), ISNULL(CAST(drs.last_hardened_lsn AS varchar(40)), '0'),
  ISNULL(CAST(drs.last_redone_lsn AS varchar(40)), '0'), ISNULL(CAST(drs.last_commit_lsn AS varchar(40)), '0')
FROM sys.dm_hadr_database_replica_states drs
JOIN sys.availability_groups ag ON ag.group_id = drs.group_id
JOIN sys.dm_hadr_availability_replica_states ars ON ars.replica_id = drs.replica_id
LEFT JOIN sys.dm_hadr_availability_group_states ags ON ags.group_id = drs.group_id
WHERE drs.is_local = 1 AND drs.database_id = DB_ID(@p1)`

// msGroupOf reads the database's group here; nil when it is in none.
func msGroupOf(ctx context.Context, a *mssqlAdmin, db string) (*msGroupState, error) {
	var s msGroupState
	err := a.db.QueryRowContext(ctx, msGroupStateSQL, db).Scan(&s.group, &s.clusterType, &s.role, &s.primary,
		&s.sync, &s.connected, &s.suspended, &s.hardened, &s.redone, &s.commit)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &s, err
}

// msProbe reads the server and the database's group; it also answers the
// server's process, for its systemd unit.
func msProbe(ctx context.Context, a *mssqlAdmin, db string) (tunnel.PGClusterProbe, int) {
	p := tunnel.PGClusterProbe{Running: true, Engine: tunnel.EngineMSSQL}
	maj, _ := versionParts(a.version)
	p.VersionNum = maj * 10000
	fail := func(err error) (tunnel.PGClusterProbe, int) {
		return tunnel.PGClusterProbe{Error: mssqlMessage(err), Engine: p.Engine, VersionNum: p.VersionNum}, 0
	}
	var pid int
	if err := a.db.QueryRowContext(ctx, `SELECT CAST(SERVERPROPERTY('ProcessID') AS int)`).Scan(&pid); err != nil {
		return fail(err)
	}
	s, err := msGroupOf(ctx, a, db)
	if err != nil {
		return fail(err)
	}
	if s == nil {
		return p, pid
	}
	p.Group, p.ClusterType = s.group, s.clusterType
	hardened, err := tunnel.ParseMSLSN(s.hardened)
	if err != nil {
		return fail(err)
	}
	p.ReceiveLSN, p.LSN = hardened.Pos(), hardened.Pos()
	if s.role == "PRIMARY" {
		// Where its log went its own way is in the lease file, not here.
		_ = a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sys.dm_hadr_database_replica_states
		  WHERE is_local = 0 AND database_id = DB_ID(@p1) AND is_suspended = 0
		    AND synchronization_state_desc IN ('SYNCHRONIZING', 'SYNCHRONIZED')`, db).Scan(&p.Streaming)
		return p, pid
	}
	p.InRecovery, p.ReadOnly, p.SenderHost, p.Executed = true, true, s.primary, s.commit
	if redone, err := tunnel.ParseMSLSN(s.redone); err == nil && !redone.None() {
		p.ReplayLSN = redone.Pos()
	}
	p.Receiving = s.connected == "CONNECTED" && !s.suspended && (s.sync == "SYNCHRONIZING" || s.sync == "SYNCHRONIZED")
	return p, pid
}

// msGroupHere is the database's group, which Argus may fail over.
func msGroupHere(ctx context.Context, a *mssqlAdmin, db string) (*msGroupState, error) {
	s, err := msGroupOf(ctx, a, db)
	switch {
	case err != nil:
		return nil, errors.New(mssqlMessage(err))
	case s == nil:
		return nil, fmt.Errorf("%s is not in an availability group on this server", db)
	case s.clusterType != "NONE":
		return nil, fmt.Errorf("availability group %s is CLUSTER_TYPE = %s: its cluster manager fails it over, not Argus", s.group, s.clusterType)
	}
	return s, nil
}

// msResume resumes data movement for the group's databases here.
func msResume(ctx context.Context, a *mssqlAdmin, group string) (int, error) {
	rows, err := a.db.QueryContext(ctx, `SELECT DB_NAME(drs.database_id) FROM sys.dm_hadr_database_replica_states drs
	  JOIN sys.availability_groups ag ON ag.group_id = drs.group_id
	  WHERE drs.is_local = 1 AND drs.is_suspended = 1 AND ag.name = @p1`, group)
	if err != nil {
		return 0, errors.New(mssqlMessage(err))
	}
	var dbs []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			rows.Close()
			return 0, err
		}
		dbs = append(dbs, d)
	}
	rows.Close()
	for _, d := range dbs {
		if err := a.exec(ctx, "ALTER DATABASE "+tunnel.MSSQLIdent(d)+" SET HADR RESUME"); err != nil {
			return 0, fmt.Errorf("resuming %s: %s", d, mssqlMessage(err))
		}
	}
	return len(dbs), nil
}

// msDemote takes the group offline here when this is its primary: the fence.
func msDemote(ctx context.Context, a *mssqlAdmin, db string) (string, error) {
	s, err := msGroupHere(ctx, a, db)
	if err != nil {
		return "", err
	}
	if s.role != "PRIMARY" {
		return "already not the primary", nil
	}
	if err := a.exec(ctx, "ALTER AVAILABILITY GROUP "+tunnel.MSSQLIdent(s.group)+" OFFLINE"); err != nil {
		return "", errors.New(mssqlMessage(err))
	}
	return "fenced: availability group " + s.group + " is offline here", nil
}

// msPromote makes this replica the group's primary. It also answers how
// far this replica's log was hardened before it, where the new primary's
// log goes its own way; empty when it was the primary already.
func msPromote(ctx context.Context, a *mssqlAdmin, db string) (string, string, error) {
	s, err := msGroupHere(ctx, a, db)
	if err != nil {
		return "", "", err
	}
	if s.role == "PRIMARY" {
		return "already the primary", "", nil
	}
	g := tunnel.MSSQLIdent(s.group)
	if err := a.exec(ctx, "ALTER AVAILABILITY GROUP "+g+" FORCE_FAILOVER_ALLOW_DATA_LOSS"); err != nil {
		return "", "", errors.New(mssqlMessage(err))
	}
	if _, err := msResume(ctx, a, s.group); err != nil {
		return "", "", err
	}
	return "promoted: availability group " + s.group + " is primary here", s.hardened, nil
}

// msFollow resumes this secondary's databases after a failover.
func msFollow(ctx context.Context, a *mssqlAdmin, db string) (string, error) {
	s, err := msGroupHere(ctx, a, db)
	if err != nil {
		return "", err
	}
	if s.role == "PRIMARY" {
		return "", fmt.Errorf("this server is availability group %s's primary; it follows only once fenced", s.group)
	}
	// A fenced former primary is made a secondary, which SQL Server refuses
	// until the new primary has come online. It then connects to the
	// primary and is suspended by it ("failover from partner"): resumed
	// before that, it stops again. So both are tried until data has moved
	// for three looks in a row.
	n, why, held := 0, "", 0
	for try := 0; ; try++ {
		if s.role != "SECONDARY" {
			if err := a.exec(ctx, "ALTER AVAILABILITY GROUP "+tunnel.MSSQLIdent(s.group)+" SET (ROLE = SECONDARY)"); err != nil {
				why = fmt.Sprintf("making this %s replica a secondary: %s", strings.ToLower(s.role), mssqlMessage(err))
			}
		}
		r, err := msResume(ctx, a, s.group)
		if err != nil {
			why = err.Error()
		}
		n += r
		now, err := msGroupOf(ctx, a, db)
		if err == nil && now != nil {
			s = now
			moving := s.role == "SECONDARY" && s.connected == "CONNECTED" && !s.suspended &&
				(s.sync == "SYNCHRONIZING" || s.sync == "SYNCHRONIZED")
			if held = held + 1; !moving {
				held = 0
			}
			if held == 3 {
				break
			}
		}
		if try == msFollowTries {
			if why == "" {
				why = "data movement did not start in time"
			}
			return "", fmt.Errorf("availability group %s: %s", s.group, why)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Second):
		}
	}
	done := "a secondary of " + s.primary
	if n > 0 {
		done += fmt.Sprintf(", %d database(s) resumed", n)
	}
	return done, nil
}

// msFollowTries is how many seconds follow waits for data to move.
var msFollowTries = 60

// msErrant is what p committed at or past began, the end of the log the
// new primary had hardened, in words; empty when there is none.
func msErrant(p tunnel.PGClusterProbe, began string) (string, error) {
	mine, err := tunnel.ParseMSLSN(p.Executed)
	if err != nil {
		return "", err
	}
	from, err := tunnel.ParseMSLSN(began)
	if err != nil {
		return "", err
	}
	if from.After(mine) {
		return "", nil
	}
	return fmt.Sprintf("transactions committed up to %s, beyond %s, where the new primary's log ended", p.Executed, began), nil
}

/* ── The job's steps ─────────────────────────────────────────────────────── */

// msStep is promote, follow or slot on SQL Server. A promotion keeps where
// the new primary's log began in the lease file, which its probe answers.
func (j *backupJob) msStep(ctx context.Context, ls *clusterLeases, c clusterLease, g tunnel.GrantCluster) (string, error) {
	if g.Op != tunnel.ClusterPromote && g.Op != tunnel.ClusterFollow {
		return "SQL Server keeps no replication slots or accounts of Argus's; nothing to make", nil
	}
	a, err := msClusterAdmin(ctx, c)
	if err != nil {
		return "", err
	}
	defer a.close()
	if g.Op == tunnel.ClusterPromote {
		done, began, err := msPromote(ctx, a, c.Database)
		if err != nil || began == "" {
			return done, err
		}
		c.Began = began
		if err := ls.write(c); err != nil {
			return "", fmt.Errorf("promoted, but recording where its log began failed: %w", err)
		}
		return done, nil
	}
	return msFollow(ctx, a, c.Database)
}

// msRejoin makes a fenced former primary a secondary again, once its log
// is known not to run past the new primary's.
func (j *backupJob) msRejoin(ctx context.Context, ls *clusterLeases, c clusterLease, have bool, p tunnel.PGClusterProbe, g tunnel.GrantCluster) (string, error) {
	if have && c.Fenced && c.FencedTerm >= g.Term {
		return "", fmt.Errorf("this server was fenced in term %d; a rejoin in term %d is older", c.FencedTerm, g.Term)
	}
	if !p.Running {
		unit := p.Unit
		if unit == "" {
			unit = c.Unit
		}
		if unit == "" {
			return "", errors.New("no systemd service to start SQL Server with")
		}
		// The guard would demote it while it comes up; nothing to demote
		// after a fence, which already made it a secondary.
		c.Fenced, c.Until = false, time.Now().Add(2*time.Minute)
		if err := ls.write(c); err != nil {
			return "", err
		}
		if err := j.cfg.Units.run(ctx, "start", unit); err != nil {
			c.Fenced = true
			_ = ls.write(c)
			return "", err
		}
	}
	a, err := msClusterAdmin(ctx, c)
	if err != nil {
		return "", err
	}
	defer a.close()
	if _, err := msDemote(ctx, a, c.Database); err != nil {
		return "", err
	}
	now, _ := msProbe(ctx, a, c.Database)
	errant, err := msErrant(now, g.PrimaryExecuted)
	if err != nil {
		return "", err
	}
	if errant != "" {
		c.Fenced, c.FencedTerm, c.FencedAt = true, g.Term, time.Now().UTC()
		c.Reason = "holds " + errant
		_ = ls.write(c)
		return "", fmt.Errorf("this server holds %s; resuming would throw it away. It stays a suspended secondary: "+
			"take what it holds to the new primary by hand, then rejoin it again", errant)
	}
	done, err := msFollow(ctx, a, c.Database)
	if err != nil {
		return "", err
	}
	if err := ls.remove(c.Port); err != nil {
		return "", err
	}
	return "rejoined: " + done, nil
}
