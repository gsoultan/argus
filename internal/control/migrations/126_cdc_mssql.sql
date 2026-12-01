-- The change capture watch on SQL Server (cdc_mssql.go,
-- plans/cdc-watch/design.md picture 03). Change data capture is per
-- database, so its reading is kept per Argus database. The settings stay the
-- server's, on cdc_servers, with two more: whether Argus may start a stopped
-- capture or cleanup job (or SQL Server Agent) by itself, and when a reader
-- counts as away.

ALTER TABLE cdc_servers
    -- Start what stopped and loses nothing: on by default.
    ADD COLUMN IF NOT EXISTS autofix  BOOLEAN NOT NULL DEFAULT true,
    -- A reader away for more than this share of the retention window rings.
    ADD COLUMN IF NOT EXISTS away_pct INT NOT NULL DEFAULT 50 CHECK (away_pct BETWEEN 10 AND 100);

CREATE TABLE IF NOT EXISTS cdc_ms_dbs (
    database_id  UUID PRIMARY KEY REFERENCES databases(id) ON DELETE CASCADE,
    watched_at   TIMESTAMPTZ,
    watch_error  TEXT NOT NULL DEFAULT '',
    -- The last status the agent sent, as it sent it.
    reading      JSONB NOT NULL DEFAULT '{}',
    -- Every reader seen in the last 30 days, with when it was last seen.
    readers      JSONB NOT NULL DEFAULT '[]',
    -- What Argus started by itself, newest first, the last 50.
    restarts     JSONB NOT NULL DEFAULT '[]',
    -- The alerts open, by kind.
    alerted      TEXT[] NOT NULL DEFAULT '{}'
);
