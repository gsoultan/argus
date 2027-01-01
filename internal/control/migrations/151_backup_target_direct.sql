-- Whether a database's server may write its backups to this SMB share itself,
-- signed in by the control plane (backup_share.go). Off for the shares there
-- are: it lends the server the account for as long as a copy takes.
ALTER TABLE backup_targets ADD COLUMN IF NOT EXISTS direct BOOLEAN NOT NULL DEFAULT false;
