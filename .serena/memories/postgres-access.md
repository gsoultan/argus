# Postgres access

Databases are a fourth thing a person opens from the console, after a
terminal, files and a desktop. Design and mockups: the project's
`plans/postgres-access/`. Code: `internal/tunnel/postgres.go` (frames, grant
payload, row encoding, recording chain), `internal/agent/postgres*.go`
(session, role provisioning helper, recording), `internal/control/databases.go`
+ `database_routes.go` + `postgres.go` (tables, API, ticket, relay),
`web/src/components/DatabaseWorkspace.tsx` and `web/src/routes/databases.*`.

## Shape

- A `databases` row belongs to an asset; the agent on that asset opens it over
  a local socket or loopback only (`tunnel.LocalPGHost`). `database_assignments`
  gives a team or a person a level: read / write / owner / dba, optionally
  "needs approval" (default on for write+ on a production label, decided in
  the console, not the server).
- Levels are Postgres group roles `argus_<level>_<db>` plus `argus_people`;
  each person gets `tunnel.PersonalRole(login)`, marked with a `COMMENT`
  (`argus-managed owner=<email>`) so the helper never touches a role it did
  not make. Enforcement is Postgres grants, never a SQL parser. Owner/DBA
  sessions `SET ROLE` to the level role so what they create belongs to the
  level, not the person.
- The ticket route (`POST /api/v1/databases/{id}/ticket`) decides the level
  (`DatabaseAccess`: highest row that needs no approval; an approval row counts
  only while an approved request is unexpired; admins are dba). The relay
  signs a `Grant` with `GrantDB` (db id, name, host, port, level, limits) and
  the agent verifies it like any grant. Principal is `role@level`.
- The agent runs `argus-agent pg-admin` as the `postgres` account (peer auth,
  `runAs` shared with files) to open/close the role: NOLOGIN until a session,
  one-time SCRAM verifier with `VALID UNTIL`, locked and password cleared on
  close, backends terminated. The daemon never holds a superuser connection.
- Connect order: the database's host, then the other local way in (socket →
  127.0.0.1 or the reverse). A socket dir is usually under `local all all
  peer`, which refuses our roles; loopback is usually scram. Most servers need
  no pg_hba change; `argus-agent install` prints the line if they do.

## Many at once, and the ones added later (2026-11)

`database_bulk.go`: `POST /api/v1/database-access` (and `/plan`, `/remove`)
gives teams and people a level on many databases and brokers in one
transaction. It writes ordinary `database_assignments` rows, one audit entry
per row written, and never lowers anyone unless `lower` is set; the plan and
the write share `planGive`, so the console's preview is what is written.
`later` adds a `database_access_rules` row (migration 069) per who and kind
(database or broker) on that one server; `applyRulesTo` writes rows for it
when a database is added (console or restore-into-new). Rows remember
`rule_id`; a hand edit through the single PUT clears it, so taking a rule
away with `takeAway` takes back only what is still its own. Deciding whether
a session opens never reads the rules table.

## Living beside other applications

- On its own, Argus only ever creates and alters roles that carry its
  `argus-managed` comment, and only adds grants to its own level roles.
  The one exception is a DBA acting through Roles & access (below), which is
  explicit, recorded and approved like any change. Sessions never revoke,
  drop or terminate anything else; `TestPostgresLeavesOtherRolesAlone`
  snapshots an application's roles, ACLs and default privileges around
  sessions at every level. Keep it that way.
- **DBA takes over what a superuser owns (2026-11).** Tables made as
  `postgres` (psql, migrations run as postgres) were out of reach of every
  level: Postgres lets only an owner index or alter, and `ownerReachSQL` never
  makes a level a member of a superuser. Each DBA open now runs
  `pgAdoptSuperuserObjects`: schemas, tables, views, sequences, trusted-
  language non-SECURITY-DEFINER routines and types a superuser owns in the
  database's own schemas go to `argus_dba_<db>`. Extension members, SECURITY
  DEFINER and untrusted-language routines, table-owned sequences, `argus_auth`
  and the trash stay put; roles are never touched. The statements are
  recorded as `admin` lines with request 0 right after `open`, so the relay
  audits them (`db.admin`). Owner is deliberately unchanged (the person chose
  DBA only): a DBA owning a table a superuser writes to can add a trigger
  that runs as that superuser. `TestPostgresDBAAdoptsSuperuserObjects`.
- The DBA level role holds read/write/owner `WITH ADMIN OPTION`, which is how
  the console's Roles panel grants a level to an application role; nothing
  below DBA can.
- PgBouncer: `GrantDB.PoolHost/PoolPort` (from `databases.pooler_host/port`)
  make the agent connect through the pooler first, falling back to Postgres.
  A pooled session sends no startup parameters but application_name
  (PgBouncer refuses unknown ones) and runs every statement as
  `BEGIN; SET LOCAL …; SET LOCAL ROLE …; <stmt>; COMMIT` unless the person is
  inside their own transaction, so transaction pooling is safe. PgBouncer
  authenticates Argus roles via `auth_query` against
  `argus_auth.pgbouncer_lookup(text)`, a SECURITY DEFINER function that
  answers only for argus-managed members of `argus_people`;
  `tunnel.PoolerAuthSetupSQL` is the only copy, run by the agent before every
  pooled open and shown by the console's Connection tab. The schema is
  `argus_auth`, not `argus`, because a role named `argus` would otherwise get
  its unqualified tables created there (`$user` in search_path).
- `TestPostgresPooledSession` runs a real PgBouncer in transaction mode when
  `pgbouncer` is on PATH (as `postgres` or `nobody` if root, since PgBouncer
  refuses to run as root).

## Console administration panels

`web/src/components/DatabaseAdmin.tsx`: Activity & locks and Roles & access
are plain recorded statements through `collect()` in DatabaseWorkspace, which
gathers one request's rows by id without touching the editor's result. The
`ready` answer carries `levels` (level role names) and `via`. Non-DBA levels
see a real gate on Roles; Activity works at every level with Postgres hiding
what the level may not see.

## Connections, and a full server (2026-12)

`tunnel/pgconns.go`, agent `pgconns.go` + `pgconns_helper.go`, control
`pgConnsGate` (statements.go) and `cdc_conns.go`, web `DatabaseConnections.tsx`
+ `lib/pgConns.ts`. Prompted by a person refused with 53300 ("remaining
connection slots are reserved for roles with the SUPERUSER attribute") whose
message told them to fix pg_hba.conf.

- Ops `connections` (read), `connections.end` (keys `pid@backend_start µs`,
  so a reused pid is left alone; superusers' and the helper's own never),
  `connections.reserve` (0..20; `ALTER SYSTEM SET reserved_connections` +
  `GRANT pg_use_reserved_connections TO argus_people`, 0 = RESET + REVOKE;
  `Restart` restarts the unit like extension.setup). All run by the pg-admin
  helper as postgres, which signs in on a superuser slot: that is why they
  work on a full server. Never reads query text. Text from `PGConnsText` on
  both sides; end/reserve wait for approval where writes do.
- reserved_connections is postmaster-context: read at start only. While it
  waits, pg_file_settings shows the new value with error "setting could not
  be applied", so `fileSetting` must not filter on `error IS NULL` (it did;
  the DB test caught ReservedNext reading 0). Postgres will not START if
  superuser_reserved + reserved >= max_connections, so reserve refuses
  anything leaving applications fewer than 10, using the next start's values.
