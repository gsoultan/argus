# Change capture watch (Postgres, SQL Server, MySQL, MongoDB)

Design: the project's `plans/cdc-watch/design.md`.

## Shape

- A slot belongs to a server, not a database, so everything is keyed by
  (asset, port): `cdc_servers` (settings + last reading) and `cdc_slots`
  (one row per slot, a gone slot kept 7 days with `gone_at`). Migration 125.
- `internal/control/cdc_watch.go` runs every 5 min (`RunCDCWatch`), per tenant,
  groups the Postgres databases by server (`cdcGroups`), and runs a `cdc`
  backup job (`tunnel.BackupJobCDC`, op `status`) on every Argus database of
  the server, capped at 20: slots are server-wide, but the unkeyed-table check
  reads each database's catalogue. One reading per server at a time
  (`cdcLock`); the panel's refresh uses `TryLock` and answers 409.
- The agent half is `internal/agent/pgcdc.go`, run by the pg-admin helper as
  postgres. The SQL is version-aware (wal_status 13+, spill 14+, failover 17+)
  and joins `pg_stat_replication` on `active_pid`. The agent measures the disk
  under `<data_directory>/pg_wal` itself.

The Postgres reading also carries `Conns` (how full max_connections is) for
the "connections nearly full" alert, `cdc_conns.go`; see
[postgres-access](postgres-access.md) "Connections, and a full server".

## Rules that are easy to break

- The reader is remembered: `cdcNext` keeps app/address/role when the slot
  goes idle, and `idle_since` is the last time it was seen read, not when the
  watch noticed. A slot made again under an old name is a new slot.
- Slots share WAL, so "kept" is the max, not the sum, and the disk-full rate
  is the fastest-growing slot (`cdcHoursLeft`).
- `argus_replica_*` slots belong to the replica watch: shown, never alerted
  on, never dropped (refused in the agent for both the guard and `slot.drop`).
- Quiet hides `idle` alerts only; `lost` always rings. Quieting clears
  `alerted='idle'` so no "no longer needs you" note follows.
- A person drops a slot with the admin op `slot.drop`, or creates one with
  `slot.create` (physical, or logical with a plugin, `pgoutput` by default),
  through their DBA session; `pgSlotGate` asks for approval of the exact
  statement (`tunnel.PGSlotText`) on a database whose changes wait. Names
  starting `argus_replica_` are refused for both. `slot.list` reads the same
  slots live (`cdcSlots`, shared with the watch) for the Replication page's
  Slots tab, which shows the watch's remembered last reader for a slot not
  active now.
- Readers are named by tool from application_name: `cdcReaderTool` /
  `cdcReaderName` (control/cdc_reader.go) and `readerTool` / `readerName`
  (web/src/lib/cdc.ts) are the same table and must stay in step; both
  have the same test cases. The guard drops through a system `cdc` job
  (op `drop-slot`), only with the guard on, the disk under `guard_full_h` from
  full, and the slot unread for `guard_idle_h`; it audits and alerts.
- Settings are admin/owner only, server-wide, audited (`db.cdc_settings`).
- Catch-up and restart loops (migration 128, `control/cdc_catchup.go`): the
  agent also reads the walsender's `sent_lsn` (behind the head, and read since
  `restart_lsn`), `pid@backend_start` and `confirmed_flush_lsn`. Active,
  logical and 16 MB+ behind is catching up; the rate is this connection's
  read over its age (one reading, since the watch sees one connection at
  most). A new connection with the confirmed position unmoved counts a
  restart; 3 in a row is a loop (`cdcLoopRestarts` = web `LOOP_RESTARTS`),
  alert kind `loop`, not hidden by quiet. Never advise "restart the reader"
  for these: each connect decodes from `restart_lsn` again (the class_slot
  incident, Hermod reconnecting every 90 s). The fix offered is
  `wal_sender_timeout` = 2 × the time left (1h to 24h) on the role, or
  `options=-c%20wal_sender_timeout%3D…` when ALTER ROLE gets 42501.

## Web

`web/src/components/DatabaseCDC.tsx` (rail item *Change capture*, Look
after, Postgres), words in `web/src/lib/cdc.ts`, rail count via
`withCDCCount`. `?panel=cdc&slot=<name>` opens that slot's drawer; the
PostgreSQL upgrade card links there for each slot in the upgrade's way. Reads through the control API, so any level sees it; quiet
and read-now need DBA.

## SQL Server (migration 126)

- Change data capture is per database, so its state is keyed by database:
  `cdc_ms_dbs` (reading, remembered readers, restarts, open alert kinds).
  Settings still live in `cdc_servers` by (asset, port); `autofix` (on by
  default) and `away_pct` were added there. The watch's lock key for a SQL
  Server database is `cdcKey{db.ID, 0}`.
- Agent half: `internal/agent/mscdc.go`, run as the admin login, ops
  `status`, `start-job` (capture|cleanup) and `start-agent` (Windows only;
  on Linux Agent is part of the server and needs mssql-conf).
- `start-job` never starts a disabled job: someone turned it off. A job
  already running counts as started.
- Autofix: `cdcMSFixes` decides; three starts per job per hour
  (`cdcMSRecent`), then one give-up record and a critical alert, and no more
  tries that hour. After giving up, the panel shows the problem as the
  person's, with `sp_cdc_start_job`.
- A reader is a session whose last statement touched the cdc functions; one
  away for `away_pct` of the cleanup retention rings, with the time left
  before its changes are deleted. The panel's fix doubles the retention.
- Problems are computed server-side (`cdcMSPanelProblems`) and sent with the
  view, so the web never re-derives them.
- Web: `web/src/components/DatabaseCDCMSSQL.tsx`, same rail item, readable at
  any level like the Postgres one.

## MySQL / MariaDB and MongoDB (migration 127)

- The binlog and the oplog are the server's, so these are keyed by (asset,
  port) like Postgres: `cdc_servers.log_reading` (the agent's status as
  sent), `log_readers` (remembered 30 days), `log_alerted`. One database per
  server is read a round (`cdcLogGroups`, first that answers).
- Agent: `internal/agent/mycdc.go` (as the MySQL admin; processlist
  `Binlog Dump%`, `SHOW BINARY LOGS`, the variables) and
  `internal/agent/mongocdc.go` (as the admin file's account, which needs
  clusterMonitor). Both are `status` only; `GrantBackup.Validate` refuses any
  other op, and MongoDB has no other backup job.
- A change stream between getMores is an idle cursor with no client or app
  name, so `$currentOp` is sampled 4 times, 300 ms apart, keyed by cursor id;
  the named sample wins. `ListCollectionNames` cannot filter on options
  (nameOnly), so pre-images use `ListCollectionSpecifications`.
- Away = window (binlog expiry, or the oplog's first-to-last span) × away_pct.
  Only `away:` problems ring (`db.cdc_away`); settings checks are panel-only,
  `info` until a reader has been seen. MongoDB fixes are admin commands the
  editor refuses (`adminCommand`), so they are `you` with a command to copy.
- Web: `web/src/components/DatabaseCDCLogs.tsx`: `MySQLCDCPanel` in the
  database workspace, `MongoCDC` as a modal from the MongoDB workspace rail.

