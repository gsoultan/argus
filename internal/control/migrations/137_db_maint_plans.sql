-- Maintenance plans (the project's db-maintenance design, PR 3): work that
-- runs itself inside a weekly window on the database's server clock, such as
-- "vacuum where dead rows are due, Sundays 02:00 for three hours". See
-- maint_plans.go.
--
-- A plan's approval is its creation or change, recorded with its version;
-- the runs it starts need none of their own. Where a database's changes wait
-- for approval, a change waits in pending until it is decided.
--
-- New tables and nullable columns only, and the state check of runs widened:
-- nothing to rewrite on a populated database.

CREATE TABLE IF NOT EXISTS db_maint_plans (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    database_id   UUID NOT NULL REFERENCES databases(id) ON DELETE CASCADE,
    name          TEXT NOT NULL,
    -- Goes up by one with every change that takes effect.
    version       INTEGER NOT NULL DEFAULT 1,
    enabled       BOOLEAN NOT NULL DEFAULT true,
    -- 0 = Sunday, like package windows; minutes after midnight, server time.
    window_days   INTEGER[] NOT NULL,
    window_start  INTEGER NOT NULL CHECK (window_start BETWEEN 0 AND 1439),
    window_len    INTEGER NOT NULL CHECK (window_len BETWEEN 30 AND 720),
    -- What it fixes: [{"rule": "dead-rows"}, ...], from the Due rules.
    work          JSONB NOT NULL DEFAULT '[]',
    -- A change waiting for approval, as the whole plan it would become, and
    -- the request it waits on.
    pending       JSONB,
    request_id    UUID,
    -- Who made the version in force, and who approved it.
    changed_by    TEXT NOT NULL,
    approved_by   TEXT,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS db_maint_plans_database ON db_maint_plans (database_id);
CREATE INDEX IF NOT EXISTS db_maint_plans_request ON db_maint_plans (request_id) WHERE request_id IS NOT NULL;

-- A run a plan started, and the window it ran in; or a single run sent to
-- the next window, which waits as 'scheduled' until not_before.
ALTER TABLE db_maint_runs ADD COLUMN IF NOT EXISTS plan_id UUID REFERENCES db_maint_plans(id) ON DELETE SET NULL;
ALTER TABLE db_maint_runs ADD COLUMN IF NOT EXISTS plan_version INTEGER;
ALTER TABLE db_maint_runs ADD COLUMN IF NOT EXISTS window_start TIMESTAMPTZ;
ALTER TABLE db_maint_runs ADD COLUMN IF NOT EXISTS window_end TIMESTAMPTZ;

ALTER TABLE db_maint_runs DROP CONSTRAINT IF EXISTS db_maint_runs_state_check;
ALTER TABLE db_maint_runs ADD CONSTRAINT db_maint_runs_state_check CHECK (state IN ('waiting', 'scheduled', 'queued',
    'running', 'cancelling', 'done', 'failed', 'cancelled', 'denied', 'interrupted', 'skipped'));

CREATE INDEX IF NOT EXISTS db_maint_runs_scheduled ON db_maint_runs (database_id, window_start) WHERE state = 'scheduled';
CREATE INDEX IF NOT EXISTS db_maint_runs_plan ON db_maint_runs (plan_id, window_start) WHERE plan_id IS NOT NULL;