- Before 16 nothing but superuser can be kept. The fallback, every version:
  `openPGSession` sees `errPGFull` (any way in got 53300) and, at DBA on
  local direct Postgres (`mayOpenFull`), opens with `conn == nil`, `full`
  set, ready `Full: true`; `pgFullAllows` lets only the three ops through,
  everything else answers code 53300. Below DBA the refusal is errPGFull's
  words, not pg_hba's. The console opens on Connections for a full session
  and adds a "not pg_hba.conf" line to a 53300 refusal.
- Nearly full: `PGConnCount` rides on the cdc watch's status reading
  (`PGCDCStatus.Conns`), ringing at 9/10 of ordinary slots
  (max - superuser_reserved - reserved), closing under 8/10;
  `cdc_servers.conns_alerted` (migration 141). Same thresholds in
  `lib/pgConns.ts`.
- `TestConnectionsOnAFullPostgres` fills a real server to 53300;
  `TestReservedSlotsLetArgusIn` needs a server already restarted with slots
  kept (it skips otherwise) and proves a write session gets its own
  connection then.

## Wire and cost

- Frames: `q` request, `a` answer (JSON), `r` row batch (binary: uint32 id
  then uvarint-prefixed cells, 0 = NULL, low bit = truncated at `MaxCell`),
  `l` recording line. One statement per request (extended protocol), request
  queue of 8, rate limit per minute, `MaxRows` ceiling 100,000.
- `RowEncoder` is zero-allocation per row (benchmark in `postgres_test.go`).
  The browser decodes batches into string arrays and renders a windowed
  table; 50,000 rows measured at ~1 s end to end and ~93 MB heap.
- Cancel is a context cancel plus an explicit `CancelRequest`, so a running
  statement stops within ~0.5 s rather than at `statement_timeout`.

## Recording

`.argussql`: one JSON line per event (open, stmt, done/error/cancel, close),
written before the statement runs, each line hashed over itself with `hash`
empty and naming the previous hash in `prev`. `tunnel.VerifyPGRecording` is
what the control plane's recording route and `argus-verify` use; it reports
the first broken line. The session row is `kind = 'database'`,
`protocol = 'postgres'`, `fidelity = 'statement'`, and the console replays it
as a statement list (`PostgresReplay`).

- **A statement is recorded whole or not run (2026-11).** A recording line
  crosses to the control plane as one frame (`tunnel.MaxFrame`, 256 KB), and
  JSON can make text up to six times longer (`<` is `\u003c`). So the bound
  is `tunnel.RecordedTextFits` on the encoded text, checked by the control
  plane and the agent before anything runs; both recorders also refuse a
  line past `MaxRecordLine` without writing it (`ErrRecordTooLong`), and the
  session goes on. `MaxSQL` and `MaxCommand` are 192 KB. Before this, a
  statement over ~190 KB failed verification (`VerifyPGRecording`'s scanner
  was capped under a frame), and one past a frame left the session deaf.
  The replay shows the first 1,500 characters with "Show all"; the file
  always holds the whole statement.
- **Watch live** on a database session sends the viewer recording lines
  (`{"type":"record","data":<line>}`) from the session's hub, broadcast under
  `recMu` so the order is the stored order; `StatementWatch` renders them
  with `PostgresReplay`. Result rows never go to the hub: they are not
  recorded, and a viewer sees what the recording holds. A late viewer gets
  the hub's 256 KB backlog of recent lines.
- The recording route answers 409 "still running" for an active session
  with no key yet, and the session page polls an active session so the
  replay appears when it ends instead of after a reload.

## Testing

- `internal/agent` Postgres tests need `ARGUS_TEST_PG_SUPER_DSN` (a superuser
  on a scratch database) and skip otherwise; `internal/control` database tests
  need `ARGUS_TEST_DATABASE_URL` as usual.
- The agent test harness talks to the service over `net.Pipe`, so a test must
  keep reading frames while it waits (a cancel sent from the test goroutine
  during `h.run`); a blocked `record()` otherwise looks like a slow cancel.
- Session ids are UUIDs minted by the agent (`sessionUUID`); the sessions
  table is keyed by uuid, and the first end-to-end run found a `pg-<hex>` id
  silently failing every upsert.
- The settings route is `databases.$dbId_.settings.tsx`: the underscore keeps
  it out from under the workspace route, which has no `<Outlet/>`.
