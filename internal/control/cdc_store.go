package control

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/gsoultan/caduceus"

	"github.com/gsoultan/argus/internal/tunnel"
)

/* ── Store for the change capture watch (cdc_watch.go) ──────────────────── */

// ensureCDCServer makes the server's row, with the default settings, the
// first time it is watched.
func (s *Store) ensureCDCServer(ctx context.Context, k cdcKey) error {
	_, err := s.db(ctx).Exec(ctx, `INSERT INTO cdc_servers (asset_id, port) VALUES ($1::uuid, $2)
		ON CONFLICT (asset_id, port) DO NOTHING`, k.AssetID, k.Port)
	return err
}

// cdcServer reads a server and its slots; a server never watched reads as
// the defaults with no slots.
func (s *Store) cdcServer(ctx context.Context, k cdcKey) (CDCServer, error) {
	srv := CDCServer{AssetID: k.AssetID, Port: k.Port, Settings: DefaultCDCSettings, KeepLimit: -1, Unkeyed: []string{}, Slots: []CDCSlot{}}
	var watchedAt, settingsAt *time.Time
	err := s.db(ctx).QueryRow(ctx, `SELECT a.hostname, c.idle_min, c.keep_gb, c.full_h, c.guard, c.guard_full_h, c.guard_idle_h,
		c.autofix, c.away_pct, c.settings_by, c.settings_at, c.watched_at, c.watch_error, c.version, c.wal_level, c.max_slots, c.keep_limit,
		c.standbys, c.in_recovery, c.wal_free, c.wal_disk, c.unkeyed, c.full_alerted, c.conns_alerted
		FROM cdc_servers c JOIN assets a ON a.id = c.asset_id
		WHERE c.asset_id = $1::uuid AND c.port = $2`, k.AssetID, k.Port).Scan(
		&srv.Hostname, &srv.Settings.IdleMin, &srv.Settings.KeepGB, &srv.Settings.FullH, &srv.Settings.Guard,
		&srv.Settings.GuardFullH, &srv.Settings.GuardIdleH, &srv.Settings.Autofix, &srv.Settings.AwayPct, &srv.Settings.By, &settingsAt, &watchedAt, &srv.WatchError,
		&srv.Version, &srv.WalLevel, &srv.MaxSlots, &srv.KeepLimit, &srv.Standbys, &srv.InRecovery, &srv.WalFree,
		&srv.WalDisk, &srv.Unkeyed, &srv.FullAlerted, &srv.ConnsAlerted)
	if errors.Is(err, caduceus.ErrNoRows) {
		return srv, nil
	}
	if err != nil {
		return srv, err
	}
	srv.WatchedAt, srv.Settings.At = watchedAt, settingsAt
	if srv.Unkeyed == nil {
		srv.Unkeyed = []string{}
	}
	rows, err := s.db(ctx).Query(ctx, `SELECT name, slot_type, plugin, database, active, wal_status, retained_bytes, lag_bytes,
		failover, spill_bytes, reader_app, reader_addr, reader_user, first_seen, last_read_at, idle_since,
		prev_retained, prev_at, growth_bph, alerted, quiet_until, quiet_by, gone_at,
		sent_behind, read_bytes, reader_age_s, reader_start, confirmed_pos, restarts, restarts_since
		FROM cdc_slots WHERE asset_id = $1::uuid AND port = $2 ORDER BY name`, k.AssetID, k.Port)
	if err != nil {
		return srv, err
	}
	defer rows.Close()
	for rows.Next() {
		var sl CDCSlot
		if err := rows.Scan(&sl.Name, &sl.Type, &sl.Plugin, &sl.Database, &sl.Active, &sl.WalStatus, &sl.RetainedBytes,
			&sl.LagBytes, &sl.Failover, &sl.SpillBytes, &sl.ReaderApp, &sl.ReaderAddr, &sl.ReaderUser, &sl.FirstSeen,
			&sl.LastReadAt, &sl.IdleSince, &sl.prevRetained, &sl.prevAt, &sl.GrowthBPH, &sl.Alerted, &sl.QuietUntil,
			&sl.QuietBy, &sl.GoneAt, &sl.SentBehindBytes, &sl.ReadBytes, &sl.ReaderAgeS, &sl.readerStart,
			&sl.confirmedPos, &sl.Restarts, &sl.RestartsSince); err != nil {
			return srv, err
		}
		sl.CatchUp = cdcCatchUp(sl)
		sl.Replica = len(sl.Name) > len(cdcReplicaPrefix) && sl.Name[:len(cdcReplicaPrefix)] == cdcReplicaPrefix
		srv.Slots = append(srv.Slots, sl)
	}
	if err := rows.Err(); err != nil {
		return srv, err
	}
	hours := cdcHoursLeft(srv)
	srv.HoursLeft = hours
	return srv, nil
}

