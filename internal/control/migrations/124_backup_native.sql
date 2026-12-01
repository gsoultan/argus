-- SQL Server's chains (backup_mssql_chain.go): a native backup is SQL
-- Server's own BACKUP DATABASE (a full or, WITH DIFFERENTIAL, a
-- differential) or BACKUP LOG (an incremental) taken as part of the
-- database's backup chain, unlike the COPY_ONLY fulls recorded as logical.
-- Only the check widens: no row changes.
ALTER TABLE database_backups DROP CONSTRAINT IF EXISTS database_backups_format_check;
ALTER TABLE database_backups ADD CONSTRAINT database_backups_format_check
    CHECK (format IN ('logical', 'physical', 'native'));
