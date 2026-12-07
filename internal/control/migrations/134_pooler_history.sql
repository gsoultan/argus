-- How each argus-dbproxy service on a server has done over time: a
-- database's own pool (Databases > Pooling) or a proxy in front of other
-- servers (the server's Database proxy tab). Each report rides the
-- heartbeat's usage, about once a minute, and is folded into a 5-minute
-- bucket per server and port with the heartbeat that carries it, kept 30
-- days like usage_history. See pooler_history.go.
--
-- Only a new table: nothing to rewrite on a populated database.

CREATE TABLE IF NOT EXISTS pooler_history (
    hostname     TEXT        NOT NULL,
    port         INTEGER     NOT NULL,
    bucket       TIMESTAMPTZ NOT NULL,
    -- 'pool' or 'proxy', and a pool's database, as last reported.
    kind         TEXT        NOT NULL,
    database     TEXT        NOT NULL DEFAULT '',
    samples      INTEGER     NOT NULL DEFAULT 0,
    -- Reports in which the service answered.
    running_n    INTEGER     NOT NULL DEFAULT 0,
    -- Its share of the server's processor: sum and count for the average,
    -- and the busiest report.
    cpu_sum      DOUBLE PRECISION NOT NULL DEFAULT 0,
    cpu_n        INTEGER     NOT NULL DEFAULT 0,
    cpu_max      REAL,
    -- The most at once in the bucket.
    mem_max      BIGINT,
    fds_max      INTEGER,
    fd_limit     INTEGER,
    clients_max  INTEGER,
    servers_max  INTEGER,
    in_use_max   INTEGER,
    waiting_max  INTEGER,
    max_conns    INTEGER,
    -- Transactions and queries a second, and the average wait for a server
    -- connection in milliseconds: sums and counts, and the busiest report.
    tps_sum      DOUBLE PRECISION NOT NULL DEFAULT 0,
    qps_sum      DOUBLE PRECISION NOT NULL DEFAULT 0,
    rate_n       INTEGER     NOT NULL DEFAULT 0,
    tps_max      DOUBLE PRECISION,
    qps_max      DOUBLE PRECISION,
    wait_sum     DOUBLE PRECISION NOT NULL DEFAULT 0,
    wait_n       INTEGER     NOT NULL DEFAULT 0,
    wait_max     REAL,
    PRIMARY KEY (hostname, port, bucket)
);
CREATE INDEX IF NOT EXISTS pooler_history_bucket ON pooler_history (bucket);
