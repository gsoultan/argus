-- Backup types (backups.go): a full holds everything; a differential what
-- changed since the full of its chain; an incremental what changed since the
-- backup before it. On Postgres the two that build on another are physical
-- (pg_basebackup --incremental, Postgres 17+), and so is a full they build
-- on; a logical full (pg_dump of the one database) is a chain of one.
--
-- base_id is the backup this one builds on, chain_id the full that starts
-- its chain (its own id for a full). No foreign keys: a deleted backup's row
-- is kept with state 'deleted', and retention removes whole chains.
--
-- The schedule keeps every/at_* as the full's rhythm and gains one each for
-- differentials and incrementals, off by default, so every schedule that
-- exists reads as it did: a full on its rhythm.
--
-- Only new columns with defaults: nothing that exists is rewritten.
ALTER TABLE database_backups
    ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'full'
        CONSTRAINT database_backups_kind_check CHECK (kind IN ('full', 'differential', 'incremental')),
    ADD COLUMN IF NOT EXISTS format TEXT NOT NULL DEFAULT 'logical'
        CONSTRAINT database_backups_format_check CHECK (format IN ('logical', 'physical')),
    ADD COLUMN IF NOT EXISTS base_id UUID,
    ADD COLUMN IF NOT EXISTS chain_id UUID,
    ADD COLUMN IF NOT EXISTS note TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS database_backups_chain_idx ON database_backups (chain_id) WHERE chain_id IS NOT NULL;

ALTER TABLE database_backup_schedules
    ADD COLUMN IF NOT EXISTS diff_every TEXT NOT NULL DEFAULT 'off'
        CONSTRAINT database_backup_schedules_diff_every_check CHECK (diff_every IN ('off', 'hourly', 'daily', 'weekly')),
    ADD COLUMN IF NOT EXISTS diff_hour INTEGER NOT NULL DEFAULT 2
        CONSTRAINT database_backup_schedules_diff_hour_check CHECK (diff_hour >= 0 AND diff_hour <= 23),
    ADD COLUMN IF NOT EXISTS diff_minute INTEGER NOT NULL DEFAULT 0
        CONSTRAINT database_backup_schedules_diff_minute_check CHECK (diff_minute >= 0 AND diff_minute <= 59),
    ADD COLUMN IF NOT EXISTS diff_weekday INTEGER NOT NULL DEFAULT 0
        CONSTRAINT database_backup_schedules_diff_weekday_check CHECK (diff_weekday >= 0 AND diff_weekday <= 6),
    ADD COLUMN IF NOT EXISTS diff_next_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS incr_every TEXT NOT NULL DEFAULT 'off'
        CONSTRAINT database_backup_schedules_incr_every_check CHECK (incr_every IN ('off', 'hourly', 'daily', 'weekly')),
    ADD COLUMN IF NOT EXISTS incr_hour INTEGER NOT NULL DEFAULT 2
        CONSTRAINT database_backup_schedules_incr_hour_check CHECK (incr_hour >= 0 AND incr_hour <= 23),
    ADD COLUMN IF NOT EXISTS incr_minute INTEGER NOT NULL DEFAULT 0
        CONSTRAINT database_backup_schedules_incr_minute_check CHECK (incr_minute >= 0 AND incr_minute <= 59),
    ADD COLUMN IF NOT EXISTS incr_weekday INTEGER NOT NULL DEFAULT 0
        CONSTRAINT database_backup_schedules_incr_weekday_check CHECK (incr_weekday >= 0 AND incr_weekday <= 6),
    ADD COLUMN IF NOT EXISTS incr_next_at TIMESTAMPTZ;
