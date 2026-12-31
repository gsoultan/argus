-- Restoring a backup onto another server, and backups that came from a file
-- someone uploaded (backup_elsewhere.go).
--
-- target_database_id is a database Argus knows on the server a restore went
-- to when that is not the backup's own server: the new database is created
-- beside it, with its admin account. NULL is the backup's own server, which
-- every restore was before. ON DELETE SET NULL: the restore's record stays
-- when that entry is removed from Argus.
ALTER TABLE database_restores ADD COLUMN IF NOT EXISTS target_database_id UUID REFERENCES databases(id) ON DELETE SET NULL;

-- uploaded_name is the file name of a pg_dump archive an admin uploaded, ''
-- for a backup Argus took. Nothing is rewritten on a populated table.
ALTER TABLE database_backups ADD COLUMN IF NOT EXISTS uploaded_name TEXT NOT NULL DEFAULT '';
