-- Backup file names (control/backup_name.go): a schedule's pattern for what
-- the copy that leaves the server is called, and the name each backup was
-- given.
--
-- name_pattern '' is Argus's own naming (backups/<database>/<id>.argusdump),
-- so every existing schedule keeps it. file_name is the key a backup's copy
-- was reserved under (NULL: Argus's own naming); the unique index is what
-- keeps two backups, of any database, from being given one name in one
-- place while either is running or kept. A failed or deleted backup frees
-- its name. Nullable or defaulted columns only: nothing is rewritten on a
-- populated table.
ALTER TABLE database_backup_schedules ADD COLUMN IF NOT EXISTS name_pattern TEXT NOT NULL DEFAULT '';
ALTER TABLE database_backups ADD COLUMN IF NOT EXISTS file_name TEXT;
CREATE UNIQUE INDEX IF NOT EXISTS database_backups_file_name
    ON database_backups ((coalesce(target_id::text, '')), file_name)
    WHERE file_name IS NOT NULL AND state IN ('running', 'done');