- The control plane decodes request bodies with DisallowUnknownFields, so a
  console mutation must not pass its `{id, ...}` variables object as the
  body; strip the id first (this silently 400'd every settings save once).

## Editor autocomplete

`web/src/lib/sqlComplete.ts` (pure, tested) and `web/src/components/Autocomplete.tsx`
(a list under the caret of the native textarea; Ctrl+Space, ↑/↓, Enter/Tab, Esc).
Names come from the `schema` op as the person's role, like the tree, and are
not recorded: `kind: "completion"` answers schemas, the search_path, tables,
views, sequences and functions in one go (privilege-filtered the same way as
the tree, 20,000 rows max); columns come per table from `kind: "columns"`
only once a statement names the table, cached for the session (500 tables
max). An agent too old to know "completion" answers an error, which leaves
keywords and built-in functions. `web/src/lib/redisComplete.ts` is the same
for the Redis command line in `RedisWorkspace` (commands, subcommands, keys
the browser listed); the open list takes Enter and ↑/↓ before run and history.

## Extensions and logical replication (2026-11)

Design: the project's `plans/postgres-extensions-replication/`. Two more
left-bar entries, *Extensions* and *Replication*, in
`web/src/components/DatabaseExtensions.tsx` / `DatabaseReplication.tsx`.

- **Not plain recorded statements.** `CREATE SUBSCRIPTION`, `FOR ALL TABLES`
  and most `CREATE EXTENSION`s need superuser, which the DBA level role is
  not and stays not; and a subscription statement carries the publisher's
  password, which must never reach the recording. So they are a new `admin`
  op on the session (`tunnel.PGAdminOp`, kinds `extension.*`,
  `publication.*`, `subscription.*`) that the agent hands to the pg-admin
  helper (`postgres_admin_ops.go`): a fixed list, identifiers through
  `quoteIdent`, the conninfo built from fields with libpq quoting.
- **Built twice, pure.** `buildAdminSQL` has no database, so the agent
  records the redacted statement *before* the helper runs the real one and
  the helper rebuilds it from the same fields. The real statement exists
  only in the helper process. `Preview: true` returns the redacted text
  without running or recording, which is what the forms show above their
  button; the console never composes this SQL itself.
- **DBA decided twice.** The control plane refuses `admin` below dba (quick
  answer, no logging of the request); the agent refuses unless the *signed
  grant* says dba (the one that counts). Production therefore rides the
  existing DBA approval; there is no new approval type.
- **Recording and audit.** A mutation is an `admin` line (kind `admin`,
  SQL redacted) then `done`/`error`; lists and previews are not recorded.
  The control plane appends `db.admin` (warning) per `admin` line and counts
  it in `CommandCount`. `PostgresReplay` shows the line with "as the
  server's postgres account".
- **The password.** Argus stores none of it. Postgres holds the connection
  string in `pg_subscription.subconninfo` as always (superuser-visible);
  the list goes through `redactConninfo` (both libpq forms) before leaving
  the helper. `TestPostgresAdminOps` asserts the secret is in Postgres and
  nowhere else: not the recording, not the answer, not the list.
- **Server settings (`settings.set`, `tunnel/pgsettings.go`).** ALTER
  SYSTEM needs a superuser (or PG15+ GRANT ALTER SYSTEM ON PARAMETER), which
  the DBA role is not, so DBAs got 42501 on track_io_timing and every Tuning
  row read "not permitted". The helper runs `ALTER SYSTEM SET|RESET` per
  setting then `pg_reload_conf()`, and answers which settings are
  `pending_restart`. Only `tunnel.PGSystemSettings`: never one that runs a
  program, loads code, names a file or decides who signs in
  (archive_command, shared_preload_libraries, ssl_*, hba_file). Values match
  `^-?[A-Za-z0-9_.]{1,32}$`. ALTER SYSTEM is not transactional: on a refusal
  the earlier ones are already written, so they are reloaded and named.
  The control plane gates it like subscription.skip (`pgSettingsGate`:
  approval of the exact text where changes wait). The console offers it
  (`ApplySettings`) on the Tuning panel, Performance fixes, and a 42501 in
  the editor, only when `lib/pgSettings.systemSettings` reads the script as
  nothing but such settings; `web/src/lib/pgSettings.ts` mirrors the list.
- **ALTER ROLE refused in the editor.** The DBA level role has CREATEROLE,
  but since PG16 that only reaches roles it holds ADMIN OPTION on (the ones
  it made), so ALTER ROLE on an application's role is 42501 "permission
  denied to alter role". The refusal offers `role.alter` (`ApplyRoleChange`)
  only when `lib/pgRoleAlter.roleAlter` reads the script as one ALTER
  ROLE/USER of attributes, password, CONNECTION LIMIT, VALID UNTIL or
  RENAME; never SET / IN DATABASE / ALL / CURRENT_USER, an E'' literal, or a
  password already hashed (it would be hashed again).
- Dropping a subscription whose publisher is gone needs
  `SET (slot_name = NONE)` first or `DROP` fails trying to reach it;
  `PublisherGone` does that and the form says the slot is then theirs.

### Sign-in rules: pg_hba.conf (2026-12)

`hba` / `hba.set` (`tunnel/pghba.go`, agent `pghba.go` + `pghba_helper.go`,
console `DatabaseHBA.tsx` + `lib/pgHBA.ts`, rail key `hba`). Local Postgres
only. A change is the whole ordered list of entries (rules and include
directives) plus `Base`, the sha256 of the file read; a different file on
disk is refused. Each item carries `From` (its line) so the comment lines
directly above it (no blank between) move with it; loose comments, blank
lines and Network's `# argus` lines stay where they are, and extra rules go
after the last slot (above Argus's lines). Unchanged items keep their
original physical lines. Guards, in order: lockout simulation (first match
top down, tri-state: host names, @files, regexes and includes are "cannot
tell" and never called a lockout; `+group` and samerole are asked of the
server) for the helper (local, AdminUser, needs peer/ident/trust) and for
sessions (role over socket or 127.0.0.1, needs a password method or trust),
refusing only a way that works now and certainly would not; copy to
`.argus-previous`; write; `pg_hba_file_rules` errors put the file back;
reload; re-dial the helper's own sign-in (`withAdminDial` context value, set
by pgAdminDial and DSNAdmin) and on failure put back and reload again.
Approval text `PGHBAText` lists every rule canonically (comments dropped).
`pgHBAGate`: production always waits (even with writeApproval off), trust
off-server waits everywhere (`PGHBAAlwaysApproval`, checked again in the
agent), else WritesNeedApproval; `hbaAlwaysWaits` lets those be asked on
statements. Audited `db.hba_change`. Tests: `TestHBA*` (agent; the real one
needs ARGUS_TEST_DATABASE_URL with the file on this machine),
`TestPostgresHBAChangeWaits`, `databaseHBA.test.tsx`.

### Extensions loaded at start (2026-12)

`extension.setup` (`tunnel/pgpreload.go`, agent `pgpreload.go` +
`pgpreload_helper.go`): pg_stat_statements used to stop at CREATE EXTENSION,
so it looked installed while every read failed "must be loaded via
shared_preload_libraries". Now, for an extension on `pgPreloadLibraries`
(pg_stat_statements, pg_cron, timescaledb, citus, pgaudit, …) the helper adds
its library to shared_preload_libraries with ALTER SYSTEM (one literal per
entry, keeping what the config files already list, citus first) and reloads;
the agent restarts the postmaster's systemd unit (as for network.set) only
when the person chose "restart now"; then the helper runs CREATE EXTENSION
(after the restart: timescaledb/pg_cron refuse before). Postgres on this
server only (`localPG`); a session through a pool here is fine, since the
helpers sign in to Postgres directly (network, PITR and extension setup used to
refuse pooled sessions). One `admin` line, text from `PGExtensionSetupText` (names the
step, not the server's list, so control plane and agent agree), recorded
before anything runs; `pgExtensionSetupGate` asks approval of that text where
changes wait, and an approval without RESTART does not cover one with it.
settings.set still never touches shared_preload_libraries: this path writes
only a listed library the server has available. `extension.list` carries
`preload`/`listed`/`loaded`; the console says "waiting for a restart" or "not
loaded" and offers Finish setup, never just "installed". A restart ends the
session's own connection (no reconnect: the password is single-use); the
console says to reopen. DBA level now also holds pg_read_all_settings, so
Performance can read the setting itself. DB test needs ARGUS_TEST_PG_RESTART.

### Changing what exists (2026-11, second PR)

Lists read `pg_publication` / `pg_subscription` whole, so anything made
outside Argus is found; `SetUpBy` is empty for those (the UI says "not
through Argus"). Edits are more fixed kinds in `buildAdminSQL`:
`publication.options` (`ALTER PUBLICATION SET (publish, publish_via_partition_root)`,
the one change an all-tables publication allows), `subscription.publications`
(`SET PUBLICATION … WITH (refresh, copy_data)`; refresh needs it enabled) and
`subscription.options` (`SET (slot_name|NONE, synchronous_commit, streaming,
binary, disable_on_error)`). The subscription list carries binary/streaming
(PG14+) and disable_on_error (PG15+) as on/off strings, "" before; the
options form only sends what changed and hides what the server lacks.

### Why a subscription stopped (2026-11)

Postgres keeps only error *counts*; the message, table and LSN are in the
server log. `subscription.why` (read, not recorded; `postgres_subscription_why.go`)
has the helper (OS postgres) read the last 8 MB of the log: `pg_current_logfile`
jsonlog > csvlog > stderr plus the previous rotated file, else Debian's
`/var/log/postgresql/postgresql-<ver>-<cluster>.log`; otherwise `logNote` says
why not. Entries count as the subscription's by name, by origin `pg_<oid>` in
CONTEXT, or by the pid that logged "…for subscription X has started" (freed on
"(PID n) exited"). It returns facts only (table, change, xid, LSN, key);
`web/src/lib/pgSubscriptionWhy.ts` turns them into a cause and one fix. The
page loads it once per error count for each stopped row, and after Enable
re-reads the list for 12 s to say whether it stayed on.
`subscription.skip` = `SKIP (lsn)` + `ENABLE`, built in `tunnel.PGSubscriptionSkipSQL`
so the relay's `pgSkipGate` asks approval for the same text where changes wait.

## Finding databases, query tabs, saved queries, plans, diagram

- **Listing what a server has.** The agent's `dbdiscover` tunnel service
  (`internal/agent/dbdiscover.go`, grant field `Discover`) lists Postgres
  databases (pg-admin op `discover-databases`, owner and size), a Redis's
  logical dbs with key counts, or a RabbitMQ's vhosts (`rabbitmqctl
  list_vhosts`). It reads names only and never opens a workspace. The control
  plane serves it to admins at `GET /api/v1/assets/{id}/databases/discover`
  and marks entries already added; an agent too old to know the service is
  answered `state: "unsupported"` and the add form falls back to typing a
  name. Redis is one entry per server, so its picker is single-select.
- **Valkey is the redis engine** (2026-11). Same ACL users and RESP, so no
  new engine: the found app kind `valkey` adds a redis entry with config
  `/etc/valkey/valkey.conf`, and the agent falls back to that file when the
  entry has Redis's default path and no redis.conf exists (`redisConf`).
  `redisServerOf` reads `server_name`/`valkey_version` from INFO; the ready
  and discover answers carry `server: "valkey"` and the console names it
  Valkey. `ARGUS_TEST_REDIS_SERVER=valkey-server` runs every Redis agent test
  against Valkey.
- **Query tabs** (`web/src/lib/workspaceTabs.ts`): up to 10 per database,
  text kept in localStorage per database, results never stored. The session
  runs one statement at a time, so other tabs queue ("Run after X"). Ctrl+T
  and Ctrl+W cannot be taken from a browser; Ctrl+Enter runs, Ctrl+S saves.
- **Scripts (2026-11)**: the extended protocol refuses more than one
  statement ("cannot insert multiple commands into a prepared statement"),
  and that stays: one statement per request is what makes each recorded,
  guarded and checked on its own. So the console cuts a pasted script
  (`web/src/lib/sqlSplit.ts`: quotes, `$tag$` bodies, nested comments,
  parentheses, BEGIN ATOMIC) and runs it statement by statement on the same
  session, so BEGIN, temp tables and `pg_temp` functions last until the
  script ends them. It stops at the first failure, refusal or declined
  dialog, so a COMMIT after a failure is never sent, and says when a
  transaction is still open. A write is checked as a single one would be;
  one whose check touched only `pg_temp_N.*` tables goes on unasked.
  `internal/agent/testdata/script.sql` and its `.statements.json` are read
  by both the TS splitter test and the agent's real-Postgres test.
- **Saved queries**: migration 043, `internal/control/saved_queries.go`.
  Private or shared with everyone who can open the same database; author
  edits, author or admin removes; audited `db.query_saved`/`db.query_removed`.
- **Explain** (`web/src/lib/explainPlan.ts`): asked in TEXT format, one line
  per row, so no cell reaches the 64KB cell limit. ANALYZE of a statement that
  may write runs inside BEGIN/ROLLBACK; inside the person's own open
  transaction (tracked by `txAfter`) it is refused instead.
- **Diagram** (`web/src/lib/erd.ts`, `SchemaDiagram.tsx`): three catalog
  statements run as the person's role, so it shows only what they may see.
  MySQL/MariaDB (information_schema, the schema is the session's database,
  ids are table names) and SQL Server (sys views, ids are object_ids) send
  the same columns in the same order, flags as 't'/'f', so `buildErd` does
  not know the engine. SQL Server's column lists use FOR XML PATH ... TYPE,
  which needs QUOTED_IDENTIFIER ON (drivers set it; plain sqlcmd needs -I).
- **Query builder** (`web/src/lib/queryBuilder.ts`): `BQuery.dialect` picks
  the SQL. MySQL/MariaDB: backticks, JSON_UNQUOTE(JSON_EXTRACT), LIMIT.
  SQL Server: brackets, JSON_VALUE, TOP (n), GROUP BY expressions (it
  refuses positions). `catalogue(dialect)` holds the reads; their $1/$2 are
  turned into ? or @pN by the agent. Keep rows editable is Postgres only
  (`canEdit`): the grid writes back there only. MariaDB stores JSON as
  longtext, so its JSON columns are not offered for keys.

## Check before it runs, and the guard (2026-11)

`internal/tunnel/sqlclass.go` reads a statement's shape (`ClassifySQL`: verb,
DROP object, targets, top-level WHERE, CASCADE, a data-changing CTE) from its
words, skipping comments, literals and dollar quotes. It is **not access
control**: enforcement stays Postgres grants. `GuardSQL` uses it to stop
accidents in the agent's `run`, before Postgres sees the statement:

- UPDATE/DELETE with no top-level WHERE → `AR001`; TRUNCATE and DROP TABLE /
  SCHEMA / VIEW / MATERIALIZED VIEW → `AR002`; DROP DATABASE → `AR003`, never
  runs from a session. The first two run when `PGRequest.Confirm` equals the
  phrase `<db>/<targets>` the refusal carries (`PGAnswer.Guard`). The phrase
  is a pause for the person, not a secret.
- A refused statement is recorded as a `stmt` line plus an `error` line with
  the guard code, so the replay shows the attempt.
- **A script that only empties tables (2026-11)**: two or more plain
  `TRUNCATE [TABLE] a[, b] [CASCADE]` statements (all with or all without
  CASCADE; nothing else, no comments or options) are one set
  (`web/src/lib/bulkTruncate.ts`). The console reads `TRUNCATE_FACTS_SQL` as
  the person's role (sizes, owning extension, FK closure), shows one review
  (`BulkTruncate.tsx`), and sends one `TRUNCATE a, b, … [CASCADE]`. Past
  `tunnel.ManyTables` (3) targets the phrase is `<db>/<n> tables`. Running
  them one by one could never work: tables that point at each other must be
  emptied by one TRUNCATE.
  On MySQL/MariaDB and SQL Server (`TruncateSet.dialect`) a set is one
  table per statement, no CASCADE, no Trash. `truncateFactsSQL` reads their
  catalogues with the names as literals (direct FK edges only);
  `truncateScript` turns the plan into statements plus an `undo` that runs
  when the script stops part way: MySQL `SET @argus_fk_checks =
  @@FOREIGN_KEY_CHECKS, FOREIGN_KEY_CHECKS = 0` … restore (only when a key
  joins two tables in the set; a key from outside blocks), SQL Server
  `BEGIN TRANSACTION` … `COMMIT` with `IF @@TRANCOUNT > 0 ROLLBACK` as undo
  (skipped inside the person's open transaction; any key into the set
  blocks, error 4712). Each TRUNCATE's guard is answered with the phrase it
  returns, since the set was confirmed.
- **Trash for TRUNCATE (v4)**: `argus_trash_fn.empty_tables` empties the
  whole set with one TRUNCATE (no CASCADE: with CASCADE it first adds every
  table a foreign key reaches, so each is copied and anything missed is
  refused, not lost). It refuses an extension's table (`pg_depend` deptype
  `e`, e.g. PostGIS `spatial_ref_sys`), a table over 1 GB, or over 4 GB in
  all (`AR006`). Tables emptied together share `items.grp` (the first item's
  id); `restore_group(grp)` puts them back parents first. `list()` has `grp`
  last, and the console reads `SELECT *` so an older trash still lists.
- **Trash v5 (2026-11)**: `empty_tables(names, regs, cascade, keep, room)`.
  Size refusals (table > 1 GB, set > 4 GB, copy x1.5 > `room`) are `AR009`
  (`tunnel.GuardNoRoom`), extension tables stay `AR006`. `room` is
  `tunnel.DiskRoom(free, size)` of the data directory (helper op
  `database-size`, statfs), NULL when Postgres is not local. The phrase plus
  `tunnel.NoCopy` (" without a copy") sets keep=false: plain TRUNCATE, no
  item. The relay refuses it (`AR010`, `GuardNoCopy`) where
  `WritesNeedApproval()`. Console: the review offers "Continue without a
  copy" (needs a backup from the last hour, `BackupFirst required`); an
  AR009 at run time opens `NoRoomDialog` (continue or stop).
  `discard(id)` / `discard_all()` throw items away early (Delete now /
  Empty Trash, typed `delete` / `empty trash`), only for someone who could
  have removed the thing (`may_discard`).
- **Disk reserve**: `tunnel.DiskReserve` = max(2 GiB, 10 % of the disk).
  Backups check it before starting and every 64 MiB while writing
  (agent `countWriter`, control-plane upload spool `spoolRoom`).
- Known gaps, by design (it says nothing when unsure): a DELETE inside a
  WITH, `WHERE true`, DROP of other object kinds, ALTER TABLE … DROP COLUMN.

Op `check` (`internal/agent/postgres_check.go`) runs an INSERT/UPDATE/DELETE/
MERGE as the person's role inside BEGIN…ROLLBACK (or a savepoint inside their
own transaction; refused in a failed one), and answers the tag's count plus
every table touched (cascades, triggers) from `pg_stat_xact_user_tables`
before/after. Recorded as a `check` line and a `done` line tagged
`ROLLED BACK …`. Sequences still advance; the console says so.

The console mirrors the classifier in `web/src/lib/sqlClass.ts`; both test
against `internal/tunnel/testdata/sqlclass.json`. `WriteCheck.tsx` is the
dialog: the count before UPDATE/DELETE/MERGE/INSERT…SELECT, and the guard's
reason, size and `pg_depend` dependents before a DROP/TRUNCATE. An agent
without `check` answers "unknown operation"; the console then runs as before
and the agent's guard (if any) still applies.

- The Owner level role is granted `CREATE ON DATABASE` (pgEnsureLevels), so an
  Owner session can create schemas owned by the level. See database-create.md.

## Roles and privileges (2026-11)

Roles & access at DBA is `RolesManager` (`web/src/components/DatabaseRoles.tsx`):
every role on the server, what one can do in this database, and pgAdmin's
role and grant forms. Below DBA, `RolesPanel` is only the labelled gate.

- **Admin ops, not typed statements** (`internal/tunnel/pgroles.go`, kinds
  `role.*`, `grant`, `revoke`, `grant.objects`). Found the hard way: a GRANT
  typed into the editor runs as the DBA level role, and on a table it does
  not own (the owner sweep skips superuser- and createrole-owned objects)
  Postgres answers success with only a WARNING "no privileges were granted".
  Through the helper the grant is made as if by the owner.
- **Builder in tunnel, pure**, so the control plane (approval text) and the
  agent (recording, run) compute the same statement. `PGRoleSQL(op, db,
  verifier)`; `PGRoleText` is the redacted text.
- **Password**: the agent turns it into a SCRAM verifier (`rolePassword`)
  before recording or calling the helper; the helper only accepts the
  verifier. Text, recording and approval say `PASSWORD [redacted]`.
- **One transaction** per change (BEGIN … COMMIT in `pgRoleOp`), so a grant
  plus schema USAGE plus default privileges all hold or none does.
- **Refused by the helper**: any `argus-managed` role as target or grantee
  (a level role may still be given to an application role through
  membership), the helper's own account losing SUPERUSER/LOGIN or being
  renamed/dropped. Refused by the builder: `pg_*` names, comments starting
  `argus-managed`, unknown privileges, function signatures outside a strict
  charset.
- **Approval**: `pgRoleGate` in statements.go, the network gate's shape. Where
  writes need approval, a change waits for approval of its own text; making a
  role SUPERUSER waits on every database (`PGRoleAlwaysApproval`, and
  `makesSuperuser` lets it be asked on staging). Audit is the relay's
  `db.admin` row per recorded admin line; the record carries the approval id.
- **Default privileges need FOR ROLE**: they belong to whoever creates the
  objects, so the form fills `forRoles` from `grant.objects`' owners of the
  schema and what is in it; the helper's own default (postgres) would cover
  nothing the application makes.
- Tests: `TestPostgresRolesAndGrants` (agent, real Postgres, reproduces the
  warning-only GRANT first), `TestPostgresRoleChangeWaits` (control),
  `databaseRoles.test.tsx`.

## Pooling: argus-dbproxy (2026-11)

DBA > Pooling (Postgres) runs connection pools on the database's own server:
`github.com/gsoultan/nextar/pkg/pgproxy` inside `argus-agent dbproxy <config>`,
one systemd unit per pool (`argus-dbproxy-<port>.service`). Linux + systemd +
agent as root only (`pgpooling_other.go` says so elsewhere; pgproxy has no
Windows poller, so the runtime is `//go:build linux`).

- One pool = one database + one role + one port. The proxy logs in upstream
  as that same role over 127.0.0.1 (a dynamic user cannot pass peer auth),
  so Postgres permissions and audit see the application, never a shared
  pooler account. pgproxy has a single upstream role by design.
- Admin ops `pooling.list` (read), `pooling.setup`, `pooling.edit`, `pooling.remove`
  (tunnel/pgpool.go). `PGAdminOp.Pool.Password` is redacted by `Redacted()`
  and never in `PGPoolText`, the recorded text. Recorded before running.
- Files: /etc/argus/dbproxy/<port>.json (0644, no secret), .upstream and
  .userlist (0600 root), handed to the unit as `LoadCredential`; the unit is
  DynamicUser, ProtectSystem=strict. Stats: one JSON line from
  /run/argus-dbproxy-<port>/stats.sock (0666 inside the unit's 0700
  RuntimeDirectory: the agent is root without CAP_DAC_OVERRIDE, so a 0600
  socket owned by the DynamicUser refuses it).
- The DynamicUser reads its config in /etc/argus/dbproxy, so /etc/argus must
  be passable by others: postinstall installs it 0751 and the dbproxy-file
  helper's mkdir of /etc/argus/dbproxy adds o+x. At 0750 the proxy exits on
  start and the agent only sees "stats.sock: no such file or directory".
- Replace's own lookup (pg-admin pool-lookup) also enrolls in
  argus_pool_apps the roles PgBouncer let in: its auth_file's names, and
  with auth_query/trust every non-superuser login role (`bouncerApps`).
  Without that the lookup answers for nobody and every app is refused after
  the cutover. Superusers are never answered for.
- Postgres at max_connections: only superuser slots are free while
  PgBouncer runs. pool-lookup (as postgres) also returns the databases, so
  "*" is expanded without the lookup role connecting; rehearse does not
  prove the own lookup; the cutover proves it after PgBouncer stops
  (`proveMovedLookup`, `lookupSettle`), else PgBouncer goes back.
- Debian's pgbouncer.service has KillSignal=SIGINT: `systemctl stop` waits on
  open transactions. stopBouncer sends SIGINT, after `bouncerGrace` SIGTERM
  (immediate before 1.23; from 1.23 a second signal in a shutdown is), then
  SIGKILL, and restarts PgBouncer on any failure. PgBouncer >= 1.23 closes
  its port and notifies STOPPING (ActiveState deactivating) at SIGINT, so
  "stopped" means ActiveState inactive/failed, never just "not active".
  `BASE=ubuntu:25.10 scripts/e2e-pgbouncer-replace.sh` tests 1.24.
- systemctl runs with SYSTEMCTL_SKIP_SYSV=1: Debian's pgbouncer has a SysV
  script, and disable would run update-rc.d (read only in the sandbox).
- `scripts/e2e-pgbouncer-replace.sh`: the whole Replace under real systemd
  in a privileged container, test run inside the agent's sandbox.
- A proxy that does not start: `awaitHub` puts the unit's own journal lines
  (`dbproxyHost.Journal`, journalctl --output cat, deduped) in the error.
- The agent's own unit has /etc read only (ProtectSystem=strict), so every
  write, removal and mkdir of those files (pools and database proxies) goes
  through `dbproxyHost.Files`: on a server `argus-agent dbproxy-file` as root
  via systemd-run, which refuses any path but /etc/argus/dbproxy/<file> and
  /etc/systemd/system/argus-dbproxy-<port>.service. Never write them with
  os.* from the agent: that is the "mkdir /etc/argus: read-only file system"
  bug. Tests leave Files nil and write under Root.
- Setup proves the password (pgSignIn) before writing anything, signs in
  through the new port after starting, and removes everything on any
  failure. Remove of a missing pool succeeds. It never opens the firewall;
  the panel points at Network.
- Edit (`host.edit`): a zero field keeps what the pool has. MaxConns alone
  on a pool whose stats say `reloadable` = `systemctl reload` (unit has
  ExecReload=kill -HUP; runDBProxy re-reads the json and calls
  proxy.Reload, MaxConnsLimit = PoolMaxConnsLimit). Anything else = restart
  (MaxClients is the listener's, credentials are snapshotted at start). Never
  SIGHUP a pool without `reloadable`: an old binary dies of it, and
  Restart=on-failure treats SIGHUP as clean. Success = stats show the new
  MaxConns after more `reloads`; failure = files put back + restart.
- Session pinning: `PGPinning` (tunnel/pgpinning.go) on `PGPoolSpec.Pinning`
  (nil = default for setup, keep for edit) and `dbproxyConfig.Pinning`
  (absent = on). Compare configs with `same()`, never `==` (pointer).
  A pinning-only edit is a reload like MaxConns. The cap is validated against
  the pool's own MaxConns in `host.edit` (must stay < MaxConns), so shrinking
  a pool under its cap is refused. Stats line adds `pinningKnown`, `pinned`,
  `maxPinned`, `pinsRefused`, `pinnedClients` (≤100, oldest first) from
  `Proxy.RouteStats`/`Proxy.Pinned`; a pool from an older agent lacks
  `pinningKnown` and the panel shows "not yet".
- `pooling.list` carries `sizing` (cores, max_connections, reserved, in use,
  on this database); the panel's `suggestPool` turns it into suggestions.
- `TestDBProxyPoolsARealPostgres` (needs ARGUS_TEST_PG_SUPER_DSN) runs the
  real loop: 5 clients on <= 2 backends, each as its own role.
- Unavailable is a code as well as words: `PGPooling.Reason` is one of
  `tunnel.Pooling*` (not_linux, no_systemd, not_root, no_program, elsewhere),
  and the panel names the fix from the code (`POOLING_FIX`), with a link to
  the server only where something there can change it. An older agent sends
  `why` alone. A database reached through PgBouncer (`poolerPort`) keeps
  that port out of the setup form, and the PgBouncer row under Applications
  links to the database's Pooling panel.

## Database proxy: argus-dbproxy hub (2026-12)

A server's **Database proxy** tab (admins, Linux, control plane only) runs
argus-dbproxy in front of Postgres databases on *other* servers ("hub"),
beside the per-database Pooling above, which stays on the database's own
server.

- Wire: tunnel service `dbproxy` (tunnel/dbproxy.go). `DBProxyOp` is in the
  grant and carries no secret; ops list/create/delete/route.add/route.edit/
  route.remove. The password follows as `FrameDBProxyPassword`, read once;
  the answer is one `FrameDBProxyResult`. Control: GET/POST
  /api/v1/assets/{id}/dbproxy (`dbAdmin`), Activity `dbproxy.*` (+`.failed`).
- An edit sends only what changes; `Role` cannot change on an edit, and
  `Replicas` replaces only with `ReplicasSet`.
- Files: /etc/argus/dbproxy/<port>.json kind "hub", `<port>.secrets` (0600,
  passwords by route name), `<port>-<name>.ca.pem`, `<port>.tls.crt/.key`.
  Unit `argus-dbproxy-<port>.service` with LoadCredential secrets + tlskey.
  The unit is enabled with the first route and disabled with the last
  (pgproxy needs one route).
- Live changes: the agent writes the json, then sends the secrets over the
  root-only `control.sock` in the runtime dir (one JSON line each way); the
  proxy re-reads and calls `pgproxy.Reload`. No client is dropped.
- Routes (dbproxy_hub_run_linux.go `hubRoutes`): the name is
  `pgproxy.TargetPrimary` over Host + Replicas; with replicas the read name
  is `TargetStandby` (round-robin over standbys, primary fallback).
  MaxConnLifetime 30m and idle 10m recover after a failover.
- nextar pgproxy (Route.Hosts/Target, PR 14) learns each server's role from
  `in_hot_standby`, or `pg_is_in_recovery()` before PG 14; a host that failed
  a dial is tried last for 3 s; a cancel goes to the backend's own server.
- One verifier per role in the userlist, so one password per role per proxy;
  a new password reaches every route of that role.
- Tests: `TestHubRunsAPrimaryAndItsReplica` (needs ARGUS_TEST_PG_SUPER_DSN and
  ARGUS_TEST_PG_REPLICA_ADDR), `TestDatabaseProxyThroughTheAgent` (control),
  `dbProxyTab.test.tsx`.
- Server pool (2026-12): a hub on the database server itself. A route with
  `AnyUser` (loopback hosts only, no Role, no password) is a pgproxy
  `ClientLogin` route with no user in its upstream; it needs the hub's
  `Lookup` (ops lookup.set/lookup.clear; role must be in argus_pgbouncer;
  password in `<port>.secrets` "lookup"), which becomes AuthLookup over
  127.0.0.1 with `tunnel.PoolerAuthQuery`. An all-any-user hub runs with no
  userlist (pgproxy refuses an empty one). `Socket` (create only) is
  ListenUnix in /run/postgresql; the unit gets ReadWritePaths, the dir's
  group as SupplementaryGroups, and UMask=0000. Route changes must carry
  `hubSecrets.Lookup` forward. Test: `TestHubAnyUserSignsInAsTheApplication`
  (ARGUS_TEST_PG_SUPER_DSN).
- A per-database pool is a pgproxy Route for its own database name, not
  `Upstream` (which was AnyDatabase: any name reached this database).
- Replacing PgBouncer (dbproxy_pgbouncer_linux.go): ops pgbouncer.rehearse
  (hub on 16432 via hubCreate + hubLookup + hubRoute, any-user routes for
  local named targets; session mode = Always [{ApplicationName:"*"}] with
  MaxPinned = pool_size and MaxConns + 1), pgbouncer.cutover (systemctl kill
  --signal=SIGINT, wait for the port, stop; `hubMove` copies files to the
  new port and removes the rehearsal; failure starts PgBouncer again),
  pgbouncer.rollback, pgbouncer.retire (disable only). `Bouncer` must be a
  config pgLocator found; the unit comes from /proc/<pid>/cgroup. Every
  answer carries `PgBouncers` (tunnel.PgBouncerFound). The post-cutover watch
  is an in-agent goroutine (`bouncerWatches`), 15 min, 3 missed stats reads.
  Console: web/src/components/server/ReplacePgBouncer.tsx.
  Live steps: hubDo starts a `bouncerProgress` (dbproxy_progress_linux.go,
  keyed by the bouncer config, kept 10 min after the end) for rehearse,
  cutover and replace, carried in ctx (`progressFrom(ctx).step/skip/detail`,
  nil-safe); the list's PgBouncerFound.Progress returns it, and the list does
  not take hubMu, so the console (ReplaceProgress.tsx) polls it every 1.5 s
  during a run. A new step id needs a `bouncerSteps` entry and text.
  pgbouncer.replace = rehearse + cutover in one op (a rehearsal already on
  16432 is reused; one it started is deleted if the cutover fails). With no
  Lookup, rehearse/replace call `dbproxyHost.OwnLookup` (ownLookup: the
  pg-admin helper's `pool-lookup` op via helperAdmin, i.e. systemd-run as
  postgres; never runuser, which the agent's sandbox refuses with "cannot
  set user id". ownLookupStatements: argus_people,
  PoolerApps/AuthSetupSQL, role argus_pool_lookup LOGIN with a SCRAM
  verifier of a fresh password, GRANT argus_pgbouncer); NeedsPassword only
  when Lookup is set. The console asks for no role or password.
  A local `*` target is Carry `each-database`: rehearse lists pg_database as
  the lookup role (`dbproxyHost.Databases`) and adds a route per name
  (pgproxy's AnyDatabase goes to one fixed database, so it cannot stand in
  for PgBouncer's `*`). pgbouncer.service is sandboxed (own mount
  namespace), so its ini via /proc/<pid>/root is matched to the host path
  by os.SameFile (`sameOnHost`) or PgBouncer is listed twice. A refused
  port is `portBusyError`, naming the listener (`dbproxyHost.Holder`) and
  filling `DBProxyResult.PortHolder`.
- pool.adopt (From = a per-database pool's port): a route for its database
  on 127.0.0.1 with its role and the password read from `<from>.upstream`
  (or AnyUser); the old pool is left running. settings (MaxClients) rewrites
  json + unit and restarts (pgproxy cannot Reload a listener change), putting
  the old limit back on failure. Console: ServerPoolForDatabase.tsx in
  Database > Pooling (hides "Set up a pool" once the server has a pool) and
  `Limits` in DBProxyTab.

## Pooler metrics (2026-12)

- Both kinds of argus-dbproxy report their own usage and traffic on the stats
  line: `transactions`/`queries` (nextar `Proxy.Traffic`, counted at each
  ReadyForQuery relayed, 'I' = a transaction) and `process`
  (`dbproxy_self_linux.go`: rusage CPU seconds, /proc/self statm/status/fd,
  RLIMIT_NOFILE; read in-process because the dynamic user's fds are behind
  ptrace). The hub also gives each route's totals in `DBProxyPoolStat`.
- `agent.PoolerSampler` (pooler.go) reads every service with the heartbeat's
  usage sample (main.go sets `Usage.Poolers`, not UsageSampler, so the live
  stream does not dial sockets) and makes rates from two readings of the same
  run (`startedAt`); a restart or a pool from an older binary (no `process`)
  gives no rate, never a negative or a zero.
- Control: `HostUsage.Poolers` (bounded, one per port, ≤32), folded into
  `pooler_history` (migration 134, PK hostname+port+bucket) in the heartbeat
  transaction, pruned with usage history, 30 days, no hourly roll-up.
  `GET /api/v1/assets/{id}/poolers/{port}?range=6h|24h|7d|30d` (fleet roles)
  answers points plus `latest` from agents.usage.
- Console: `components/PoolerMetrics.tsx` (reuses MetricsTab's Chart/Tile),
  lazy in the Pooling panel (`PoolCharts`, a port picker), direct in each
  ProxyCard. 403 says which roles see it. e2e `pooler-metrics.spec.ts`.

## Tuning (2026-11)

DBA › Tuning (Postgres, DBA) recommends memory, WAL, planner and parallel
settings from the size the asset's agent reports (`live.system`), editable
because Postgres may run elsewhere, plus a disk (SSD/spinning) and workload
choice. `web/src/lib/pgTuning.ts` is pure and tested: `TUNING_SQL` reads
pg_settings (with `sourcefile`), `recommend` gives only what is more than a
fifth off (no churn), `applySql` is ALTER SYSTEM + `pg_reload_conf()` and
names the settings that wait for a restart, `undoSql` restores what was
read: RESET when the value came from postgresql.conf or the default, the old
value again when it came from postgresql.auto.conf or the file is hidden.
Values go back bare, in pg_settings' own unit, which ALTER SYSTEM accepts.
Nothing runs from the panel: both open in an editor tab (guard, approval,
recording). It says which settings this role may not change (superuser, or
`has_parameter_privilege(..., 'ALTER SYSTEM')` on 15+).

## Performance analysis (2026-11)

Manage › Performance (Postgres only; `postgresOnly` in `MANAGE`) says why a
database is heavy and what to change. `web/src/lib/pgPerformance.ts` is pure
and tested: `PG_PERF_SQL` (catalog reads: pg_stat_database, pg_stat_activity
grouped, pg_settings, pg_stat_statements with the pre-13 column names,
pg_stat_user_tables/indexes, unindexed foreign keys, slots, checkpoints with
pg_stat_checkpointer from 17), `parse`, then `analyzePostgres` → findings
(severity, area, why, evidence, fix, optional SQL). `DatabasePerformance.tsx`
gathers with `collect()` (recorded SELECTs as the person's role, so Postgres
hides other roles' query text below DBA) and never runs a fix: "Open in
editor" puts it in a tab, where the guard, checks and approvals apply.

- Rules stay quiet on small numbers and the report states how long the
  counters cover (stats_reset or uptime). One-off statements (calls < 5) are
  never "the heavy query". A duplicate index is reported once, not also as
  unused; an index behind a constraint is never offered for dropping.
- The index suggestion is a guess from the statement text
  (`statementsOn` + `filterColumns`) and says to confirm with Explain.
  Explain of a pg_stat_statements query uses `EXPLAIN (GENERIC_PLAN)` on 16+.

## Indexes page (every engine)

Look after › Indexes shows every index table by table, on Postgres, MySQL,
SQL Server and MongoDB alike. `web/src/lib/indexes/model.ts` holds the shared
model (`IxTable`, `Ix`, `IxNote`) and the rules worded once for every engine
(`commonNotes`: same key, covered by a longer key, never read over 7+ days of
counting); one adapter per engine beside it knows its catalog reads and its
statements. `components/indexes/IndexesPage.tsx` is the one UI; Performance
findings, the Diagram and SQL Server's page open it at a table through
`onShowIndexes`. Reads are recorded statements as the person's role (plus
mysql.perf / ms.indexes / Mongo perf at DBA). A fix only ever opens in a query
tab or on the command line, never runs from the page. An index behind a key or
constraint, or one disabled, invalid or TTL, is never offered for dropping.
- On Postgres at DBA, New index and Drop can instead go to Argus as the table's
  owner (maintenance kinds `pg.create_index`/`pg.drop_index`, approved, run as
  `postgres`): for tables an application role owns, which the DBA level role
  cannot index. See db-maintenance.md.
- **PgBouncer** is admin op `pooler.stats` (`tunnel/pgperf.go`, read-only,
  not recorded, DBA only). The agent (`pgbouncer_stats.go`) picks the
  PgBouncer the entry's PoolPort (or Port) names, sends its tuning settings
  (only `tunnel.PoolerSettingKeys`, never auth_file/auth_query/passwords),
  and runs `argus-agent pgbouncer-stats` as the account PgBouncer runs as
  (from /proc/<pid>/status), which opens the admin console as user
  `pgbouncer` over the unix socket with no password -- PgBouncer allows
  that to a process of its own uid -- and runs SHOW VERSION, CONFIG, POOLS,
  STATS, DATABASES only. No socket, a container, root, or a refusal: the
  answer says why in `liveError` and keeps the pgbouncer.ini settings.
  `TestReadPoolerConsole` runs a real PgBouncer when it is on PATH.

## Partitions page (every engine, 2026-12)

`web/src/lib/partitions/`: `model.ts` (shared `PtTable`, ranges, `plainError`),
one adapter per engine (`postgres`, `mysql`, `mssql`, `clickhouse`, `mongo`)
with its catalog reads, facts and plans, `dialect.ts` the plan interface,
`advice.ts` + `stats.ts` the usage-based suggestions, `safety.ts` wrapping
every plan. `components/partitions/PartitionsPage.tsx` is the one SQL UI;
MongoDB has `MongoPartitions.tsx`, Redis a static explainer.
- Changes run through `runSteps` with `undo`; nothing is run without showing
  its statements. Destructive ones are guarded by the typed name.
- Splitting a table: Postgres one transaction with `SET LOCAL lock_timeout`,
  old indexes renamed `_unpartitioned` first so new names carry no `1`
  suffix; MySQL/SQL Server bound the lock wait (`lock_wait_timeout`,
  `SET LOCK_TIMEOUT`) and reset it, also in undo. Keys lacking the partition
  column are widened only when the person asks (`extendKeys`).
- ClickHouse copies into `t__partitioned`, `EXCHANGE TABLES` on Atomic
  databases; a leftover copy is refused by name, never auto-dropped.
- SQL Server truncate is refused when a nonclustered index is unaligned;
  partition function names skip ones taken.
- Suggestions: min/max read only for a column that leads an index (cheap on
  every engine, ClickHouse uses the minmax projection), at most 20 tables;
  `spanSpec` starts ranges at the oldest row, coarser unit past 500 ranges.
- Verified on real pg 17, mysql 8.4, mariadb 11.4, mssql 2022, clickhouse
  25.3, mongo 8.0, including kill -9 mid-split (nothing lost), statement
  timeout and a held lock.
