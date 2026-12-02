-- A reader catching up, and one that keeps starting over (cdc_catchup.go).
-- A logical slot's reader that comes back reads the WAL it missed first;
-- one that reconnects before confirming anything reads it again from the
-- slot's restart_lsn every time, and never catches up.

ALTER TABLE cdc_slots
    -- The reader's connection at the last reading that saw one: how far its
    -- WAL sender is behind the server, how much it has read since it
    -- connected, and how long ago that was.
    ADD COLUMN IF NOT EXISTS sent_behind   BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS read_bytes    BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS reader_age_s  BIGINT NOT NULL DEFAULT 0,
    -- That connection's backend_start, and the slot's confirmed_flush_lsn as
    -- a byte position: what the next reading compares against.
    ADD COLUMN IF NOT EXISTS reader_start  TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS confirmed_pos BIGINT NOT NULL DEFAULT 0,
    -- Readings in a row that found a new connection with nothing confirmed.
    ADD COLUMN IF NOT EXISTS restarts      INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS restarts_since TIMESTAMPTZ;

-- loop: the reader keeps starting over.
ALTER TABLE cdc_slots DROP CONSTRAINT IF EXISTS cdc_slots_alerted_check;
ALTER TABLE cdc_slots ADD CONSTRAINT cdc_slots_alerted_check CHECK (alerted IN ('', 'idle', 'lost', 'loop'));
