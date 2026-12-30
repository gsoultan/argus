-- A backup started by hand can be named for that one run (backup_name.go).
--
-- name_pattern NULL is the schedule's pattern, which every backup used
-- before; '' is Argus's own naming; anything else is a pattern of the same
-- placeholders a schedule takes. It is kept on the row because the copy off
-- the server is named only once the agent has said what kind of backup it
-- wrote. Nullable: nothing is rewritten on a populated table.
ALTER TABLE database_backups ADD COLUMN IF NOT EXISTS name_pattern TEXT;
