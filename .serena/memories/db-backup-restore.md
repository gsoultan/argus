# Database backup and restore

Postgres databases Argus knows (`databases` rows) can be backed up and
restored from the console. Design and mockups: the project's
`plans/db-backup-restore/`. Code: `internal/tunnel/backup.go` (service,
frames, grant payload) + `dumpfile.go` (the encrypted `.argusdump` format),
`internal/agent/backup.go` + `backup_helper.go` (service, `pg-backup`
helper run as the admin account), `internal/control/backups.go` (tables,
store) + `backup_jobs.go` (runner, retention, sweep) + `backup_routes.go`,
`web/src/components/DatabaseBackups.tsx`, `cmd/argus-verify` (opens a
backup without Argus).

## Shape

- The agent on the database's server runs `pg_dump -Fc` as the local admin
  account over peer auth (`runAs`, like `pg-admin`), through the
  `argus-agent pg-backup` helper, on a `Grant` with `GrantBackup` the control
  plane signed for exactly one job (`ForService` = backup; a dump grant
  carries only the public key, a restore grant only the one data key).
- Compression: `zstd:1` where pg_dump and pg_restore are 16+ and pg_dump
  is built with zstd (the catalog's `pgDumpHasZstd` probe: pg_dump checks
  `--compress` before it connects), else gzip 6. Each dump asks the catalog
  first and anything unclear is gzip. Measured on 2 cores, 8.8 GB: gzip 6
  128-155 s (pg_dump's one core is the limit), zstd:1 59 s, against 58 s
  for Postgres alone to COPY it all out, so zstd is at the server's own
  limit; `-Fd -j2` only reached 52 s and would break the one-stream format.
- `.argusdump`: magic `ARGUSDUMP1\n`, a JSON header (backup id, database,
  org, versions, wrapped key), then 1 MiB XChaCha20-Poly1305 frames with the
  header as associated data and a last-frame flag, so nothing can be
  truncated, reordered or moved to another file. Per-backup random data key,
  wrapped to the organization's X25519 key derived
  `HKDF(hex(GrantKey.Seed()), "argus backup v1:"+org)`; nothing stored, it
  rotates with the signing secret. The agent reads the archive back with
  `pg_restore --list` before reporting done (`verified`).
- Destinations: `server` (agent state dir `backups/<db>/<id>.argusdump`,
  root only), `control` (streamed up in 'd' frames, spooled, then
  `Scoped.PutKey` under `backups/<db>/<id>.argusdump` in the recordings
  store), or `both`. The control plane checks the SHA-256 the agent reported.
- Tables (migration 032): `database_backup_schedules`,
  `database_backups` (one running per database, unique partial index),
  `database_restores`; `access_requests.restore_id`. All per organization
  through `Store.db(ctx)`.
- `API.BackupSweep` runs in the 30 s sweep per tenant: due schedules (missed
  if the agent is offline, run late if under 6 h, alert audit after 3
  misses), stale running rows (10 min without a report → failed), retention
  (`keep_last` + `keep_days`, pinned never, a backup under restore never),
  and dropping the copies a replace kept after 24 h.
- Restore: `new` (Owner+, into a new name, the new database is added to
  Argus with nobody assigned) runs at once; `replace` (DBA, typed name,
  reason) creates an `access_requests` row with principal `db:restore`
  linked to the restore, and the decision route runs it on approval
  (`restoreApproved`) with the request id as the grant's `ApprovalID`, which
  the agent refuses without. The agent renames the current database to
  `<name>_before_restore_<ts>` (`tunnel.KeptMarker`), `ALLOW_CONNECTIONS
  false`, restores into a fresh database, rolls back on failure; "Put it
  back" (undo) swaps the kept copy in again.
- Audit: `db.backup_*`, `db.restore_*` through `auditDB`. Downloads of the
  encrypted file (DBA, only when a control-plane copy exists) are audited.

## Test restores

Plans: `plans/db-backup-test-restore` in the project files. A test restores
a backup into `argus_test_<8 hex>` (`tunnel.ValidTestDB`; nothing else may
use that prefix: databases.go and restore-into-new refuse it, discovery
hides it) on the database's own server, checks it, and always drops it.

- Agent (`internal/agent/backup_testrestore.go`, `postgres_testcopy.go`):
  jobs `test`, `checks`, `drop-test` on the backup service. Room check
  (source × 1.3 + 1 GB against `data_directory`), hash check, TOC TABLE DATA
  list, `CREATE DATABASE … TEMPLATE template0 CONNECTION LIMIT 0`,
  `pg_restore --no-owner` into it under nice/ionice (`Existing`, `Low` on
  `PGBackupRequest`), exact counts (60 s per table, -1 = not counted), index
  validity, size, custom checks each in a READ ONLY transaction, drop.
  `serverJobs`: a test runs alone on its server; dumps/restores take a slot.
- Control plane judges (`evaluateTest` in `backup_testrestore.go`) against
  the last passing test, not the live database: missing table or invalid
  index fails; ignored restore errors, an emptied (>1000 rows before) or
  halved table, uncounted tables, or a copy under half the size warn;
  `argus_trash.` is skipped; custom checks fail on false/error; no room is
  "skipped". Rows: `database_backup_tests` (migration 045).
- Schedule: `test_every` off/after/daily/weekly (+hour/minute/weekday,
  `test_checks` jsonb). "after" is refused with hourly backups. The sweep
  (`backupTestSweep`) fails stale tests, retries dropping leftover copies,
  runs due tests (waits up to 2 h when busy/offline, then skipped) and
  raises "no passing test" once per stretch after 2 × interval + 1 day.
- A backup preempts a running test (`makeWayForBackup`): recorded as
  skipped, retried an hour later, so a pre-drop backup never waits.
- Retention never deletes the newest backup that passed, or one under test.
- Alerts: kind `backup` (`alertBackup`), also sent through
  `Alerts.SecurityEvent`. Scheduled-run failures count with misses toward
  the 3-in-a-row alert (`CountScheduledOutcome`).
- Routes: `POST backups/{b}/test` and `POST backup-tests/{t}/cancel` (DBA),
  `GET backup-tests/{t}` (full report with rows by table; the list strips
  them), `POST backup-checks` (admin, read-only dry run on the live
  database, audited). `GET backups` adds `tests`, `testing`, `lastGood`.
- Console: last-known-good card, Tested column (latest test and latest
  verify, "verify failed" flag), report modal (also for verifies),
  corruption-check card, Settings "Test restores" with a checks editor and
  the verify/corruption toggles. Test:
  `web/src/components/__tests__/backupTests.test.tsx`.
- Custom checks are read by the query builder's shared classifier
  (`tunnel.ClassifySQL`, wrapped by `tunnel.ReadOnlyCheckSQL`).
- Not yet: marking row changes made through the query builder's Data
  changes log as expected.

## Verify and corruption checks (2026-12)

Every engine Argus backs up (Postgres, MySQL/MariaDB, SQL Server,
ClickHouse, MongoDB) has test restores, a verify and a
corruption check.

- Test restores of the other engines: `backup_testrestore_engines.go`
  (`engineTestRestore`), the engine's own restore into `argus_test_<hex>`
  (MySQL/ClickHouse discovery hides the prefix), room from the server's own
  sizes, exact counts, `Expected` from the dump's "Dumping data for table"
  lines (MySQL, not chains) or the zip's metadata (ClickHouse), nil for
  SQL Server (no table of contents; evaluateTest says so rather than fail).
  Custom checks: MySQL in START TRANSACTION READ ONLY, ClickHouse with
  readonly=1; refused on SQL Server (`checksRun`, tunnel Validate).
- Every test restore also reads `Live` (the live database's row estimates:
  pg_class.reltuples via pg-admin op `live-tables`, TABLE_ROWS,
  sys.partitions, system.tables.total_rows) and runs the corruption check
  on the copy (`TestData.Checker`). evaluateTest adds "No corruption" (fail
  on problems, warn if it could not run) and "Against the live database"
  (warn when a table holds under half the live estimate above 1000 rows).
- Verify (job `verify`, `backup_verify.go`): hash, then the engine's reader
  to the end: pg_restore --list; a whole-server tar checked file by file
  against backup_manifest (CRC32C is written little-endian by Postgres:
  `crc32cHex`); mysqldump's last line (binlog parts: the tar); RESTORE
  VERIFYONLY ... WITH CHECKSUM; every zip entry's CRC-32. The control plane
  hashes a destination copy itself when the agent will not stream it
  (`RunBackupVerify`, step "Copy in <target>"); agent offline → "warned"
  if the copy matched. Rows: `database_backup_tests.kind = 'verify'`
  (migration 145: one running per kind); LastGood/Untested/HostBusy only
  count kind restore. Failure: audit `db.backup_verify_failed` + critical
  alert. Route `POST backups/{b}/verify` (Owner+).
- Corruption check (job `integrity`, `backup_integrity.go`): pg_amcheck
  (helper op `amcheck`, --install-missing), CHECK TABLE per base table,
  DBCC CHECKDB WITH TABLERESULTS, ClickHouse CHECK TABLE on *MergeTree/Log
  (other engines listed as skipped). Rows `database_integrity_checks`;
  routes `POST integrity-checks` (DBA), `GET/POST .../{c}[/cancel]`.
- Schedule `verify_all` (default true) and `integrity` (default false) run
  after each scheduled test (`scheduledChecks`, up to 20 backups not
  verified within the test interval).
- Real-server tests: `backup_verify_test.go` (Postgres),
  `backup_engines_verify_test.go` (the other three), physical manifest in
  `backup_physical_test.go` (Postgres 17, as the postgres account), chains
  in the MySQL/SQL Server chain tests. SQL Server's and ClickHouse's backup
  folders must be owned by the server's account (uid 10001 / 101): the
  agent hands files to the folder's owner.

## Tests

`internal/agent/backup_test.go` needs `ARGUS_TEST_PG_SUPER_DSN` (a local
cluster with pg_dump/pg_restore on PATH); `internal/control/backups_test.go`
needs `ARGUS_TEST_DATABASE_URL`; `cmd/argus-verify/backup_test.go` and
`internal/tunnel/dumpfile_test.go` need nothing. Point the agent tests'
super DSN at a scratch database (e.g. `/agenttest`), not `argus`, or their
probe table shows up as storm drift. Console screenshots were
taken with a Playwright script that mocks `/api/` and `/auth/me` against a
`VITE_CONTROL_URL=/` build served by `vite preview`; `chromium.launch` needs
a proxy bypass for 127.0.0.1 in the cloud container.

## Point-in-time recovery (2026-11)

Databases > Point-in-time (Postgres, DBA, Linux). Works on the whole server,
since WAL replay restores a cluster: a restore makes a *copy* of the server
as of a moment on its own port, 127.0.0.1 only, beside the live one, which
is never written. A database is copied out of the copy with the ordinary
restore. Code: `tunnel/pgpitr.go` (ops `pitr.status|enable|base|restore|drop`,
validation, recorded text), `agent/pgpitr_linux.go` (session; enable's
restart via `cfg.restart()`), `agent/pgpitr_helper_linux.go`
(`argus-agent pg-pitr`, as the postgres account, request on stdin).

- Archive: `<postgres home>/argus-pitr/<port>/{wal,base,copies,keep}`, 0700.
  `archive_command` is plain `test ! -f ... && cp ...`, so archiving never
  depends on the agent; `archive_timeout=60s`. Enable refuses to replace an
  archive_command of the server's own.
- Pending restart is read from `pg_file_settings` (rows that need a restart
  carry an error there, so errors are kept), not `pending_restart`, which
  only shows once a backend has taken in the reload.
- Base: `pg_basebackup -Ft -z -X none` (waits for its WAL to be archived);
  the start WAL comes from `backup_manifest` "WAL-Ranges", not the verbose
  output. Refused with tablespaces of its own. Keep N, then
  `pg_archivecleanup` to the oldest kept base's start segment.
- Restore: newest base finished at or before the target; minimal
  postgresql.conf/pg_hba.conf when the package keeps them in /etc;
  `recovery_target_time` must be written with `+00`, not `Z`;
  `recovery_target_action=promote`; done when `pg_is_in_recovery()` is false.
  A copy does not start again after a reboot.
- `TestPITRRestoresTheServerAsItWasAtAMoment` (ARGUS_TEST_PITR=1, root):
  initdb a throwaway cluster as postgres, archive, base, write before and
  after a moment, restore: the copy has exactly the rows before it, the
  live server all of them. Start pg_ctl with `-l` or the test hangs on the
  inherited pipe.

## Clusters and failover (2026-11)

Databases > Cluster (Postgres, DBA). A cluster is a primary plus the replicas
Argus made (`database_replicas`); tables `database_clusters`,
`database_cluster_members` (migration 121). Decisions are Nextar `pkg/ha`
(`Decide` over ballots); Argus only gathers votes and acts.

- Voters: `argus` (the control plane, the witness) and every member. Primary
  votes reachable when running, not in recovery, not fenced; a replica when
  its WAL receiver streams; the witness when its probe of the primary is OK.
  Ballots carry `At`; stale ones are ignored (`BallotMaxAge`).
- Lease: only with auto failover on, 2 x failover_after, renewed at half.
  The agent keeps it in `<backup dir>/cluster/<port>.json` (0600) and its
  guard (5s, 3 misses) stops the unit when the lease expired AND no replica
  streams. It keeps a fenced server down. Never auto-promote a primary that
  never held a lease unless the fence is confirmed for this term.
- Claim the cluster (busy_since) synchronously before spawning failover or
  switchover goroutines; the test raced otherwise.
- Rejoin: lease file must say fenced; first standby.signal + primary_conninfo
  as it is (60s to stream), else pg_basebackup keeping the old dir at
  `.argus-before-rejoin-<unix>`. Replication password goes on stdin.
  A primary restarted by hand after a fence has diverged: it copies afresh.
- Tests: `TestClusterSwitchoverFollowAndRejoin`,
  `TestClusterRejoinAfterDivergenceCopiesAfresh` (ARGUS_TEST_PITR=1, root,
  real servers, pg_ctl as fake units), control
  `TestDatabaseClusterFailoverRejoinSwitchover` with fake agents.

## Node purpose: standby or failover (2026-12)

`control/db_replica_purpose.go`, migration 146, agent `pgstandby.go`.
`database_replicas.purpose` is `standby` (reads, never promoted, may be
delayed and paused) or `failover` (a cluster member, never delayed); the
CHECK forbids a delay on failover. Existing cluster members and rejoins were
backfilled to failover, everything else stayed standby, so `clusterCandidate`
now counts failover nodes only.

- At the end of `RunReplica`, after `done` (the candidate needs it),
  `settlePurpose`: a delay goes to the standby itself as replica-primary op
  `delay` (ALTER SYSTEM + reload, read back from `pg_settings`); failover joins
  the cluster (`joinCluster`: probe, `addClusterMember`) or makes one
  (`makeCluster`, shared with POST /cluster). Either failing leaves a standby
  with no delay and says why in the detail: the row never claims what the
  server did not confirm.
- Ops `delay|pause|resume|replay` on the replica's own server refuse a server
  not in recovery. A pause is only "paused" once
  `pg_get_wal_replay_pause_state()` says `paused` (PG 14+): the request alone
  can still apply the next change.
- Lag watch: behind past `60 s + delay`; a pause from Argus silences it unless
  not streaming. Read endpoint keeps delayed or paused standbys out.
- `leaveCluster` refuses the primary, a busy cluster, and the last replica
  (a cluster of one); delete the cluster instead.
- Tests: control `TestReplicaPurposeStandbyDelayAndFailover` (clusterAgents
  fake answers the standby ops), agent `TestPGStandbyDelayAndPause` (needs
  ARGUS_TEST_PG_STANDBY_DSN, a real streaming standby of the super DSN; make
  one with `pg_basebackup -R` on another port). Screens: `web/e2e/db-nodes.spec.ts`.

## Rolling upgrades (2026-11)

`db_cluster_upgrade.go`, migration 122 (`database_clusters.upgrade` jsonb).
Plan (`upgradePlan`, pure): replicas least preferred first, then switchover
to the best replica, then the old primary, then switchback if it was
preferred. Packages are the report's waiting updates matching
`rePostgresPackage`, skipping `New`. Each install is a `selected` package
run via `newManualRun` (approval policy applies; the upgrade waits for it).
Never installs on the current primary. Not busy_since: the watch keeps
watching (and may fail over) during an upgrade; each step re-reads the
cluster and stops unless it is healthy. `a.upgrading` (sync.Map) marks the
ones this process runs, so the watch ends one a restart left
(`abandonedUpgrade`). `clusterAllows` refuses `postgres_upgrade` (major) on
a cluster member. Starting one needs org admin/owner plus DBA.

## Backup types and chains (2026-12)

Full, differential, incremental. Design: `plans/backup-types`. Postgres,
SQL Server and MySQL/MariaDB have chains (`engineChains` in
`control/backup_routes.go`); MongoDB stays logical full only.

- Formats: `logical` (pg_dump of one database, any version) and `physical`
  (whole server, `pg_basebackup -F tar -X fetch`, PG >= `tunnel.PhysicalMinMajor`
  17). Differentials and incrementals are always physical. Physical needs
  `summarize_wal=on`; the grant's `Summaries` lets the agent turn it on (a
  reload, audited `db.backup_summaries_on`).
