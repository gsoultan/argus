# ClickHouse access (2026-12)

One engine, `clickhouse`. Entry = one database on one server, over the native
TCP protocol on loopback (9000) with caduceus's `clickhouse` driver (the user
asked for caduceus; no clickhouse-go). Code: `internal/tunnel/clickhouse.go`
(names, quoting, grants, `ClickHouseWrites`, `ClickHousePerf`),
`internal/agent/clickhouse.go` (sessions, tree), `clickhouse_create.go`
(create/owner/password), `clickhouse_perf.go`, `backup_clickhouse.go`;
`internal/control/databases.go` (`validateClickHouse`), migration 130.

- **Same frames as Postgres.** PGRequest/PGAnswer/FramePGRows/PGRecord, like
  MySQL and SQL Server. Ops other than run/schema/admin(perf) answer "unknown
  operation", so the console never sets a row cap from `check`.
- **Per-person users.** `ClickHouseUser` = `StoreUser` (`argus-<role>-<level>`).
  Kept between sessions as `HOST NONE` with a random sha256_password; a session
  opens it with `HOST LOCAL` and a one-time password; the last close shuts it
  and `KILL QUERY WHERE user = … ASYNC`; a sweep shuts open `argus-` users with
  no live session. Grants on `db.*` only, never `*.*`, which is what refuses
  the url/file/s3/remote table functions at every level. read adds
  `readonly = 2` per statement. dba = ALL WITH GRANT OPTION on the database.
- **Admin sign-in.** `/etc/argus/clickhouse.conf` or the entry's file (0600,
  `user =`, `password =`, optional `backup_dir =` / `backup_disk =`). With no
  file named and the default missing: the `default` user, no password (a fresh
  install). ClickHouse 22+.
- **Statements.** `$N` → `{pN:Nullable(String)}` server-bound params. Values via
  `rows.Value` + `chValueText` (RawBytes does not scan typed columns). Cancel
  and timeout cancel the statement's context, which closes the connection;
  the next statement reconnects and the answer says SET settings and temp
  tables are gone. Row limit = stop reading + `rows.Close()` (connection
  stays). `ex.Name` is always "DB::Exception": classify by `ex.Code`.
- **Approvals.** `ClickHouseWrites`: DESCRIBE/EXISTS/CHECK/USE are reads. An
  approved write with a row cap is refused: ClickHouse cannot roll it back.
- **Performance.** `clickhouse.perf`, DBA only, read as admin, not recorded.
  MergeTree settings come back as `merge_tree.<name>`: system.settings also has
  obsolete `parts_to_delay_insert` = 0. Analysis `web/src/lib/clickhousePerformance.ts`
  (parts per partition vs parts_to_delay_insert, tiny inserts, refused
  inserts, failing mutations, replicas, memory vs limit, disks, full scans).
  Fixture is a real 24.8 answer, rewritten by `ARGUS_CH_PERF_FIXTURE`.
- **Backups.** Full, logical only; restore into a new database only.
  `BACKUP DATABASE … TO File(<abs>)|Disk(...) SETTINGS id = … ASYNC`, polled in
  system.backups; the agent zstd+encrypts the zip and deletes it. Default
  folder `<default disk path>/backups` (the stock `allowed_path`). The folder
  must be visible to the agent: ClickHouse in a container is refused up front
  unless `backup_dir` names a shared path. Restore: decrypt to the folder,
  chown like it, read the db name from `metadata/<escaped>.sql`, `RESTORE
  DATABASE x AS new`. Verified = ends with a zip end record.
- **Testing.** `ARGUS_TEST_CLICKHOUSE_PORT=9000`; backups also need
  `ARGUS_TEST_CLICKHOUSE_BACKUP_DIR`, a folder in `backups.allowed_path` at the
  same path inside and outside the container. Passed on 24.8.
