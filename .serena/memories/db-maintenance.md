# Database maintenance

Postgres maintenance runs from the workspace's *Maintenance* panel
(`web/src/components/DatabaseMaintenance.tsx`, `web/src/lib/maintApi.ts`).
Design: `/mnt/project-files/db-maintenance/design/` (project files). PR 1 is
run-now; PR 2 the survey, the Due list, alerts and the kinds below; plans,
windows and other engines come later.

**Run model.** `db_maint_runs` (migration 135). States: waiting (approval),
queued, running, cancelling, done, failed, cancelled, denied, interrupted. A
partial unique index allows one queued/running/cancelling run per database;
`ErrMaintBusy` maps the violation to a 409.

**Statement.** Built only from kind + target by `tunnel.MaintText`, on both
sides; never from text a person typed. Kinds `pg.analyze` (light),
`pg.vacuum`, `pg.freeze`, `pg.reindex` (heavy), `pg.vacuum_full` (locks, one
table), `pg.drop_invalid` (drops, one index, re-checked invalid on the
server), `pg.autovacuum` (light, one table, options from
`MaintAutovacuumOptions`; "" resets). No whole-database reindex. The agent
reads an autovacuum target's reloptions first and returns them as
`MaintResult.Before`, stored as the run's `undo`: the undo reflects the
table just before the change, not the survey.

**Transport.** A maint job on the backup service (`tunnel.BackupJobMaint`,
`GrantMaint`), like CDC and cluster jobs: the control replica holds the
stream (`API.RunMaint`), writes progress every 5 s, and cancels by context.
The agent (`internal/agent/maint.go`) runs `argus-agent pg-admin` ops
maint-size/run/progress/cancel/cleanup.

**Postgres facts that shaped it.**
- `lock_timeout` also cancels REINDEX CONCURRENTLY's wait for old snapshots
  and DROP INDEX CONCURRENTLY; these kinds take SHARE UPDATE EXCLUSIVE and
  block nobody, so they run with `lock_timeout = 0`
  (`MaintBlocksWhileWaiting` is weight "locks" and `pg.autovacuum`, whose
  ALTER TABLE takes a lock that would queue writers behind it).
- VACUUM and REINDEX CONCURRENTLY refuse an implicit transaction: each SET
  and the statement go as separate simple queries.
- Killing the helper does not stop the backend: cancel is
  `pg_cancel_backend` on the backend tagged `argus-maint:<run id>`.
- A stopped rebuild leaves an invalid `<name>_ccnew[N]`; cleanup drops only
  those that were not invalid before the run.

**Approval.** Principal `db:maint`, approval kind `data.change`. Needed for
heavy kinds and `pg.autovacuum` (`tunnel.MaintIsChange`) where
`Database.WritesNeedApproval()`, and always for locks/drops weights. Hooks: `maintDecided` in request decide and cancel,
`approveByPolicy`, `requestDirect`, `describeAsk`.

**Sweep.** `MaintSweep` in the per-tenant sweep marks runs with no update for
2 minutes as interrupted, and cancels waiting runs whose request ended.

**Survey and Due.** Job `maint-survey` (`tunnel.PGMaintSurvey`), read by the
pg-admin helper (`internal/agent/maint_survey.go`); no session query text is
read, because surveys are stored. Stored in `db_maint_survey` (migration
136, one row per database; a failed try keeps the last facts and sets
`error`). `ClaimMaintSurvey` is the one-statement gate for the 6 h loop
(`RunMaintSurveys`, 1 h retry after a failure) and the 15 min ask gap, and
keeps two control replicas from surveying together. The Due rules are Go
(`internal/control/maint_due.go`), run on read; bloat is estimated from
relpages/reltuples/pg_stats widths/fillfactor, never pgstattuple. Alerts
(`maint-wrap:<db>`, `maint-seq:<db>:<seq>`) are raised before the survey is
recorded, so the console never sees a finished survey without its alerts;
`alerted` dedupes them and a key change (warning to critical) rings again.
pg_repack is deferred: cancelling it cleanly needs control of a child
process that leaves triggers behind when killed.

