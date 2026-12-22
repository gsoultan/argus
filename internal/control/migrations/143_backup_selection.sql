-- Selective backups (tunnel/backup_selection.go): a Postgres logical full of
-- the schemas, tables and functions picked, rather than the whole database.
--
-- selection is what was picked (NULL: the whole database); keep_list is the
-- archive entries a restore of it applies, as the agent worked them out
-- (NULL: all of them). Nullable columns only: nothing to rewrite on a
-- populated table, and every existing backup and schedule stays whole.
ALTER TABLE database_backups ADD COLUMN IF NOT EXISTS selection JSONB;
ALTER TABLE database_backups ADD COLUMN IF NOT EXISTS keep_list JSONB;
ALTER TABLE database_backup_schedules ADD COLUMN IF NOT EXISTS selection JSONB;
