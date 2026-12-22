package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gsoultan/caduceus"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The change capture watch's half on the server (see tunnel/pgcdc.go).

cdc-status reads every permanent replication slot with whoever reads it now
(the WAL sender whose pid is the slot's active_pid), how much WAL it keeps,
the server's limits, and the tables a publication covers that UPDATE and
DELETE would fail on. It changes nothing. The agent then measures the disk
pg_wal is on, which the helper cannot (it runs as postgres, and the answer
is the agent's to give).

cdc-drop-slot drops one slot for the disk guard. Postgres refuses a slot in
use; a streaming replica's slot that Argus made is refused here too, since
the replica watch looks after those.
*/

// cdcReplicaSlot begins the slots of the streaming replicas Argus makes.
const cdcReplicaSlot = "argus_replica_"

// cdc runs a change capture step.
func (j *backupJob) cdc(ctx context.Context) tunnel.BackupResult {
	g := *j.b.CDC
	r := j.cfg.Admin(ctx, PGAdminRequest{Op: "cdc-" + g.Op, Database: j.b.Name, Socket: j.socket(),
		Port: j.b.Port, AdminUser: j.b.AdminUser, CDC: &g})
	if !r.OK {
		return j.fail(g.Op, errors.New(r.Error))
	}
	var st tunnel.PGCDCStatus
	if err := json.Unmarshal(r.Data, &st); err != nil {
		return j.fail(g.Op, errors.New("the helper's answer could not be read"))
	}
	if r.DataDir != "" {
		st.WalFreeBytes, st.WalDiskBytes = diskSpace(filepath.Join(r.DataDir, "pg_wal"))
	}
	return tunnel.BackupResult{OK: true, ServerVersion: r.Version, CDC: &st}
}

// pgCDCOp is the helper's side: conn is the postgres account, signed in to
// the job's database.
func pgCDCOp(ctx context.Context, conn *caduceus.Conn, req PGAdminRequest) PGAdminResult {
	version := conn.Wire().ParameterStatus("server_version")
	if err := req.CDC.Validate(); err != nil {
		return PGAdminResult{Error: err.Error(), Version: version}
	}
	if req.Op != "cdc-"+req.CDC.Op {
		return PGAdminResult{Error: "the operation and its step disagree", Version: version}
	}
	var (
		st      tunnel.PGCDCStatus
		dataDir string
		err     error
	)
	switch req.CDC.Op {
	case tunnel.CDCStatus:
		st, dataDir, err = cdcStatus(ctx, conn)
	case tunnel.CDCDropSlot:
		st, err = cdcDropSlot(ctx, conn, req.CDC.Slot)
	default:
		err = fmt.Errorf("Postgres has no %s step", req.CDC.Op)
	}
	if err != nil {
		return PGAdminResult{Error: err.Error(), Version: version}
	}
	st.Version = version
	b, _ := json.Marshal(st)
	return PGAdminResult{OK: true, Version: version, Data: b, DataDir: dataDir}
}

// cdcSlotSQL reads the slots on a server whose version number is v: the
// columns a version lacks read as empty. Beside each slot's reader it reads
// that connection's read position (sent_lsn), where it began (backend_start,
// with its pid) and the slot's confirmed position, which is how the watch
// tells a reader catching up from one that keeps starting over.
func cdcSlotSQL(v int) string {
	walStatus, failover, spill, spillJoin := "''", "NULL::bool", "0::bigint", ""
	if v >= 130000 {
		walStatus = "coalesce(s.wal_status, '')"
	}
	if v >= 140000 {
		spill = "coalesce(st.spill_bytes, 0)::bigint"
		spillJoin = " LEFT JOIN pg_stat_replication_slots st ON st.slot_name = s.slot_name"
	}
	if v >= 170000 {
		failover = "CASE WHEN s.slot_type = 'logical' THEN s.failover END"
	}
	return `WITH here AS (SELECT CASE WHEN pg_is_in_recovery()
			THEN coalesce(pg_last_wal_receive_lsn(), pg_last_wal_replay_lsn()) ELSE pg_current_wal_lsn() END AS lsn)
		SELECT s.slot_name::text, s.slot_type, coalesce(s.plugin::text, ''), coalesce(s.database::text, ''), s.active,
			` + walStatus + `,
			coalesce(pg_wal_lsn_diff(here.lsn, s.restart_lsn)::bigint, 0),
			coalesce(pg_wal_lsn_diff(here.lsn, s.confirmed_flush_lsn)::bigint, -1),
			` + failover + `, ` + spill + `,
			coalesce(r.application_name, ''), coalesce(host(r.client_addr), ''), coalesce(r.usename::text, ''), coalesce(r.state, ''),
			coalesce(pg_wal_lsn_diff(here.lsn, r.sent_lsn)::bigint, -1),
			coalesce(pg_wal_lsn_diff(r.sent_lsn, s.restart_lsn)::bigint, 0),
			coalesce(extract(epoch FROM now() - r.backend_start)::bigint, 0),
			coalesce(r.pid::text || '@' || (extract(epoch FROM r.backend_start) * 1000000)::bigint::text, ''),
			coalesce(pg_wal_lsn_diff(s.confirmed_flush_lsn, '0/0')::bigint, -1)
		FROM pg_replication_slots s CROSS JOIN here
		LEFT JOIN pg_stat_replication r ON r.pid = s.active_pid` + spillJoin + `
		WHERE NOT s.temporary
		ORDER BY s.slot_name
		LIMIT ` + strconv.Itoa(tunnel.MaxCDCSlots)
}

// cdcUnkeyedSQL finds the tables a publication sends updates or deletes of
// that have no key to send them by: REPLICA IDENTITY NOTHING, or DEFAULT
// with no primary key. Postgres refuses UPDATE and DELETE on them.
const cdcUnkeyedSQL = `SELECT DISTINCT quote_ident(pt.schemaname::text) || '.' || quote_ident(pt.tablename::text)
	FROM pg_publication_tables pt
	JOIN pg_publication p ON p.pubname = pt.pubname
	JOIN pg_namespace n ON n.nspname = pt.schemaname
	JOIN pg_class c ON c.relnamespace = n.oid AND c.relname = pt.tablename
	WHERE (p.pubupdate OR p.pubdelete)
	  AND (c.relreplident = 'n' OR (c.relreplident = 'd'
	       AND NOT EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = c.oid AND i.indisprimary)))
	ORDER BY 1`

func cdcStatus(ctx context.Context, conn *caduceus.Conn) (tunnel.PGCDCStatus, string, error) {
	st := tunnel.PGCDCStatus{KeepLimitBytes: -1, Slots: []tunnel.PGCDCSlot{}}
	v, err := row(ctx, conn, `SELECT current_setting('server_version_num')::int, current_setting('wal_level'),
		current_setting('max_replication_slots')::int, current_setting('max_wal_senders')::int,
		coalesce((SELECT setting::bigint FROM pg_settings WHERE name = 'max_slot_wal_keep_size'), -1),
		pg_is_in_recovery(), current_setting('data_directory'),
		(SELECT count(*) FROM pg_stat_replication r WHERE NOT EXISTS (SELECT 1 FROM pg_replication_slots s
			WHERE s.slot_type = 'logical' AND s.active_pid = r.pid))`)
	if err != nil {
		return st, "", err
	}
	if v == nil {
		return st, "", errors.New("the server did not answer")
	}
	num := func(b []byte) int64 { x, _ := strconv.ParseInt(string(b), 10, 64); return x }
	st.VersionNum = int(num(v[0]))
	st.WalLevel = string(v[1])
	st.MaxSlots, st.MaxSenders = int(num(v[2])), int(num(v[3]))
	if mb := num(v[4]); mb >= 0 {
		st.KeepLimitBytes = mb << 20
	}
	st.InRecovery = string(v[5]) == "t"
	dataDir := string(v[6])
	st.Standbys = int(num(v[7]))

	if st.Slots, err = cdcSlots(ctx, conn, st.VersionNum); err != nil {
		return st, dataDir, err
	}
	// How full the connections are rides along: the watch already asks
	// every server every few minutes, on a slot that is there when the rest
	// are not. Not knowing is no reason to fail the slots' reading.
	if c, err := pgConnCount(ctx, conn); err == nil {
		st.Conns = &c
	}

	// The publication check reads this database's catalog; a standby's is
	// the primary's, and is checked there.
	if !st.InRecovery {
		res := pgRead(ctx, conn, cdcUnkeyedSQL+" LIMIT "+strconv.Itoa(tunnel.MaxCDCUnkeyed), nil)
		if res.Err != nil {
			return st, dataDir, fmt.Errorf("reading the published tables: %w", res.Err)
		}
		for _, r := range res.Rows {
			st.Unkeyed = append(st.Unkeyed, string(r[0]))
		}
	}
	return st, dataDir, nil
}

// cdcSlots reads the server's replication slots, temporary ones aside.
func cdcSlots(ctx context.Context, conn *caduceus.Conn, versionNum int) ([]tunnel.PGCDCSlot, error) {
	num := func(b []byte) int64 { x, _ := strconv.ParseInt(string(b), 10, 64); return x }
	res := pgRead(ctx, conn, cdcSlotSQL(versionNum), nil)
	if res.Err != nil {
		return nil, res.Err
	}
	slots := []tunnel.PGCDCSlot{}
	for _, r := range res.Rows {
		sl := tunnel.PGCDCSlot{Name: string(r[0]), Type: string(r[1]), Plugin: string(r[2]), Database: string(r[3]),
			Active: string(r[4]) == "t", WalStatus: string(r[5]), RetainedBytes: num(r[6]), LagBytes: num(r[7]),
			SpillBytes: num(r[9]), ReaderApp: string(r[10]), ReaderAddr: string(r[11]), ReaderUser: string(r[12]),
			ReaderState: string(r[13]), SentBehindBytes: num(r[14]), ReadBytes: max(num(r[15]), 0), ReaderAgeS: num(r[16]),
			ReaderStart: string(r[17]), ConfirmedPos: num(r[18])}
		if r[6] == nil {
			sl.RetainedBytes = 0
		}
		if r[7] == nil || sl.Type != "logical" {
			sl.LagBytes = -1
		}
		if r[8] != nil {
			f := string(r[8]) == "t"
			sl.Failover = &f
		}
		slots = append(slots, sl)
	}
	return slots, nil
}

// listSlots is slot.list: every replication slot on the server now.
func listSlots(ctx context.Context, conn *caduceus.Conn) ([]tunnel.PGCDCSlot, error) {
	v, err := row(ctx, conn, `SELECT current_setting('server_version_num')`)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, errors.New("the server did not answer")
	}
	n, _ := strconv.Atoi(string(v[0]))
	return cdcSlots(ctx, conn, n)
}

func cdcDropSlot(ctx context.Context, conn *caduceus.Conn, slot string) (tunnel.PGCDCStatus, error) {
	var st tunnel.PGCDCStatus
	if strings.HasPrefix(slot, cdcReplicaSlot) {
		return st, errors.New(slot + " belongs to a streaming replica Argus made; remove the replica instead")
	}
	v, err := row(ctx, conn, `SELECT active FROM pg_replication_slots WHERE slot_name = $1 AND NOT temporary`, slot)
	if err != nil {
		return st, err
	}
	if v == nil {
		// Gone already: what was asked is true.
		st.Dropped = slot
		return st, nil
	}
	if string(v[0]) == "t" {
		return st, errors.New(slot + " is being read again, so it was left alone")
	}
	stmt, err := tunnel.PGSlotDropSQL(slot)
	if err != nil {
		return st, err
	}
	if _, err := pgExec(ctx, conn, stmt); err != nil {
		return st, err
	}
	st.Dropped = slot
	return st, nil
}
