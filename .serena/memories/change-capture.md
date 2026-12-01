# Change capture watch (Postgres)

Design: the project's `plans/cdc-watch/design.md`. SQL Server, MySQL and
MongoDB come later on the same panel shape.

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
`withCDCCount`. Reads through the control API, so any level sees it; quiet
and read-now need DBA.
