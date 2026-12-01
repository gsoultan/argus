-- The change capture watch (cdc_watch.go, plans/cdc-watch/design.md): every
-- few minutes Argus reads each Postgres server's replication slots, who
-- reads each one, and how much WAL each keeps, and rings the bell for a slot
-- nobody reads before it fills the disk.
--
-- A slot belongs to a Postgres server, not to one database in it, so both
-- tables are keyed by the server: its asset and port. Two new tables;
-- nothing that exists is touched.

-- One row per Postgres server watched: its settings and its last reading.
CREATE TABLE IF NOT EXISTS cdc_servers (
    asset_id        UUID NOT NULL REFERENCES assets(id) ON DELETE CASCADE,
    port            INT NOT NULL CHECK (port > 0 AND port <= 65535),
    -- When to ring the bell: a slot with no reader for this long, a slot
    -- keeping more than this, the disk less than this from full.
    idle_min        INT NOT NULL DEFAULT 30 CHECK (idle_min BETWEEN 5 AND 10080),
    keep_gb         INT NOT NULL DEFAULT 10 CHECK (keep_gb BETWEEN 1 AND 100000),
    full_h          INT NOT NULL DEFAULT 24 CHECK (full_h BETWEEN 1 AND 720),
    -- The disk guard, off until an admin turns it on: drop a slot nobody
    -- has read for guard_idle_h once the disk is less than guard_full_h
    -- from full.
    guard           BOOLEAN NOT NULL DEFAULT false,
    guard_full_h    INT NOT NULL DEFAULT 2 CHECK (guard_full_h BETWEEN 1 AND 48),
    guard_idle_h    INT NOT NULL DEFAULT 24 CHECK (guard_idle_h BETWEEN 1 AND 720),
    settings_by     TEXT NOT NULL DEFAULT '',
    settings_at     TIMESTAMPTZ,
    -- The last reading.
    watched_at      TIMESTAMPTZ,
    watch_error     TEXT NOT NULL DEFAULT '',
    version         TEXT NOT NULL DEFAULT '',
    wal_level       TEXT NOT NULL DEFAULT '',
    max_slots       INT NOT NULL DEFAULT 0,
    keep_limit      BIGINT NOT NULL DEFAULT -1,
    standbys        INT NOT NULL DEFAULT 0,
    in_recovery     BOOLEAN NOT NULL DEFAULT false,
    wal_free        BIGINT NOT NULL DEFAULT 0,
    wal_disk        BIGINT NOT NULL DEFAULT 0,
    -- Tables a publication covers that UPDATE and DELETE fail on, as
    -- "database: schema.table".
    unkeyed         TEXT[] NOT NULL DEFAULT '{}',
    -- The disk-full alert is open.
    full_alerted    BOOLEAN NOT NULL DEFAULT false,
    PRIMARY KEY (asset_id, port)
);

-- One row per slot Argus has seen on a watched server. A slot that is gone
-- keeps its row, with gone_at, for a week, so "dropped" can be said.
CREATE TABLE IF NOT EXISTS cdc_slots (
    asset_id        UUID NOT NULL REFERENCES assets(id) ON DELETE CASCADE,
    port            INT NOT NULL,
    name            TEXT NOT NULL,
    slot_type       TEXT NOT NULL DEFAULT '',
    plugin          TEXT NOT NULL DEFAULT '',
    database        TEXT NOT NULL DEFAULT '',
    active          BOOLEAN NOT NULL DEFAULT false,
    wal_status      TEXT NOT NULL DEFAULT '',
    retained_bytes  BIGINT NOT NULL DEFAULT 0,
    lag_bytes       BIGINT NOT NULL DEFAULT -1,
    failover        BOOLEAN,
    spill_bytes     BIGINT NOT NULL DEFAULT 0,
    -- The reader, now or the last one seen: application_name, address,
    -- role. Kept when it goes, so an idle slot can say who used to read it.
    reader_app      TEXT NOT NULL DEFAULT '',
    reader_addr     TEXT NOT NULL DEFAULT '',
    reader_user     TEXT NOT NULL DEFAULT '',
    first_seen      TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_read_at    TIMESTAMPTZ,
    -- Since when nobody reads it; null while read.
    idle_since      TIMESTAMPTZ,
    -- WAL growth, bytes an hour, from the last two readings.
    prev_retained   BIGINT,
    prev_at         TIMESTAMPTZ,
    growth_bph      BIGINT NOT NULL DEFAULT 0,
    -- The alert open for it: '', idle (no reader, or keeps too much) or
    -- lost (can never resume).
    alerted         TEXT NOT NULL DEFAULT '' CHECK (alerted IN ('', 'idle', 'lost')),
    quiet_until     TIMESTAMPTZ,
    quiet_by        TEXT NOT NULL DEFAULT '',
    gone_at         TIMESTAMPTZ,
    PRIMARY KEY (asset_id, port, name)
);
