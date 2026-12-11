-- Database maintenance runs (the project's db-maintenance design): one
-- statement on one target (VACUUM, ANALYZE, REINDEX CONCURRENTLY on
-- Postgres first), run by the agent on the database's server as its admin
-- account, with progress, a cancel and a history. See maint.go.
--
-- The plans that run them in a maintenance window, and the survey that says
-- what is due, come in later migrations. Only a new table here: nothing to
-- rewrite on a populated database.

CREATE TABLE IF NOT EXISTS db_maint_runs (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    database_id   UUID NOT NULL REFERENCES databases(id) ON DELETE CASCADE,
    -- tunnel.MaintPGVacuum and friends, and what it works on:
    -- {schema, table, index}.
    kind          TEXT NOT NULL,
    target        JSONB NOT NULL DEFAULT '{}',
    -- Exactly what was approved and sent (tunnel.MaintText).
    statement     TEXT NOT NULL,
    weight        TEXT NOT NULL CHECK (weight IN ('light', 'heavy', 'locks', 'drops')),
    state         TEXT NOT NULL CHECK (state IN ('waiting', 'queued', 'running', 'cancelling',
                      'done', 'failed', 'cancelled', 'denied', 'interrupted')),
    -- Where it is, or where it failed, and why.
    stage         TEXT NOT NULL DEFAULT '',
    error         TEXT NOT NULL DEFAULT '',
    requested_by  TEXT NOT NULL,
    -- The approval it waited for, when it did.
    request_id    UUID,
    decided_by    TEXT,
    cancelled_by  TEXT,
    -- The last progress sample (tunnel.MaintProgress); the drawer polls it.
    progress      JSONB,
    bytes_before  BIGINT NOT NULL DEFAULT 0,
    bytes_after   BIGINT NOT NULL DEFAULT 0,
    -- The invalid copies a cancelled rebuild left that were dropped, or why
    -- they could not be.
    cleaned_up    JSONB NOT NULL DEFAULT '[]',
    cleanup_error TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at    TIMESTAMPTZ,
    finished_at   TIMESTAMPTZ,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS db_maint_runs_history ON db_maint_runs (database_id, created_at DESC);
CREATE INDEX IF NOT EXISTS db_maint_runs_request ON db_maint_runs (request_id) WHERE request_id IS NOT NULL;
-- One statement at a time on a database: two would only compete for the
-- same disk, and their progress would be hard to read.
CREATE UNIQUE INDEX IF NOT EXISTS db_maint_runs_one_active ON db_maint_runs (database_id)
    WHERE state IN ('queued', 'running', 'cancelling');