**Plans and windows.** Table `db_maint_plans` (migration 137): window days,
start minute and length on the server's clock (`PackagePolicy.clockOffset`:
org time zone, else the agent's reported offset), and a `work` list of Due
rules (`maintPlanRules`). Versions: a change on a database whose writes need
approval is stored as `pending` and filed as a `db:maint` request;
`maintDecided` falls through to `maintPlanDecided` when no run matches. A new
plan waiting for approval is version 0 and is deleted on deny; turning a plan
off never waits. `RunMaintPlans` (1 min) does one `TickMaintPlans`: cancel
queued/running runs past `window_end` (cancelled by "the maintenance window
closing"), then per database start a `scheduled` run first, else plan work
from a survey under 12 h old, skipping what already ran in this window, only
when at least 10 minutes of the window are left. `planCovers` never lets a
lock run from a plan; the only drop is an invalid-index `_ccnew`. Runs gain
`plan_id`, `plan_version`, `window_start/end`, and states `scheduled` (an
approved run sent to the next window) and `skipped` (no plan left on).

**SQL Server (PR 4).** Kinds `ms.stats|reorganize|rebuild|rebuild_offline|
resume|abort|checkdb|history|errorlog` (`internal/tunnel/maint_mssql.go`);
`MaintEngine` maps the `ms.` prefix. The agent (`internal/agent/maint_mssql.go`)
opens a connection *directly in the database* and pins a `db.Conn` for the run:
go-mssqldb resets a pooled session between statements, so `USE` and
`SET LOCK_TIMEOUT` are lost otherwise. Cancel is `ALTER INDEX … PAUSE` for a
resumable rebuild, else `KILL spid`; `ALTER INDEX ALL` cannot be RESUMABLE
(11433), so resumable means one named index. A paused run is stage `paused`
(state done at its MAX_DURATION, cancelled otherwise), set from
`MaintResult.Paused`. Survey `MSMaintSurvey` reads datetimes in UTC via
`DATEPART(TZOFFSET, SYSDATETIMEOFFSET())`; `sp_enumerrorlogs` Date is localized
text (`msLogDate`); `DBCC DBINFO` `dbi_dbccLastKnownGood` is 1900 when never run.
Due rules `internal/control/maint_due_mssql.go`; plan rules are per engine
(`planRules(engine)`); the scheduler passes `maxMinutes` = minutes to window end
minus 5 to a resumable rebuild (`resumableUntil`). Alerts `maint-checkdb:<db>`
(14 days, warning) and `maint-suspect:<db>` (critical). The agent tests need a
real SQL Server (`ARGUS_TEST_MSSQL_SA_PASSWORD`); CI does not run them.

**MySQL and MariaDB (PR 5).** Kinds `my.analyze|histogram|optimize|rebuild_offline|check`
(`internal/tunnel/maint_mysql.go`); the target's Schema is the database, and the agent
refuses another. ANALYZE, OPTIMIZE and CHECK TABLE report failure as answer rows
(Msg_type error, or a CHECK status other than OK), not as an error: `myMaintSend` reads
them. `my.optimize` is refused unless InnoDB without FULLTEXT (then it is online);
`my.rebuild_offline` is `ALTER TABLE … FORCE, ALGORITHM = COPY` (weight locks, like
`my.check`). `local` adds NO_WRITE_TO_BINLOG. Every run sets `lock_wait_timeout`;
cancel is `KILL QUERY` from a second connection. The agent pins one `sql.Conn` per pool
(session settings: `information_schema_stats_expiry = 0` so sizes are current on
MySQL 8). Progress: MariaDB `PROCESSLIST.PROGRESS`; MySQL `events_stages_current`, off by
default and never turned on by Argus. Survey `MyMaintSurvey` (database, tables, DATA_FREE,
FULLTEXT, `MODIFIED_COUNTER` from `INNODB_TABLESTATS` / MariaDB `INNODB_SYS_TABLESTATS`,
needs PROCESS). Stored facts with neither versionNum nor edition decode as MySQL. Due
`internal/control/maint_due_mysql.go`: data-free (skipped in a shared tablespace),
stale-stats; no alerts. Agent tests run on a Docker MySQL or MariaDB via its socket
(`ARGUS_TEST_MYSQL_SOCKET`, port 3306 is the server's own port, not the published one).

**MongoDB (PR 6).** Kinds `mo.validate|plan_cache_clear` (light), `mo.compact` (heavy),
`mo.compact_primary` (locks), `mo.rebuild_index` (drops), in `internal/tunnel/maint_mongo.go`;
the text is mongosh (`db.getSiblingDB(..).runCommand(..)`, names via `MongoJS`). Schema is the
database, Table the collection, Index for a rebuild. The agent (`internal/agent/maint_mongo.go`)
signs in with the admin file on the entry's member, reads hello/replSetGetStatus, and works on
the primary by name (validate, plan cache, rebuild) or on each healthy secondary directly
(`moMaintAccess.member`, same credentials, client with no CSOT timeout). Every command carries
`comment: MaintRunTag(id)`; `$currentOp` on `command.comment` gives progress (index build
`progress.done/total`) and the opids to killOp. Rolling compact waits for each member to be a
healthy secondary within 60 s of the primary; compact on a primary needs force in 7.0, so Argus
never does it in place: a one-member set is refused. `mo.compact_primary` = replSetStepDown 60,
wait for a new primary, compact the old one. fsync before measuring, or WiredTiger's sizes miss
the writes since the last checkpoint. Rebuild refuses unique indexes and ignores a cancel after
the drop. Survey `MoMaintSurvey` (storage/free/index free from collStats block-manager, TTL
expired counted through the index with a hint, up to 10,000). Stored facts with `ttlMonitor`
decode as Mongo; `Store.MoValidated` reads the last mo.validate run per collection for the
`validate` (monthly, 25 at a time) and `validate-failed` Due rules (damage = error starting
"validate found", the agent's own words). Plan rules `validate`, `free-space`. Console:
`MongoMaintenance` modal in `MongoWorkspace`. Agent tests need `ARGUS_TEST_MONGODB_PORT` and
`ARGUS_TEST_MONGODB_ADMIN`; a 3-member set on host ports runs the rolling and step-down paths
(the image `mongodb/mongodb-community-server` pulls when docker.io's library is rate-limited).

**ClickHouse (PR 7).** Kinds `ch.optimize` (heavy, needs option `partition`), `ch.materialize_ttl`
(heavy, optional `partition`), `ch.optimize_final` (locks: it locks nothing, but rewrites the table,
so plans never run it), `ch.kill_mutation` (drops, option `mutation`), `ch.drop_detached` (drops,
option `parts`, comma list of up to 100, one `ALTER … DROP DETACHED PART … SETTINGS
allow_drop_detached = 1` line each, split by MaintStatements), in `internal/tunnel/maint_clickhouse.go`.
Partition, mutation and part names are allowlisted tokens and quoted with ClickHouseString. The
agent (`internal/agent/maint_clickhouse.go`) runs as the clickhouse admin with query_id
`MaintRunTag(id)`; OPTIMIZE gets `optimize_throw_if_noop=1` so "nothing merged" is an error that
says why. KILL QUERY does not stop OPTIMIZE's merge (it waits for it): cancel = KILL QUERY +
`SYSTEM STOP MERGES t` (aborts the merge, OPTIMIZE fails "Cancelled merging parts") then
`SYSTEM START MERGES t`, always, retried. MATERIALIZE TTL runs with `mutations_sync=0` and is
followed in system.mutations; a fail reason or a cancel kills it. Survey `ChMaintSurvey`
(partsToDelay/partsToThrow from merge_tree_settings, MergeTree tables, top 50 partitions by
active parts, unfinished mutations, detached_parts, system *_log tables with TTL or not). Stored
facts with `partsToThrow` decode as ClickHouse. Due `maint_due_clickhouse.go`: parts (low ≥300,
medium ≥ delay/2, high ≥ delay), mutation-failed, mutation-slow (>24 h), detached
(`CHDetachedDroppable` reasons only; reason "" = detached by a person, never offered),
system-log-ttl (≥1 GiB). Alert `chparts:warning|critical`, subject `maint-chparts:<db>`. Plan
rule `parts`. `maintKey` includes the `partition` option, so a window merges each due partition
of a table. Agent tests: `ARGUS_TEST_CLICKHOUSE_PORT`; the static binary from the GitHub
release (`clickhouse-common-static-*.tgz`) runs without Docker; ReplicatedMergeTree needs
`keeper_server` (with `enable_ipv6=false` where the container has no IPv6),
`interserver_http_port` and the `{shard}`/`{replica}` macros.

**Redis and Valkey (PR 8).** Kinds `rd.memory_purge` (light), `rd.aof_rewrite`, `rd.defrag`
(heavy, option `maxMinutes` 1–240, default 30), in `internal/tunnel/maint_redis.go`; every kind
takes an empty target (the whole server's) and refuses any other. Maint and maint-survey are
the only backup jobs for engine redis; the grant's Name is the db number (ValidRedisDB) and its
ConfigPath the redis.conf whose requirepass the agent signs in with (`redisSession.adminConn`,
which falls back to the conf's unixsocket). Agent `internal/agent/maint_redis.go`: one admin
connection; INFO sections read one at a time and CONFIG GET one name at a time (older servers).
BGREWRITEAOF is followed by `aof_rewrite_in_progress`/`aof_rewrite_scheduled`, progress
`current_fork_perc`; a cancel after it is sent only changes the phase (cannot be stopped).
Defrag: CONFIG SET activedefrag yes, follow `active_defrag_running` until 3 idle samples (or 6
with none moving) or the limit, then set it back to what it was, deferred, retried; a cancel
turns it off at once. Refusals: loading; AOF off/running/scheduled/disk; not jemalloc;
activedefrag on; allocator_frag_bytes/ratio under active-defrag-ignore-bytes/-threshold-lower.
Ubuntu's redis-server is jemalloc but refuses activedefrag, so the defrag loop is tested against
a fake RESP server (`TestRedisDefragFollow`). Survey `RdMaintSurvey`; stored facts with
`autoRewritePct` decode as Redis. Due `maint_due_redis.go`: swapping (ratio < 0.9, high, no
action), fragmentation (ratio ≥ 1.5 and ≥ 100 MiB over; high ≥ 2.0 and ≥ 1 GiB; defrag when the
allocator's holes pass Redis's thresholds, else MEMORY PURGE; nothing on libc), aof (≥ 2× base
and ≥ 64 MiB, medium ≥ 4×; a failed rewrite is high), aof-write (high, no action), doctor (low,
the text as evidence). No alerts. Plan rules `aof`, `fragmentation`; the scheduler caps a plan's
defrag `maxMinutes` at the window's end less 5 minutes. Console: `rdOptions`, `RD_PLAN_RULES`,
server facts `jemalloc`/`aof`/`activeDefrag`, and a Maintenance tab in RedisWorkspace's rail.

**Fleet view (PR 9).** `GET /api/v1/maintenance[?from=RFC3339]` in `internal/control/maint_fleet.go`:
the databases with a maintenance engine the person may read (auditor: all; else
`DatabasesFor` with a Level, not ones only Approvable; then `filterByService`), each with its Due
(`maintSurvey.due()`), survey time/error, count of plans on, and `planWindows` over [from,
from+7d) on its server clock (`maintFleetClocks` reads the update policy once and each host's
report once). `planWindows` includes a window already open at `from` with its real start, steps
past each window's end, and is bounded at 16. Runs: `Store.MaintRunsFleet`, not finished or
finished in the 7 days before, newest first, at most 200. Store only: no agent call. Console:
`routes/databases.maintenance.tsx` (Due, This week, Runs cards; each database links to
`/databases/$dbId?panel=maintenance`), `maintFleetQuery` (key `maintenance-fleet`, invalidated by
every maintenance mutation), `fleetDue`, `weekDays`, `windowsOn` in `maintApi.ts`; a Maintenance
button on the Databases page for everyone.

**Index changes as the owner (2026-12).** Kinds `pg.create_index` (heavy and
`MaintIsChange`: waits where writes do) and `pg.drop_index` (drops: always
waits), in `internal/tunnel/maint_index.go`. Why: Postgres lets only a table's
owner index it, and the DBA level role owns only what it made or adopted from a
superuser, so an application role's tables were out of reach; granting owner
roles to DBAs would skip approval. The agent runs them as `postgres` like any
maint run, so the index belongs to the table's owner. Options are structured
(`columns` JSON `[{name,desc}]`, `include` JSON list, `method` from
`MaintIndexMethods`, `unique`), parsed strictly; no WHERE and no expression key,
since those would run a person's code as the admin account. Identifiers go
through `PGIndexIdent` (bare unless upper case or a keyword), mirrored by
`web/src/lib/indexes/owner.ts` for the preview; both tests hold the same texts.
Agent pre-checks in `maintRun` (`maintCanCreate`: table exists, not
partitioned, name free, or names *Drop invalid index* for a failed build's
leftover; `maintCanDrop`: an index, not partitioned, no `pg_constraint.conindid`
on it). Size: 0 before, the new index after. On failure or cancel the target
index, if invalid now and not invalid before (`maint-size` lists them), is
dropped concurrently: a failed build's leftover, or a stopped drop finished.
`finishMaint` ends every audit detail with who asked and who approved
(`maintWho`); `maintDecided` sets `run.DecidedBy` before starting. An agent
from before these kinds fails with `unknown maintenance kind`, which
`maintAgentError` turns into "update the agent". Console: not in the Run form
(`OWNER_INDEX_KINDS`); the Indexes page's New index and Drop have *Run as*
(`OwnerIx`, `useOwnerIndexes` in SqlIndexes, Postgres at DBA), and a
"must be owner" refusal offers it.

**Any owner-only statement, as the owner (2026-12).** Kind `pg.as_owner`
(`internal/tunnel/maint_owner.go`, agent `internal/agent/maint_owner.go`):
weight `locks`, not `MaintIsChange`, so it always waits for someone else (Argus
acts as another role). Option `sql` is the statement as typed;
`ParseOwnerStatement` reads which object's owner it needs (relation, schema, or
for `ALTER ROLE … SET/RESET` the role itself) from a fixed set of forms and
refuses the rest with what to do instead; the target is always derived from
the statement (`postMaintRun` overwrites whatever the request named, keeping
only `target.schema` as the schema an unqualified name is looked for in,
default `public`), and `MaintText` refuses a target that is not what the
statement names. `MaintTarget` gained `object`/`role` for this kind only. The
agent reads the owner (`maintOwner`) at `maint-size` and again at
`maint-run`, refuses superusers, `pg_` / built-in roles, members of
`pg_read/write_server_files` or `pg_execute_server_program`, and
`argus-managed` roles; then `SET search_path` (relation targets), `SET ROLE
owner`, runs the statement via `pgRead` (extended protocol: one statement
only), `RESET ROLE`. The design point is `SET ROLE`, not superuser: Postgres
checks the statement as the owner's (an index needs CREATE on the schema, a
superuser-only setting is refused). `maint-run` returns the owner in `Data`;
`MaintResult.RanAs` → column `db_maint_runs.ran_as` (migration 139) → audit
"Ran as X, the owner of Y." before `maintWho`. `POST …/maintenance/runs` with
`check: true` returns `{statement, target, weight, waits}` and makes nothing.
Console: `AskAsOwner` under a 42501 in ResultsGrid at DBA on Postgres when
`mayRunAsOwner(sql)` (a verb prefilter only; the control plane's check is the
authority), and for `ALTER ROLE … SET` instead of "whoever runs this
Postgres". Not offered under Run (`OWNER_KINDS`).

**Changing an owner, and runs behind a proxy (2026-12).** `ALTER <relation
kind>|SCHEMA … OWNER TO role`, alone in the statement, is a hand-over
(`OwnerStatement.NewOwner`, `HandOver()`): SET ROLE cannot carry it (Postgres
asks the owner to be able to SET ROLE to the new owner, and a superuser-owned
object is refused as an owner). `MaintText` gives Argus's own text built from
the names (`handOverText`, schema written out), which is what the approver
reads and what runs. Agent `handover.go`: `handOverCheck` at maint-size and
again at maint-run reads the current owner (any, superuser included) and
refuses Postgres's own schemas (`pg_*`, information_schema); the new owner gets
maintOwner's refusals (`maintOwnerRole`, `ownerRefused(…, giving)`) and must
have CREATE on the relation's schema (the error names the GRANT). It runs on
the admin connection, no SET ROLE. `MaintResult.RanAs` is the admin account,
`HandedFrom` the old owner; audit "Handed X from A to B, run by Argus as
postgres."; check answer and approver text carry `handsTo`. Console:
`changesOwner(sql)` words the offer "Ask Argus to change the owner…" and the
dialog "Change the owner". OWNER TO next to other subcommands is refused.

**Offered without a refusal first (2026-12).** `useAsOwner` (AskAsOwner.tsx)
is the one check-and-send flow; besides the 42501 offer it serves Change
owner… (`ChangeOwner.tsx`, tree ⋯ menus, DBA) and the table designer's "The
schema's owner". `CREATE TABLE schema.t` is a pg.as_owner form with the schema
as its object, so it runs as the schema's owner; an unqualified name is
refused. `ownerSQL` reads `pg_database_owner` (public, 15+) as the database's
owner. `lib/pgOwners.ts` mirrors the agent's refusals only to avoid offering
what would fail after approval; keep the two alike.

Runs never go through a pool: `backupJob.maintWhere` sends maintenance and the
survey to Postgres itself; an entry that kept this server's default socket
while PgBouncer here sends the database elsewhere goes there (`sentOn`), and
`Backup`'s default Admin is `withPooledRemote(cfg.PGRoot, …)`, so a Postgres on
another server is reached with a password PgBouncer has, as sessions do.
`GrantBackup.Validate` lets maint and maint-survey (only) name such a host
(`reachedThroughPooler`); the agent still refuses any host its PgBouncer does
not send to. Disk-room checks are skipped there (the disk is the other
server's).
