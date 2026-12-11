-- The maintenance survey and the Due list (db-maintenance design, PR 2).
--
-- db_maint_survey keeps each database's latest survey: what the agent read
-- from Postgres's statistics, bounded (tunnel.MaintSurveyMax per list). The
-- Due list is worked out from it in Go whenever it is read, so a change to
-- the rules needs no backfill. alerted holds the subjects of the bell
-- alerts this survey has open, so a later survey closes what has cleared.
--
-- A run's options are a kind's settings (pg.autovacuum's table storage
-- parameters); undo is the options that put them back as they were, read
-- from the survey when the run was asked for.
--
-- Only additions: a new table and two columns with defaults, nothing to
-- rewrite on a populated database.

CREATE TABLE IF NOT EXISTS db_maint_survey (
    database_id UUID PRIMARY KEY REFERENCES databases(id) ON DELETE CASCADE,
    read_at     TIMESTAMPTZ,
    facts       JSONB,
    -- Why the last attempt failed, and when; the facts above stay as the
    -- last good reading.
    error       TEXT NOT NULL DEFAULT '',
    tried_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    alerted     TEXT[] NOT NULL DEFAULT '{}'
);

ALTER TABLE db_maint_runs ADD COLUMN IF NOT EXISTS options JSONB NOT NULL DEFAULT '{}';
ALTER TABLE db_maint_runs ADD COLUMN IF NOT EXISTS undo JSONB;
