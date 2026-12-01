# Change capture watch (Postgres, SQL Server)

Design: the project's `plans/cdc-watch/design.md`. MySQL and MongoDB come
later on the same panel shape.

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
- A person drops a slot with the admin op `slot.drop` through their DBA
  session; `pgSlotDropGate` asks for approval of the exact statement on a
  database whose changes wait. The guard drops through a system `cdc` job
  (op `drop-slot`), only with the guard on, the disk under `guard_full_h` from
  full, and the slot unread for `guard_idle_h`; it audits and alerts.
- Settings are admin/owner only, server-wide, audited (`db.cdc_settings`).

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
