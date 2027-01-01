-- A backup on its way to where it is kept (backup_stream.go): what to remove
-- there if the control plane ends before the backup does, as JSON. '' is
-- nothing. Constant defaults add the columns without rewriting a populated
-- table.
ALTER TABLE database_backups ADD COLUMN IF NOT EXISTS unfinished TEXT NOT NULL DEFAULT '';

-- A scheduled backup that failed on the way is tried again before the next
-- one is due: when, what kind, and how many times it has been.
ALTER TABLE database_backup_schedules ADD COLUMN IF NOT EXISTS retry_at TIMESTAMPTZ;
ALTER TABLE database_backup_schedules ADD COLUMN IF NOT EXISTS retry_kind TEXT NOT NULL DEFAULT '';
ALTER TABLE database_backup_schedules ADD COLUMN IF NOT EXISTS retries INT NOT NULL DEFAULT 0;
