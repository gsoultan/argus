-- A package run with mode postgres_reindex rebuilds a PostgreSQL cluster's
-- indexes after the operating system's collation version changed (a new
-- release's glibc), then records the new version; expect is "17/main".
-- No new column is needed.
--
-- Only a widened CHECK: nothing here can fail on rows that exist.

ALTER TABLE package_runs DROP CONSTRAINT IF EXISTS package_runs_mode_check;
ALTER TABLE package_runs ADD CONSTRAINT package_runs_mode_check
    CHECK (mode IN ('all', 'security', 'selected', 'install', 'remove', 'script', 'file_install',
                    'app_install', 'app_uninstall', 'app_disable', 'app_restore', 'reboot', 'release_upgrade',
                    'prepare_rabbitmq', 'postgres_upgrade', 'postgres_drop_old', 'apt_sources_fix',
                    'postgres_reindex'));
