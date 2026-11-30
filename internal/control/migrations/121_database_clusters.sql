-- Clusters: a Postgres primary and the streaming replicas Argus made of it,
-- failing over to one another (db_cluster*.go). The decision is nextar's
-- pkg/ha; Argus is the witness among the voters, and each member's agent
-- carries out the steps on its own server.
--
-- Nothing here changes a row that exists: two new tables, a new column with
-- a default, and a widened CHECK.

-- A replica that was promoted keeps its row, as history, in state
-- 'promoted'. A rejoin is a replica made of a former primary.
ALTER TABLE database_replicas DROP CONSTRAINT IF EXISTS database_replicas_state_check;
ALTER TABLE database_replicas ADD CONSTRAINT database_replicas_state_check
    CHECK (state IN ('pending', 'denied', 'cancelled', 'running', 'done', 'failed', 'promoted'));
ALTER TABLE database_replicas ADD COLUMN IF NOT EXISTS rejoin BOOLEAN NOT NULL DEFAULT false;

CREATE TABLE IF NOT EXISTS database_clusters (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    -- The member that is primary now; it moves with every failover.
    primary_database_id UUID NOT NULL UNIQUE REFERENCES databases(id) ON DELETE CASCADE,
    -- Off until a person turns it on: then a primary that a majority of
    -- voters lose for failover_after_s is replaced without asking.
    auto_failover       BOOLEAN NOT NULL DEFAULT false,
    failover_after_s    INT NOT NULL DEFAULT 30 CHECK (failover_after_s BETWEEN 10 AND 240),
    -- A replica further behind than this is never promoted automatically.
    max_lag_bytes       BIGINT NOT NULL DEFAULT 16777216 CHECK (max_lag_bytes >= 0),
    -- Moving back to the preferred member, as a switchover, inside a daily
    -- window "HH:MM-HH:MM" (UTC); empty is any time.
    auto_failback       BOOLEAN NOT NULL DEFAULT false,
    failback_window     TEXT NOT NULL DEFAULT ''
                        CHECK (failback_window = '' OR failback_window ~ '^[0-2][0-9]:[0-5][0-9]-[0-2][0-9]:[0-5][0-9]$'),
    -- Every promotion starts a new term.
    term                BIGINT NOT NULL DEFAULT 1 CHECK (term >= 1),
    lease_until         TIMESTAMPTZ,
    primary_lsn         BIGINT NOT NULL DEFAULT 0,
    -- The witness's own ballot: whether Argus reaches the primary.
    witness_reachable   BOOLEAN NOT NULL DEFAULT true,
    witness_down_since  TIMESTAMPTZ,
    -- The last decision, in words.
    state               TEXT NOT NULL DEFAULT 'healthy'
                        CHECK (state IN ('healthy', 'degraded', 'waiting', 'refused', 'failing_over', 'switching', 'rejoining')),
    reason              TEXT NOT NULL DEFAULT '',
    decided_at          TIMESTAMPTZ,
    -- Set while a failover, switchover or rejoin runs; the watch leaves the
    -- cluster alone meanwhile.
    busy_since          TIMESTAMPTZ,
    created_by          TEXT NOT NULL DEFAULT '',
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS database_cluster_members (
    cluster_id   UUID NOT NULL REFERENCES database_clusters(id) ON DELETE CASCADE,
    -- A database is in one cluster at most.
    database_id  UUID NOT NULL UNIQUE REFERENCES databases(id) ON DELETE CASCADE,
    -- Names the member's replication role and slot when it is a replica:
    -- argus_repl_<name>, argus_replica_<name>.
    name         TEXT NOT NULL CHECK (name ~ '^[a-z][a-z0-9_]{0,39}$'),
    -- Where the other members reach it.
    address      TEXT NOT NULL,
    priority     INT NOT NULL DEFAULT 0 CHECK (priority BETWEEN -1 AND 100),
    preferred    BOOLEAN NOT NULL DEFAULT false,
    role         TEXT NOT NULL DEFAULT 'replica' CHECK (role IN ('primary', 'replica', 'fenced', 'rejoining')),
    -- The latest probe of it, and its ballot.
    probed_at    TIMESTAMPTZ,
    probe_error  TEXT NOT NULL DEFAULT '',
    probe        JSONB NOT NULL DEFAULT '{}',
    reachable    BOOLEAN NOT NULL DEFAULT true,
    down_since   TIMESTAMPTZ,
    PRIMARY KEY (cluster_id, database_id),
    UNIQUE (cluster_id, name)
);
CREATE UNIQUE INDEX IF NOT EXISTS database_cluster_one_preferred
    ON database_cluster_members (cluster_id) WHERE preferred;
