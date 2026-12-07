-- Deleting files that "What uses space" found, from the console.
--
-- A deletion names files from the server's last walk, by path, size and
-- modified time; the agent checks each again just before it goes and leaves
-- alone, saying why, any that changed or are not to be deleted by hand.
-- It may wait for a second admin, as a log cleanup does on the same servers.
--
-- Only a new table: nothing to rewrite on a populated database.

CREATE TABLE IF NOT EXISTS disk_space_runs (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    -- The name the agent reports under, and the server's own name.
    hostname       TEXT NOT NULL,
    asset_hostname TEXT NOT NULL,
    state          TEXT NOT NULL CHECK (state IN ('awaiting_approval', 'queued', 'running', 'done', 'failed',
                       'interrupted', 'cancelled', 'denied')),
    mount          TEXT NOT NULL,
    -- The files asked for, as the walk saw them: [{path, bytes, modified, kind}].
    files          JSONB NOT NULL,
    planned_bytes  BIGINT NOT NULL DEFAULT 0,
    summary        TEXT NOT NULL DEFAULT '',
    requested_by   TEXT NOT NULL,
    requested_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    decided_by     TEXT,
    decided_at     TIMESTAMPTZ,
    -- When the deletion was first put on a heartbeat reply: from then on the
    -- agent may be deleting, so it can no longer be taken back.
    sent_at        TIMESTAMPTZ,
    started_at     TIMESTAMPTZ,
    finished_at    TIMESTAMPTZ,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    message        TEXT NOT NULL DEFAULT '',
    -- What went and what stayed, and why: the record of what was deleted.
    freed          BIGINT NOT NULL DEFAULT 0,
    removed        JSONB NOT NULL DEFAULT '[]',
    skipped        JSONB NOT NULL DEFAULT '[]'
);

CREATE INDEX IF NOT EXISTS disk_space_runs_host ON disk_space_runs (lower(hostname), requested_at DESC);
-- One deletion at a time on a server.
CREATE UNIQUE INDEX IF NOT EXISTS disk_space_runs_one_active ON disk_space_runs (lower(hostname))
    WHERE state IN ('queued', 'running');