// setCDCError records that the server could not be read; the last reading
// stays, with its time.
func (s *Store) setCDCError(ctx context.Context, k cdcKey, msg string) error {
	_, err := s.db(ctx).Exec(ctx, `UPDATE cdc_servers SET watch_error = $3 WHERE asset_id = $1::uuid AND port = $2`,
		k.AssetID, k.Port, clip(msg, 500))
	return err
}

// saveCDCReading stores a reading and what the watch made of it, in one
// transaction: the server's row, every slot in srv, and nothing else.
func (s *Store) saveCDCReading(ctx context.Context, k cdcKey, r *tunnel.PGCDCStatus, srv CDCServer, now time.Time) error {
	tx, err := s.db(ctx).Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	unkeyed := r.Unkeyed
	if unkeyed == nil {
		unkeyed = []string{}
	}
	if _, err := tx.Exec(ctx, `UPDATE cdc_servers SET watched_at = $3, watch_error = '', version = $4, wal_level = $5,
		max_slots = $6, keep_limit = $7, standbys = $8, in_recovery = $9, wal_free = $10, wal_disk = $11,
		unkeyed = $12, full_alerted = $13, conns_alerted = $14
		WHERE asset_id = $1::uuid AND port = $2`, k.AssetID, k.Port, now, r.Version, r.WalLevel, r.MaxSlots,
		r.KeepLimitBytes, r.Standbys, r.InRecovery, r.WalFreeBytes, r.WalDiskBytes, unkeyed, srv.FullAlerted, srv.ConnsAlerted); err != nil {
		return err
	}
	names := make([]string, 0, len(srv.Slots))
	for _, sl := range srv.Slots {
		names = append(names, sl.Name)
		if _, err := tx.Exec(ctx, `INSERT INTO cdc_slots (asset_id, port, name, slot_type, plugin, database, active,
			wal_status, retained_bytes, lag_bytes, failover, spill_bytes, reader_app, reader_addr, reader_user,
			first_seen, last_read_at, idle_since, prev_retained, prev_at, growth_bph, alerted, quiet_until, quiet_by, gone_at,
			sent_behind, read_bytes, reader_age_s, reader_start, confirmed_pos, restarts, restarts_since)
			VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25,
				$26, $27, $28, $29, $30, $31, $32)
			ON CONFLICT (asset_id, port, name) DO UPDATE SET slot_type = EXCLUDED.slot_type, plugin = EXCLUDED.plugin,
			database = EXCLUDED.database, active = EXCLUDED.active, wal_status = EXCLUDED.wal_status,
			retained_bytes = EXCLUDED.retained_bytes, lag_bytes = EXCLUDED.lag_bytes, failover = EXCLUDED.failover,
			spill_bytes = EXCLUDED.spill_bytes, reader_app = EXCLUDED.reader_app, reader_addr = EXCLUDED.reader_addr,
			reader_user = EXCLUDED.reader_user, first_seen = EXCLUDED.first_seen, last_read_at = EXCLUDED.last_read_at,
			idle_since = EXCLUDED.idle_since, prev_retained = EXCLUDED.prev_retained, prev_at = EXCLUDED.prev_at,
			growth_bph = EXCLUDED.growth_bph, alerted = EXCLUDED.alerted, quiet_until = EXCLUDED.quiet_until,
			quiet_by = EXCLUDED.quiet_by, gone_at = EXCLUDED.gone_at, sent_behind = EXCLUDED.sent_behind,
			read_bytes = EXCLUDED.read_bytes, reader_age_s = EXCLUDED.reader_age_s, reader_start = EXCLUDED.reader_start,
			confirmed_pos = EXCLUDED.confirmed_pos, restarts = EXCLUDED.restarts, restarts_since = EXCLUDED.restarts_since`,
			k.AssetID, k.Port, sl.Name, sl.Type, sl.Plugin, sl.Database, sl.Active, sl.WalStatus, sl.RetainedBytes,
			sl.LagBytes, sl.Failover, sl.SpillBytes, sl.ReaderApp, sl.ReaderAddr, sl.ReaderUser, sl.FirstSeen,
			sl.LastReadAt, sl.IdleSince, sl.prevRetained, sl.prevAt, sl.GrowthBPH, sl.Alerted, sl.QuietUntil,
			sl.QuietBy, sl.GoneAt, sl.SentBehindBytes, sl.ReadBytes, sl.ReaderAgeS, sl.readerStart, sl.confirmedPos,
			sl.Restarts, sl.RestartsSince); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM cdc_slots WHERE asset_id = $1::uuid AND port = $2 AND NOT (name = ANY($3))`,
		k.AssetID, k.Port, names); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// setCDCSettings stores a server's settings.
func (s *Store) setCDCSettings(ctx context.Context, k cdcKey, set CDCSettings, by string) error {
	if err := s.ensureCDCServer(ctx, k); err != nil {
		return err
	}
	_, err := s.db(ctx).Exec(ctx, `UPDATE cdc_servers SET idle_min = $3, keep_gb = $4, full_h = $5, guard = $6,
		guard_full_h = $7, guard_idle_h = $8, settings_by = $9, settings_at = now(), autofix = $10, away_pct = $11
		WHERE asset_id = $1::uuid AND port = $2`, k.AssetID, k.Port, set.IdleMin, set.KeepGB, set.FullH, set.Guard,
		set.GuardFullH, set.GuardIdleH, by, set.Autofix, set.AwayPct)
	return err
}

// ErrCDCSlotNotFound is a slot the watch has not seen on that server.
var ErrCDCSlotNotFound = errors.New("no such slot on this server")

// quietCDCSlot stops the bell for one slot until until; a zero until
// lets it ring again.
func (s *Store) quietCDCSlot(ctx context.Context, k cdcKey, slot string, until *time.Time, by string) error {
	tag, err := s.db(ctx).Exec(ctx, `UPDATE cdc_slots SET quiet_until = $4, quiet_by = $5,
		alerted = CASE WHEN $4::timestamptz IS NOT NULL AND alerted = 'idle' THEN '' ELSE alerted END
		WHERE asset_id = $1::uuid AND port = $2 AND name = $3`, k.AssetID, k.Port, slot, until, by)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrCDCSlotNotFound
	}
	return nil
}

// cdcReaderHosts names the Argus servers at the given addresses.
func (s *Store) cdcReaderHosts(ctx context.Context, addrs []string) (map[string]string, error) {
	out := map[string]string{}
	if len(addrs) == 0 {
		return out, nil
	}
	rows, err := s.db(ctx).Query(ctx, `SELECT address, hostname FROM assets WHERE address = ANY($1) AND archived_at IS NULL`, addrs)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var a, h string
		if err := rows.Scan(&a, &h); err != nil {
			return out, err
		}
		out[a] = h
	}
	return out, rows.Err()
}

/* ── SQL Server (cdc_mssql.go) ─────────────────────────────────────────── */

// cdcMSDatabase reads a SQL Server database's last reading; one never read
// reads as empty.
func (s *Store) cdcMSDatabase(ctx context.Context, id string) (CDCMSDatabase, error) {
	out := CDCMSDatabase{Readers: []CDCMSReader{}, Restarts: []CDCMSRestart{}, Alerted: []string{}}
	var reading, readers, restarts []byte
	err := s.db(ctx).QueryRow(ctx, `SELECT watched_at, watch_error, reading, readers, restarts, alerted
		FROM cdc_ms_dbs WHERE database_id = $1::uuid`, id).Scan(&out.WatchedAt, &out.WatchError, &reading, &readers, &restarts, &out.Alerted)
	if errors.Is(err, caduceus.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if len(reading) > 2 {
		var st tunnel.MSCDCStatus
		if json.Unmarshal(reading, &st) == nil {
			out.Reading = &st
		}
	}
	_ = json.Unmarshal(readers, &out.Readers)
	_ = json.Unmarshal(restarts, &out.Restarts)
	if out.Readers == nil {
		out.Readers = []CDCMSReader{}
	}
	if out.Restarts == nil {
		out.Restarts = []CDCMSRestart{}
	}
	if out.Alerted == nil {
		out.Alerted = []string{}
	}
	return out, nil
}

// setCDCMSError records that a SQL Server database could not be read; the
// last reading stays.
func (s *Store) setCDCMSError(ctx context.Context, id, msg string) error {
	_, err := s.db(ctx).Exec(ctx, `INSERT INTO cdc_ms_dbs (database_id, watch_error) VALUES ($1::uuid, $2)
		ON CONFLICT (database_id) DO UPDATE SET watch_error = EXCLUDED.watch_error`, id, clip(msg, 500))
	return err
}

// saveCDCMS stores a reading of a SQL Server database.
func (s *Store) saveCDCMS(ctx context.Context, id string, d CDCMSDatabase, now time.Time) error {
	reading, err := json.Marshal(d.Reading)
	if err != nil {
		return err
	}
	readers, _ := json.Marshal(d.Readers)
	restarts, _ := json.Marshal(d.Restarts)
	_, err = s.db(ctx).Exec(ctx, `INSERT INTO cdc_ms_dbs (database_id, watched_at, watch_error, reading, readers, restarts, alerted)
		VALUES ($1::uuid, $2, '', $3::jsonb, $4::jsonb, $5::jsonb, $6)
		ON CONFLICT (database_id) DO UPDATE SET watched_at = EXCLUDED.watched_at, watch_error = '', reading = EXCLUDED.reading,
			readers = EXCLUDED.readers, restarts = EXCLUDED.restarts, alerted = EXCLUDED.alerted`,
		id, now, string(reading), string(readers), string(restarts), d.Alerted)
	return err
}

/* ── MySQL and MongoDB (cdc_logs.go) ───────────────────────────────────── */

// cdcLogServer reads a MySQL or MongoDB server's last reading; one never
// read reads as empty.
func (s *Store) cdcLogServer(ctx context.Context, k cdcKey, engine string) (CDCLogServer, error) {
	out := CDCLogServer{Readers: []CDCLogReader{}, Alerted: []string{}}
	var reading, readers []byte
	err := s.db(ctx).QueryRow(ctx, `SELECT watched_at, watch_error, log_reading, log_readers, log_alerted
		FROM cdc_servers WHERE asset_id = $1::uuid AND port = $2`, k.AssetID, k.Port).Scan(
		&out.WatchedAt, &out.WatchError, &reading, &readers, &out.Alerted)
	if errors.Is(err, caduceus.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	cdcLogReading(engine, reading, &out)
	_ = json.Unmarshal(readers, &out.Readers)
	if out.Readers == nil {
		out.Readers = []CDCLogReader{}
	}
	if out.Alerted == nil {
		out.Alerted = []string{}
	}
	return out, nil
}

// saveCDCLog stores a reading of a MySQL or MongoDB server.
func (s *Store) saveCDCLog(ctx context.Context, k cdcKey, d CDCLogServer, now time.Time) error {
	var (
		reading []byte
		version string
		err     error
	)
	switch {
	case d.My != nil:
		reading, err = json.Marshal(d.My)
		version = d.My.Version
	case d.Mongo != nil:
		reading, err = json.Marshal(d.Mongo)
		version = d.Mongo.Version
	default:
		reading = []byte("{}")
	}
	if err != nil {
		return err
	}
	readers, err := json.Marshal(d.Readers)
	if err != nil {
		return err
	}
	alerted := d.Alerted
	if alerted == nil {
		alerted = []string{}
	}
	_, err = s.db(ctx).Exec(ctx, `UPDATE cdc_servers SET watched_at = $3, watch_error = '', version = $4,
		log_reading = $5::jsonb, log_readers = $6::jsonb, log_alerted = $7
		WHERE asset_id = $1::uuid AND port = $2`, k.AssetID, k.Port, now, version, string(reading), string(readers), alerted)
	return err
}
