-- Rolling upgrades of a cluster's Postgres packages (db_cluster_upgrade.go):
-- one member at a time, replicas first, then a switchover so the primary is
-- upgraded as a replica. The plan and how far it got are kept on the
-- cluster, so the console can show it and a second one cannot start.
--
-- Nothing here changes a row that exists: one new column with a default.
ALTER TABLE database_clusters ADD COLUMN IF NOT EXISTS upgrade JSONB NOT NULL DEFAULT '{}'
    CHECK (jsonb_typeof(upgrade) = 'object');
