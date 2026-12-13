-- Removing a database or broker server from the console: keep its data or
-- delete it too, and remove the Argus entries that used it once it is gone.
-- See software_remove.go.
--
-- Added columns with defaults only: nothing to rewrite on a populated
-- database, and a version from before ignores them.

-- A removal that deletes the data folders its preview listed.
ALTER TABLE software_previews ADD COLUMN IF NOT EXISTS delete_data BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE package_runs ADD COLUMN IF NOT EXISTS delete_data BOOLEAN NOT NULL DEFAULT false;
-- The database entries to remove from Argus when the removal finishes:
-- [{id, name}], as the person picked them.
ALTER TABLE package_runs ADD COLUMN IF NOT EXISTS retire_databases JSONB NOT NULL DEFAULT '[]';
