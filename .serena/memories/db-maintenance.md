# Database maintenance

Postgres maintenance runs from the workspace's *Maintenance* panel
(`web/src/components/DatabaseMaintenance.tsx`, `web/src/lib/maintApi.ts`).
Design: `/mnt/project-files/db-maintenance/design/` (project files). PR 1 is
run-now; plans, the Due list, signals and other engines come later.

**Run model.** `db_maint_runs` (migration 135). States: waiting (approval),
queued, running, cancelling, done, failed, cancelled, denied, interrupted. A
partial unique index allows one queued/running/cancelling run per database;
`ErrMaintBusy` maps the violation to a 409.

**Statement.** Built only from kind + target by `tunnel.MaintText`, on both
sides; never from text a person typed. Kinds `pg.analyze` (light),
`pg.vacuum`, `pg.freeze`, `pg.reindex` (heavy). No whole-database reindex.

**Transport.** A maint job on the backup service (`tunnel.BackupJobMaint`,
`GrantMaint`), like CDC and cluster jobs: the control replica holds the
stream (`API.RunMaint`), writes progress every 5 s, and cancels by context.
The agent (`internal/agent/maint.go`) runs `argus-agent pg-admin` ops
maint-size/run/progress/cancel/cleanup.

**Postgres facts that shaped it.**
- `lock_timeout` also cancels REINDEX CONCURRENTLY's wait for old snapshots
  and DROP INDEX CONCURRENTLY; these kinds take SHARE UPDATE EXCLUSIVE and
  block nobody, so they run with `lock_timeout = 0`
  (`MaintBlocksWhileWaiting` is only for weight "locks").
- VACUUM and REINDEX CONCURRENTLY refuse an implicit transaction: each SET
  and the statement go as separate simple queries.
- Killing the helper does not stop the backend: cancel is
  `pg_cancel_backend` on the backend tagged `argus-maint:<run id>`.
- A stopped rebuild leaves an invalid `<name>_ccnew[N]`; cleanup drops only
  those that were not invalid before the run.

**Approval.** Principal `db:maint`, approval kind `data.change`. Needed for
heavy kinds where `Database.WritesNeedApproval()`, and always for locks/drops
weights (none yet). Hooks: `maintDecided` in request decide and cancel,
`approveByPolicy`, `requestDirect`, `describeAsk`.

**Sweep.** `MaintSweep` in the per-tenant sweep marks runs with no update for
2 minutes as interrupted, and cancels waiting runs whose request ended.
