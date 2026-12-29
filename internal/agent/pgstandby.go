package agent

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/gsoultan/caduceus"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
A delayed standby, on the standby itself. recovery_min_apply_delay holds each
change back until it is that old, so a table dropped or rows updated by
mistake on the primary are still there to read here for that long. Pausing
replay keeps the standby as it is while someone copies rows off it; WAL keeps
arriving and waits on this server's disk until replay resumes.

The delay is set with ALTER SYSTEM and a reload: it never needs a restart.
pg_basebackup -R put primary_conninfo in postgresql.auto.conf, and ALTER
SYSTEM rewrites that file keeping it. Each operation refuses a server that is
not in recovery, so none of them can touch a primary.
*/

// standbyDelaySettle is how long a reloaded delay may take to show, and
// standbyPauseSettle how long replay may take to stop once asked.
const (
	standbyDelaySettle = 3 * time.Second
	standbyPauseSettle = 5 * time.Second
)

func standbyDelay(ctx context.Context, conn *caduceus.Conn, delayS int) (tunnel.PGReplicaReplay, error) {
	if delayS < 0 || delayS > tunnel.MaxApplyDelayS {
		return tunnel.PGReplicaReplay{}, errors.New("a standby's delay is between none and a week")
	}
	if err := mustBeStandby(ctx, conn); err != nil {
		return tunnel.PGReplicaReplay{}, err
	}
	stmt := "ALTER SYSTEM RESET recovery_min_apply_delay"
	if delayS > 0 {
		// An integer, never caller text: nothing to quote.
		stmt = "ALTER SYSTEM SET recovery_min_apply_delay = '" + strconv.Itoa(delayS) + "s'"
	}
	if err := execAll(ctx, conn, stmt, "SELECT pg_reload_conf()"); err != nil {
		return tunnel.PGReplicaReplay{}, err
	}
	// The reload reaches this backend between statements; read until it
	// shows, so the answer is the delay in force and not the one asked for.
	deadline := time.Now().Add(standbyDelaySettle)
	for {
		r, err := standbyReplay(ctx, conn)
		if err != nil || r.ApplyDelayS == delayS || time.Now().After(deadline) {
			if err == nil && r.ApplyDelayS != delayS {
				err = errors.New("the delay was written to postgresql.auto.conf but Postgres still applies " +
					strconv.Itoa(r.ApplyDelayS) + "s; a setting in postgresql.conf or the command line may override it")
			}
			return r, err
		}
		select {
		case <-ctx.Done():
			return r, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func standbyPause(ctx context.Context, conn *caduceus.Conn, pause bool) (tunnel.PGReplicaReplay, error) {
	if err := mustBeStandby(ctx, conn); err != nil {
		return tunnel.PGReplicaReplay{}, err
	}
	stmt := "SELECT pg_wal_replay_resume()"
	if pause {
		stmt = "SELECT pg_wal_replay_pause()"
	}
	if err := execAll(ctx, conn, stmt); err != nil {
		return tunnel.PGReplicaReplay{}, err
	}
	if !pause {
		return standbyReplay(ctx, conn)
	}
	// A pause is a request: replay stops at its next record. Until it has,
	// a change may still be applied, so "paused" is said only once it is
	// (Postgres 14 and later tell the two apart; older ones do not).
	deadline := time.Now().Add(standbyPauseSettle)
	for {
		r, err := standbyReplay(ctx, conn)
		if err != nil || r.Paused || time.Now().After(deadline) {
			if err == nil && !r.Paused {
				err = errors.New("asked Postgres to pause replay, but it has not stopped yet; read it again in a moment")
			}
			return r, err
		}
		select {
		case <-ctx.Done():
			return r, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func mustBeStandby(ctx context.Context, conn *caduceus.Conn) error {
	v, err := row(ctx, conn, `SELECT pg_is_in_recovery()`)
	if err != nil {
		return err
	}
	if v == nil || string(v[0]) != "t" {
		return errors.New("this Postgres is not a standby (it is not in recovery); Argus changes replay only on a standby")
	}
	return nil
}

func standbyReplay(ctx context.Context, conn *caduceus.Conn) (tunnel.PGReplicaReplay, error) {
	v, err := row(ctx, conn, `SELECT pg_is_in_recovery(),
		CASE WHEN NOT pg_is_in_recovery() THEN false
		     WHEN current_setting('server_version_num')::int >= 140000 THEN pg_get_wal_replay_pause_state() = 'paused'
		     ELSE pg_is_wal_replay_paused() END,
		(SELECT setting FROM pg_settings WHERE name = 'recovery_min_apply_delay'),
		coalesce(to_char(pg_last_xact_replay_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), ''),
		coalesce(pg_last_wal_receive_lsn()::text, ''), coalesce(pg_last_wal_replay_lsn()::text, '')`)
	if err != nil {
		return tunnel.PGReplicaReplay{}, err
	}
	if v == nil {
		return tunnel.PGReplicaReplay{}, errors.New("Postgres answered nothing")
	}
	ms, _ := strconv.Atoi(string(v[2]))
	return tunnel.PGReplicaReplay{InRecovery: string(v[0]) == "t", Paused: string(v[1]) == "t", ApplyDelayS: ms / 1000,
		ReplayedAt: string(v[3]), ReceivedLSN: string(v[4]), ReplayedLSN: string(v[5])}, nil
}
