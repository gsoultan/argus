-- How a backup's copy off the server reached where it is kept
-- (backup_direct.go): 'server' straight from the database's server to its
-- bucket, 'control' through the control plane. '' is a backup from before
-- this was recorded, or one with no copy off the server. A constant default
-- adds the column without rewriting a populated table.
ALTER TABLE database_backups ADD COLUMN IF NOT EXISTS sent_from TEXT NOT NULL DEFAULT '';
