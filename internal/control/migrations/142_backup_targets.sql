-- Backup destinations (backup_targets.go): an organization's own S3-compatible
-- buckets (Amazon S3, Cloudflare R2, MinIO, Synology) and SMB shares that a
-- database backup can be sent to instead of the control plane's storage.
--
-- A new table and two nullable columns: nothing to rewrite on a populated
-- database, and a version from before ignores them (every existing backup
-- and schedule keeps target_id NULL, which is the control plane's storage,
-- exactly what destination 'control' and 'both' meant before).

CREATE TABLE IF NOT EXISTS backup_targets (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name          TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 80),
    kind          TEXT NOT NULL CHECK (kind IN ('s3', 'smb')),
    -- What the S3 form was filled in for (aws, r2, minio, synology, other),
    -- or smb. Only the endpoint is used to connect.
    provider      TEXT NOT NULL DEFAULT '',
    -- The S3 endpoint (host[:port]) or the SMB server.
    endpoint      TEXT NOT NULL,
    port          INTEGER NOT NULL DEFAULT 0,
    -- The bucket, or the SMB share.
    bucket        TEXT NOT NULL CHECK (length(bucket) BETWEEN 1 AND 255),
    folder        TEXT NOT NULL DEFAULT '',
    region        TEXT NOT NULL DEFAULT '',
    use_ssl       BOOLEAN NOT NULL DEFAULT true,
    -- The access key id, or the SMB account (and its domain).
    access_key    TEXT NOT NULL,
    domain        TEXT NOT NULL DEFAULT '',
    -- The secret key or password, sealed with a key derived from
    -- signing_secret and the organization; never returned.
    secret_sealed BYTEA NOT NULL,
    checked_at    TIMESTAMPTZ,
    check_error   TEXT NOT NULL DEFAULT '',
    created_by    TEXT NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_by    TEXT NOT NULL,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS backup_targets_name ON backup_targets (lower(name));

-- Where a backup's control-side copy is (storage_key within it), and where
-- a schedule sends its backups. NULL is the control plane's storage. A
-- destination is deleted only once nothing is kept in or sent to it; the
-- rows of backups that failed or were deleted lose the link.
ALTER TABLE database_backups ADD COLUMN IF NOT EXISTS target_id UUID
    REFERENCES backup_targets (id) ON DELETE SET NULL;
ALTER TABLE database_backup_schedules ADD COLUMN IF NOT EXISTS target_id UUID
    REFERENCES backup_targets (id) ON DELETE SET NULL;
CREATE INDEX IF NOT EXISTS database_backups_target ON database_backups (target_id) WHERE target_id IS NOT NULL;
