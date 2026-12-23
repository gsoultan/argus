-- Backup verification, for every engine Argus backs up.
--
-- A verify is the quick check of one backup: the copy in the control plane's
-- storage or a backup destination hashes to what was recorded when it was
-- taken, and the engine's own tool reads the archive to its end (pg_restore
-- --list, the backup_manifest, mysqldump's last line, RESTORE VERIFYONLY,
-- the zip's CRC-32s). It is recorded beside the test restores, as kind
-- 'verify', with no throwaway copy. One of each kind may run per database.
--
-- A corruption check runs the engine's own checker over the live database
-- (pg_amcheck, CHECK TABLE, DBCC CHECKDB); its rows are their own.
--
-- Additive only: every existing row is a test restore ('restore'), every
-- schedule keeps verifying on and corruption checks off until an admin turns
-- them on.

ALTER TABLE database_backup_tests ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'restore';
DO $$ BEGIN
    ALTER TABLE database_backup_tests ADD CONSTRAINT database_backup_tests_kind_check
        CHECK (kind IN ('restore', 'verify'));
EXCEPTION WHEN duplicate_object THEN NULL;
END $$;
DROP INDEX IF EXISTS database_backup_tests_one_running;
CREATE UNIQUE INDEX IF NOT EXISTS database_backup_tests_one_running_kind
    ON database_backup_tests (database_id, kind) WHERE state = 'running';
CREATE INDEX IF NOT EXISTS database_backup_tests_backup_kind_idx
    ON database_backup_tests (backup_id, kind, started_at DESC);

CREATE TABLE IF NOT EXISTS database_integrity_checks (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    database_id UUID NOT NULL REFERENCES databases(id) ON DELETE CASCADE,
    -- An email, or schedule:<database id>.
    started_by  TEXT NOT NULL,
    state       TEXT NOT NULL DEFAULT 'running'
                CHECK (state IN ('running', 'passed', 'failed', 'skipped')),
    stage       TEXT NOT NULL DEFAULT '',
    detail      TEXT NOT NULL DEFAULT '',
    error       TEXT NOT NULL DEFAULT '',
    -- What ran (pg_amcheck, CHECK TABLE, DBCC CHECKDB), what it covered
    -- and how many objects it checked.
    tool        TEXT NOT NULL DEFAULT '',
    what        TEXT NOT NULL DEFAULT '',
    checked     INT NOT NULL DEFAULT 0,
    -- The checker's own lines, at most 200; and what it could not check.
    problems    JSONB NOT NULL DEFAULT '[]',
    skipped     JSONB NOT NULL DEFAULT '[]',
    ms          BIGINT NOT NULL DEFAULT 0,
    started_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at TIMESTAMPTZ,
    reported_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS database_integrity_checks_db_idx ON database_integrity_checks (database_id, started_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS database_integrity_checks_one_running
    ON database_integrity_checks (database_id) WHERE state = 'running';

-- With each scheduled test: verify every kept backup not verified within the
-- test interval (on by default: it reads, and restores nothing), and check
-- the live database for corruption (off: it reads every page).
ALTER TABLE database_backup_schedules
    ADD COLUMN IF NOT EXISTS verify_all BOOLEAN NOT NULL DEFAULT true,
    ADD COLUMN IF NOT EXISTS integrity BOOLEAN NOT NULL DEFAULT false;
