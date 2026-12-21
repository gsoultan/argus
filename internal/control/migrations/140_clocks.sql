-- Server clocks: what each agent says about its server's clock, how far off
-- it is, and syncs of it from the console (control/clocks.go).
--
-- agents.clock is the last clock beat (tunnel.ClockBeat, without its run);
-- clock_offset_ms is how far the server's clock was from the right time when
-- it arrived, corrected by the control plane's own offset from its reference
-- when that was known (clock_vs_control says it was not, so the offset is
-- against the control plane's clock only).
--
-- Added columns and a new table only: nothing to rewrite on a populated
-- database, and a version from before ignores them.

ALTER TABLE agents ADD COLUMN IF NOT EXISTS clock JSONB;
ALTER TABLE agents ADD COLUMN IF NOT EXISTS clock_offset_ms BIGINT;
ALTER TABLE agents ADD COLUMN IF NOT EXISTS clock_vs_control BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE agents ADD COLUMN IF NOT EXISTS clock_at TIMESTAMPTZ;

CREATE TABLE IF NOT EXISTS clock_syncs (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    -- The name the agent reports under, and the server's own name.
    hostname       TEXT NOT NULL,
    asset_hostname TEXT NOT NULL,
    state          TEXT NOT NULL CHECK (state IN ('awaiting_approval', 'queued', 'running', 'done', 'failed',
                       'cancelled', 'denied')),
    -- Asked by Argus itself, on finding the clock off, rather than a person.
    auto           BOOLEAN NOT NULL DEFAULT false,
    -- Why: the clock as it was found ("4m 10s ahead, network time off").
    reason         TEXT NOT NULL DEFAULT '',
    requested_by   TEXT NOT NULL,
    requested_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    decided_by     TEXT,
    decided_at     TIMESTAMPTZ,
    sent_at        TIMESTAMPTZ,
    finished_at    TIMESTAMPTZ,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    message        TEXT NOT NULL DEFAULT '',
    commands       JSONB NOT NULL DEFAULT '[]'
);

CREATE INDEX IF NOT EXISTS clock_syncs_host ON clock_syncs (lower(hostname), requested_at DESC);
-- One sync at a time on a server, counting one waiting for approval.
CREATE UNIQUE INDEX IF NOT EXISTS clock_syncs_one_active ON clock_syncs (lower(hostname))
    WHERE state IN ('awaiting_approval', 'queued', 'running');
