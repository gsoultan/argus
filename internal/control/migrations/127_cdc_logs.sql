-- The change capture watch on MySQL / MariaDB and MongoDB (cdc_logs.go,
-- plans/cdc-watch/design.md picture 04). Neither keeps a slot: the binary
-- log and the oplog are the server's, so the reading is kept per server, on
-- its cdc_servers row beside the settings, which these engines share.

ALTER TABLE cdc_servers
    -- The last status the agent sent, as it sent it.
    ADD COLUMN IF NOT EXISTS log_reading JSONB NOT NULL DEFAULT '{}',
    -- Every binlog reader or change stream seen in the last 30 days, with
    -- when it was last seen.
    ADD COLUMN IF NOT EXISTS log_readers JSONB NOT NULL DEFAULT '[]',
    -- The alerts open, by kind.
    ADD COLUMN IF NOT EXISTS log_alerted TEXT[] NOT NULL DEFAULT '{}';