- Rows (migration 123): `kind`, `format`, `base_id` (what it builds on: the
  previous backup for an incremental, the full for a differential),
  `chain_id` (the full's id), `note`. Schedules have `diff_*` and `incr_*`
  rhythms beside the full's; when two fall due together the bigger kind runs
  (`DueKind`), and each due rhythm advances.
- Agent (`backup_physical.go`, helper ops `physical-*` in
  `backup_physical_helper.go`, run as postgres): holds a temporary physical
  slot for the run, compresses zstd in the daemon, and keeps the
  `backup_manifest` beside the archive (`<id>.manifest`) because the next
  incremental passes it to `--incremental`. A missing base manifest, a WAL
  summary gap or a too-old server becomes a full with a `Note`.
- Restore of a chain: the grant lists `Parts` (full first, at most
  `MaxBackupParts`); each part is hashed, decrypted and unpacked
  (`untarSafe`: only regular files and dirs), then `pg_combinebackup` →
  `pg_ctl start` on a socket in `~postgres/argus-restore/r-<id>` → `pg_dump
  | pg_restore` of the one database → drop. Needs room for the whole server
  under the postgres home (`physicalRoomFactor`). Control: `readGrant`,
  `streamParts` in `backup_chain.go`.
- Retention counts whole chains; deleting a backup cascades to dependents
  and is refused while one runs or is pinned.
- Console: `BackupKinds.tsx` (badges, week picture, "How backup types work"
  guide, `restoreSentence`), kind cards in the start modal, restore modal
  "Go back to / Argus puts these together / Restore it", schedule presets.
- Tests: `TestPhysicalChainBacksUpAndRestoresEachMoment` (PG17+, not as
  root: pg_ctl refuses), control `backup_chain_test.go`,
  `web/src/components/__tests__/backupKinds.test.tsx`.

## SQL Server chains (2026-12)

`agent/backup_mssql_chain.go`, migration 124 (format `native`). A native
backup is SQL Server's own chain: a full (not COPY_ONLY), `WITH
DIFFERENTIAL`, or `BACKUP LOG` for an incremental. A logical SQL Server
backup stays the COPY_ONLY full. `tunnel.ChainFormat(engine)` is the format
a chain is in (physical or native), `tunnel.Chained(format)` whether a
backup is restored from parts.

- msdb's record of each native backup (set uuid, type, LSNs, diff base) is
  kept beside the archive as `<id>.manifest` (JSON), like the Postgres
  manifest; prune removes it.
- Before a run (`msPlan`): a differential needs
  `sys.master_files.differential_base_guid` to still be its full's set
  uuid; an incremental needs FULL/BULK_LOGGED, `last_log_backup_lsn` set,
  no log backup in the last week to a device not named `argus-*`
  (`msForeignLog`, also the catalog's `logWhy`), and no newer log backup
  than its base. Otherwise a full with a Note.
- `Summaries` on a SQL Server grant means "may SET RECOVERY FULL"; control
  sets it only for an incremental or a schedule with incrementals. Audited
  `db.backup_recovery_full`.
- Restore of a chain: each part decrypted into staging in turn, `RESTORE
  HEADERONLY` says its type (1 full, 5 diff, 2 log), the first WITH MOVE,
  all WITH NORECOVERY but the last. A replace renames just before the full.
- Restore to a moment (migration 131, `database_restores.stop_at`,
  `GrantRestore.StopAt` RFC 3339): only SQL Server, only from an
  incremental (log) backup with a base; control's `stopAtRule` keeps it in
  (base.started_at, backup.finished_at]. The agent converts it to the
  server's local time at its current offset (`msServerTime`; STOPAT reads
  local time), adds `STOPAT` to every RESTORE LOG, and refuses a chain not
  ending in a log. A moment after the log ends only warns and leaves the
  database RESTORING, so the agent checks `state_desc` = ONLINE after the
  last part and fails (the caller drops it) otherwise. Console:
  `stopWindow`/`stopAtCheck` in BackupKinds.tsx, the switch in RestoreModal.
- Test: `TestMSSQLChainBacksUpAndRestoresEachMoment` (SQL Server 2022 in
  docker; the staging folder must belong to uid 10001; it clears this
  database's msdb history first or an earlier run reads as another tool).

## MySQL fulls (2026-12)

`agent/backup_mysql.go`, format `mysql-sql` in the archive header. Backup
format logical, or native for a full that keeps its binlog position and
for binlog differentials/incrementals; tunnel `Validate` refuses physical.

- Dump: `mysqldump --defaults-file=<0600 file in a 0700 temp dir>
  --single-transaction --quick --routines --triggers --events --hex-blob
  --no-tablespaces`; MySQL's mysqldump also gets `--set-gtid-purged=OFF`,
  and `--column-statistics=0` against a MariaDB server. Piped through zstd
  SpeedFastest into the encrypted writer. Verified = the decompressed tail
  holds `-- Dump completed`.
- Restore new: checks the hash, that the name is free, CREATE DATABASE,
  `mysql --binary-mode --database=<new>`; on failure DROP DATABASE IF EXISTS.
- Restore replace (`backup_mysql_replace.go`): MySQL has no RENAME
  DATABASE and RENAME TABLE will not move triggers or views across
  databases, so "rename" is a copy: KILL sessions with DB=name, mysqldump
  name | mysql into RenameTo (created with name's charset/collation),
  compare `myShape` (tables, views, routines, triggers, events) before
  DROP DATABASE name, CREATE it again, load the archive. A failure after the
  drop copies the kept one back (`myPutBack`). Undo = drop name, copy kept
  back, drop kept; Drop = DROP DATABASE kept. Grants live in mysql.db, so
  they stay on the name.
- The restore stream goes through `unqualifyTriggers`
  (`mysql_triggers.go`): MariaDB's mysqldump keeps a trigger's CREATE as
  written (CREATE TRIGGER src.t ... ON src.tbl), which restored into src
  (ERROR 1359). MySQL 8 writes the names bare.
- Credentials: the grant's ConfigPath option file, else root over the
  socket (`adminConn`). Never on argv.
- Test restores, verify and corruption checks as for every engine (see
  "Verify and corruption checks"); `restoreNameOk(name, engine)` mirrors
  `tunnel.ValidMySQLDB`.
- Tests: agent `TestMySQLBackupAndRestore` (needs
  `ARGUS_TEST_MYSQL_SOCKET`), control `mysql_backup_test.go`, vitest
  "MySQL backups" in backupTests.test.tsx.

## MySQL binlog chains (2026-12)

`agent/backup_mysql_chain.go`. A native full runs mysqldump with
`--source-data=2` (`--master-data=2` on MariaDB and MySQL < 8.0.26), reads
the position from the dump head (`myHead`; 8.0.46 still writes CHANGE
MASTER) and keeps `myChainInfo{End}` in the `<id>.manifest`. A
differential/incremental (`myBinlogDump`) does FLUSH BINARY LOGS, fetches
the closed files from base.End.File on with `mysqlbinlog
--read-from-remote-server --raw`, and tars them (metadata
`argus-binlog.json` first, magic `\xfebin`), format `mysql-binlog`.
`myPlan` falls back to a full with a note when there is no base, the
server (`@@server_uuid`, or `server_id@hostname` on MariaDB) differs, or a
file was purged.

- Needs log_bin on and binlog_format ROW (`myBinlogWhy` -> catalog
  Physical/PhysicalWhy): statement or MIXED events cannot be filtered to one
  database or moved to another name. mysqlbinlog must match the server's
  flavour (`myToolIsMariaDB` resolves the symlink; MariaDB's prints no
  "MariaDB" in --version).
- Restore (`myLoadChain`): load the full, then per part `mysqlbinlog
  --start-position --rewrite-db=src->target --database=X [--skip-gtids on
  MySQL] [--stop-datetime on the last part]` | `mysql --binary-mode`.
  `--database` is applied after the rewrite on MySQL (target name) and
  before it on MariaDB (source name). `--stop-datetime` is read in the
  local zone. `myGuardLog` refuses a log with a statement naming src from
  another default database.
- `myDefaults` puts `default-character-set` under [mysql]/[mysqldump], not
  [client]: mysqlbinlog rejects it.
- Stop at a moment: `GrantRestore.StopAt`, control `stopAtRule` (MSSQL or
  MySQL, an incremental with a base, time in (base.StartedAt, FinishedAt]).
- Tests: agent `TestMySQLChainBacksUpAndRestoresEachMoment` (both servers),
  `TestMySQLDumpPosition`, `TestMySQLGuardScan`.

## MongoDB fulls (2026-12)

`agent/backup_mongo.go`, format `mongodump-archive`. Full + logical only;
tunnel `Validate` refuses other kinds, Parts, Checks and replace mode.

- Tools: mongodump/mongorestore from `mongodb-database-tools`, signed in
  with `--config=<0600 yaml in a 0700 temp dir>` holding `uri:` (password
  never on argv; `moToolConfig`). `directConnection=true`.
- Dump: refuses a database with no collections (MongoDB has no such
  thing); `mongodump --db= --archive` piped through zstd, encrypted.
- Archive (`mongo_archive.go`, `readMoArchive`): our own parser of the
  mongo-tools archive spec (magic 0x8199e26d, header, metadata docs,
  segments, EOF headers with CRC-64 ECMA). `mongorestore --dryRun` misses a
  truncated archive, so verify and restore read it themselves. mongodump
  100.9+ writes time-series data under the collection's own name (older:
  `system.buckets.<name>`); views get empty segments. One database only.
- Restore: new only, on the replica set's primary (`moPrimary`),
  `--stopOnError --nsFrom=src.* --nsTo=new.*` (`moNSPattern` escapes `\`
  and `*`); "N document(s) failed to restore" is an error; failure drops
  the new database. Name rules `tunnel.ValidMongoDB` = web
  `restoreNameOk(…, 'mongodb')`.
- Test restore: Expected from the archive, room from dbStats, counts with
  CountDocuments. Corruption check `validate`: background only on a
  replica set (standalone refuses it), plain on a test copy.
- MongoDB 8.3 refuses anonymous buildInfo: `adminClient` tolerates code 13
  and reads the version after signing in.
- Tests: agent `TestMongoBackupRestoreVerifyAndTestRestore` (needs
  `ARGUS_TEST_MONGODB_PORT`, `ARGUS_TEST_MONGODB_ADMIN`), archive unit
  tests in `mongo_archive_test.go`, control `mongo_backup_test.go`, vitest
  in backupTests.test.tsx. Console: Backups rail item in MongoWorkspace.

## Backup destinations (2026-12)

- Per-organization named destinations (migration 142, `backup_targets`):
  kind `s3` (any S3-compatible bucket: AWS, Cloudflare R2, MinIO, Synology
  C2/Hyper Backup S3, other) or `smb` (Windows, Samba, Synology/QNAP shared
  folder). `database_backups.target_id` and
  `database_backup_schedules.target_id` (nullable, `ON DELETE SET NULL`);
  empty means the control plane's recordings store, as before.
- Code: `internal/storage/target.go` (`Target`, `BucketFolder`),
  `internal/smbshare` (go-smb2, signing required; `link` reconnects, `Upload`
  writes `.partial` then renames, `Get` resumes; `storage/smb.go` wraps it), `control/backup_targets.go` (store, routes
  `/api/v1/backup-targets`, `backupFilesFor`), console
  `BackupDestinations.tsx` (Settings › Backup destinations) and the "Kept in"
  `TargetPicker` in `DatabaseBackups.tsx`.
- Direct upload (2026-12; s3, and smb with `direct`, below): `GrantBackup.Direct` offers it; the
  agent asks with 'u' frames (`tunnel/backup_direct.go`), the control plane
  starts a multipart upload and signs one PUT per part bound to its number
  and MD5 (`control/backup_direct.go`, `storage/direct.go`), the agent sends
  them (`agent/backup_direct.go`). Reach is found out by asking the bucket's
  address first (any answer counts, 15 s). Any failure → 'abort' with why,
  then 'd' frames, passed on as they arrive (below), with the reason in the
  backup's note. `database_backups.sent_from` (migration 149) is
  server/control. An agent too old for it just streams; the note says to
  update it. Signed links never go in an error (`withoutLink`, `s3Code`).
  The control plane checks the object's size, not its hash: the hash is
  checked by a verify or a restore. Shares without `direct` and the
  recordings store always go through the control plane.
- Shares written by the server itself (2027-01, migration 151,
  `backup_targets.direct`, off by default, admins turn it on): the agent's
  `smbshare.NewSignedIn` opens the connection and relays NTLM ('u' signin);
  the control plane answers the challenge (`control/backup_share.go`,
  `smbshare/signin.go`) and returns the session key, never the password. The
  agent then has the account's rights on the share for that session, hence
  the switch, `maxShareSignIns` and the `db.backup_share_signin` audit event.
  Reads (restore, verify) go the same way. The agent writes `.partial` and
  renames; the control plane checks the size when it can reach the share.
- A dropped tunnel (2027-01, `GrantBackup.Ack`, `Answer.Shares`): the agent
  goes on with a dump, keeps the file and result (`agent/backup_resend.go`,
  30 min, in memory) until it hears kept/dropped; the control plane waits
  `resendPatience` (10 min, restarted while the agent says it is busy) and
  opens a `send` job (`control/backup_resend.go`), which goes on from
  `Offset`, or from nothing when it all arrived. A restarted control plane
  or agent does not resume: the schedule's retry takes a new backup.
- Streaming (2026-12, migration 150, `control/backup_stream.go`,
  `storage/upload.go`): 'd' frames are written straight to a
  `storage.Upload`, never to TMPDIR. `Direct` is offered for every
  destination so the agent's 'begin' announces size, kind and hash first; a
  non-bucket refuses it. Commit only after the result's size and SHA-256
  match; a share that reconnected is read back and hashed. A destination away
  for `streamPatience` (10 min) fails it; the agent waits `uploadStall`
  (12 min) per data frame, older agents 30 s. `database_backups.unfinished`
  (JSON key/ref/whole) is what to remove if the program ends first;
  `sweepLeftovers` does, 15 min after the row ended.
- Retry: a scheduled backup failing at stage start/uploading, or lost to a
  restart, sets `retry_at`/`retry_kind`/`retries` on its schedule
  (`backupRetries` 5, 20, 60 min); a retried failure does not count as a
  miss. A dump the database refused is not retried.
- Direct reads: `streamDown` first offers the agent a signed GET ('u' get,
  `offerDirect`) when `Answer.Direct` says it can and the file is in a
  bucket; the agent feeds it to the same `data` channel as 'd' frames
  (`fetchDirect`), resuming with Range, so every restore, test and verify
  gets it without knowing. On failure it says how many bytes arrived and
  the control plane sends the rest from there. A verify of a backup that is
  on the server too has the agent hash the bucket's copy (job `hash`,
  `hashDirect`), and hashes it on the control plane only when that fails.
- The agent never sees a destination's secret. The secret is sealed (AES-GCM, `storageKey`, AAD
  `backup-target-secret`), never returned (`secretSet` only), and kept on an
  edit only when the place and account are unchanged.
- Save checks first: write, read back and delete `CheckKey` in the folder, so
  a key without delete rights fails now rather than at retention.
- A destination's place (kind, endpoint, port, bucket, folder) cannot change
  once it holds backups; it cannot be deleted while it holds backups or a
  schedule points at it. Admin/owner only; audited `backup_target.*`.
- A backup whose destination cannot be opened fails at stage `start` naming
  it, before the agent is asked.
- Tests: `storage/target_test.go` and `control/backup_targets_test.go` run
  against a real share and bucket when `ARGUS_TEST_SMB`
  (`smb://user:pw@host:port/share/folder`) and `ARGUS_TEST_S3`
  (`http://key:secret@host:port/bucket`) are set.

## Selective backups (2026-12)

- A Postgres logical full can hold only some schemas (whole), tables and
  functions: `tunnel.BackupSelection` on `GrantBackup.Selection`, stored in
  `database_backups.selection` / `database_backup_schedules.selection`
  (migration 143). Code: `tunnel/backup_selection.go`,
  `agent/backup_selection.go`, console `BackupSelection.tsx`.
- Picker listing: backup job `objects` → pg-admin `backup-objects` (schemas,
  tables without partitions, functions as `quote_ident(name)(format_type,
  ...)` under an empty search_path, which is how pg_dump's TOC names them).
- Dump: pg-admin `backup-plan` resolves it: every touched schema is dumped
  with `--schema`, and the relations of a schema not picked whole that are
  not picked, not a partition/child of a picked table and not a sequence one
  owns go in `--exclude-table`. Names are double-quoted patterns. FKs to
  tables not in the backup are named (`DropFKs`) and reported in the note.
- After the read-back (`pg_restore --list --verbose`), `keepList` computes
  the entries a restore applies (stored as `keep_list`, sent back as
  `GrantBackup.Keep`, written to a `--use-list` file): functions of a
  partly picked schema that were not picked and that nothing kept depends on
  are dropped, with their comments/ACLs, and so are the dropped FKs. Schema
  names in the TOC are unquoted, so they are matched against the plan's.
- Rules: Postgres logical fulls only; restore into a new database only
  (replace refused by the route, `RunRestore` and `tunnel` Validate); test
  restores skip them (`UntestedBackup`, `RunBackupTest`); a schedule with a
  selection must have differentials, incrementals and tests off.
- An agent that predates this dumps the whole database and does not set
  `BackupResult.Selected`: the control plane fails the backup at stage
  `selection` asking to update the agent.
- Tests: agent `TestSelectiveBackupRestoresWhatWasPicked` (real Postgres:
  partitions, trigger function, FK to an unpicked table, schema with a
  space), `TestKeepList*`; control `TestSelectiveBackup*`,
  `TestScheduledSelectiveBackups*`; web `backupSelection.test.tsx`.

- Excluding tables (2026-12): `BackupSelection.ExcludeData` (what the
  console offers as "Exclude tables": the table is kept, its rows are not,
  pg_dump `--exclude-table-data`) and `ExcludeTables` (left out altogether,
  API only). `Except()` = excludes and no picks; mixing picks and excludes
  is refused by Validate. `Whole()` is true for every schema in an except
  selection, so keepList keeps every function. Agent `pgExceptPlan`: no
  `--schema` (`plan.All`, so extensions still dump); an excluded table
  brings its partitions/children, its owned sequences unless a kept
  table's default uses one, and every view built on it (recursive
  pg_rewrite, named in the note as AlsoOut); excluded-data trees are
  expanded to each partition (pg_dump before 16 does not follow
  partitions); FKs of kept tables to a left-out table, or to an emptied
  one from a table not emptied, are DropFKs. A table no longer there is
  named (`Gone`), not refused, so a schedule survives a dropped table.
  Same rules as other selections: Selected, new database only, fulls only,
  no tests. Tests: agent `TestExceptBackupLeavesOutWhatWasExcluded` (real
  Postgres), tunnel `TestExceptSelection`, control
  `TestScheduledBackupsCanExcludeTablesRows`, web backupSelection.test.tsx,
  e2e `backup-excludes.spec.ts`.

## Backup file names (2026-12)

- `database_backup_schedules.name_pattern` (migration 144, '' = Argus's own
  `backups/<db>/<id>.argusdump`) names the copy off the server, for every
  backup of the database (scheduled or by hand). Code:
  `control/backup_name.go`, console `BackupFileName.tsx` (field, chips,
  presets, preview) mirrors its validation and rendering.
- Placeholders `{db} {server} {engine} {type} {id} {YYYYMMDD} {HHmmss}
  {YYYY} {YY} {MM} {DD} {HH} {mm} {ss}`; `{type}` is full/diff/incr/part
  (part = selective full). Values are cleaned to `[A-Za-z0-9_-]`; the
  pattern may hold folders. Time = the backup's start, control plane local.
- In a destination the name is relative to its folder; in the control
  plane's storage it stays under `backups/<db>/`. The agent's own copy on
  the server is still `<id>.argusdump` (it finds files and manifests by id).
- The agent announces the kind before the upload, so `{type}` is the kind
  actually written (an incremental that fell back to a full says full).
- Collisions: `database_backups.file_name` + unique index
  `database_backups_file_name` over (target, file_name) for running/done
  rows reserves the name; a probe `Get` on the destination counts anything
  but not-found as taken. Taken → `name_<id8>`, then `name_<id>`, then
  Argus's own naming. Never overwrites: an upload's Commit refuses a name that is taken on a share.
- Back up now can name one backup: `BackupPlan.NamePattern` (POST
  `namePattern`; nil = schedule's, '' = Argus's own), kept on the row as
  `database_backups.name_pattern` (migration 147) because the name is
  rendered only after the agent's result. Console `BackupNowFileName`
  starts from the schedule's pattern and sends it only when changed.
- Download uses the file's name. Tests: `backup_name_test.go`
  (real Postgres for the store/upload ones), web `backupFileName.test.tsx`.

## Restore elsewhere, plain download, uploads (2026-12)

- Postgres logical backups only. Code: `control/backup_elsewhere.go`,
  `control/pgarchive.go` (reads a pg_dump header), console
  `BackupElsewhere.tsx` + `lib/backupElsewhere.ts`; migration 148.
- Restore onto another server: the restore row keeps the backup's
  `database_id` and names a database of the other server in
  `target_database_id`; the job goes to that server's agent, always mode
  `new`, always source `stream` (never `local`: the other agent has no such
  file). Owner on both databases. `GET .../restore-targets` lists one
  database per server the person may use. Audited on the server restored onto.
- `GrantRestore.NoPrivileges` → `pg_restore --no-privileges` for restores
  elsewhere and of uploads: GRANTs to roles missing there would each fail.
- The agent reads the archive's table of contents before it creates or
  renames anything, so an unreadable archive changes nothing. The first three
  pg_restore errors come back in the result's note, shown on the restore.
- Plain download: `.../download?plain=1`, DBA, decrypted as it is sent,
  audited as decrypted.
- A backup kept only on its server is downloaded, and restored elsewhere,
  by reading it from the agent there (`control/backup_read.go`, job
  `BackupJobRead`): nothing touches the control plane's disk, and the file is
  hashed as it passes. A wrong hash cuts the response off. The job takes no
  slot, so a slow browser blocks no backup. Agents from before it answer
  "unknown backup job", shown as "update the agent". The console asks
  `?check=1` first, because a failed download link shows a page of JSON.
- Upload: `POST .../backups/upload`, admin/owner role only, because a
  restore runs the archive's statements as the server's admin account.
  Custom format only. Encrypted as it arrives, spooled to the control
  plane's temp dir, then stored. The row is inserted only once stored, so
  an upload never takes the one-running-backup slot. Uploads
  (`uploaded_name <> ''`) are left out of retention, last-backup age and
  test restores, and stay until deleted.
- Tests: `backup_elsewhere_test.go` (real Postgres), `pgarchive_test.go`,
  agent `TestReadSendsTheFileAsItIs`,
  agent `TestRestoreElsewhereLeavesOutGrantsToMissingRoles`,
  `TestRestoreOfAnUnreadableArchiveCreatesNothing`, web
  `backupElsewhere.test.tsx`, e2e `backup-elsewhere.spec.ts`.
