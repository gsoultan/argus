-- A SQL Server restore can stop at a moment inside the chain's last log
-- backup (RESTORE LOG ... STOPAT). stop_at is that moment; NULL restores
-- the whole backup, as every restore did before.
--
-- Only an added, nullable column: nothing here can fail on rows that exist.

ALTER TABLE database_restores ADD COLUMN IF NOT EXISTS stop_at TIMESTAMPTZ;
