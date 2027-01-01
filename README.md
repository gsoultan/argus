# Argus

Privileged access management that knows who reached which server, as whom, and
what they did there, and can prove it later. Every session opens from the Argus
console and runs through an agent on the server, which records it there and
streams the record back as it happens. The audit trail is a hash chain, so
tampering shows.

```
browser ──HTTPS / WSS──▶ argus-control ──agent tunnel──▶ argus-agent ──▶ local login (shell, files)
          sign-in, MFA,     checks access, signs           checks the grant, opens the
          the console       a one-minute grant, relays     session, records it on the server
```

You install two things:

| Component | Package | Runs on |
|---|---|---|
| Control plane and console | `argus-control` | one server (two behind a load balancer if you need it) |
| Agent | `argus-agent` | every server people log in to |
| Verifier (optional) | `argus-verify` | anywhere recordings are checked, including an auditor's laptop |

The agent holds one outbound connection to the control plane (QUIC, or HTTPS
when UDP is blocked). Nothing needs to reach the servers, and nothing on them
listens beyond a local Unix socket.

**[docs/install.md](docs/install.md) is the production install, step by step.**
**Locked out of a server? [docs/lockout.md](docs/lockout.md) is the admin runbook.
Locked out of the console? [docs/admin-recovery.md](docs/admin-recovery.md).**
This page is the overview and the reference behind it.

## Contents

- [How people get in](#how-people-get-in)
- [Installing](#installing)
- [Reaching the console through a Cloudflare Tunnel](#reaching-the-console-through-a-cloudflare-tunnel)
- [Servers, assignments and roles](#servers-assignments-and-roles)
- [Verifying a recording: `argus-verify`](#verifying-a-recording-argus-verify)
- [Security posture](#security-posture)
- [Measured capacity](#measured-capacity)
- [Not done yet](#not-done-yet)
- [Running locally](#running-locally)
- [License](#license)

## How people get in

**Every connection goes through the console.** Sign in and open **Servers**.
Each server you may use is a card with a **Connect** button and the accounts you
can log in as there, plus any temporary access you have been granted. Pick an
account and choose what to open:

- **Open terminal**: a shell on the server, started by its agent as that
  account (a normal login, in its own systemd unit with a PAM session) and
  recorded on the server before you see any of it.
- **Transfer files**: the console's scp. Browse folders, upload and download.
  The agent reads and writes as the account you picked, so it can touch exactly
  what that account can, and every transfer goes in the audit log with the
  person, server, account, path, size and SHA-256.
- **Open desktop**: Remote Desktop to a Windows server, in the browser. The
  agent runs on the server as a service and connects to its own Remote Desktop;
  you type the account's Windows password when the desktop opens, it is used
  once in memory to sign in, and the session is recorded on the server.

The same checks run whichever you open. You must be assigned the server and the
account; an elevated account (`root`, `Administrator`) also needs an approved
access request; and the grant that opens the session is single-use, signed for
that person, server and account, and expires in about a minute. The control
plane checks it before relaying, and the agent checks the signature again
before opening anything, so a compromised relay cannot open sessions by itself.

### Databases

A Postgres database on a server is opened the same way: **Databases** lists
the ones you have been given, **Open** puts a query workspace in the browser
(object tree on the left, SQL in the middle, results below; on a phone the
tree folds into a drawer), and every statement is recorded on the server
before it runs. Nothing extra is installed: the server's agent connects over
Postgres's own local socket.

- **ClickHouse 22 or later** opens in the same workspace, over its native
  protocol on loopback (port 9000). Each person gets a user
  `argus-<login>-<level>` with grants on that one database only (never on
  `*.*`, so `url`, `file`, `s3` and `remote` are refused at every level),
  shut between sessions and opened with a one-time password. The agent signs
  in as the user in `/etc/argus/clickhouse.conf` (`user =`, `password =`,
  mode 0600), or as `default` with no password on a fresh install. Read runs
  with `readonly = 2`. Writes with a row limit are refused rather than
  approved, since ClickHouse cannot roll them back. Its *Performance* panel
  (DBA) reads the query log, parts, merges, mutations, replicas, memory and
  disks as the admin and says what to change: too many parts, tiny inserts,
  failing mutations, full scans the sorting key does not help.
- **Postgres 13 or later**, any way it is installed: the agent speaks only
  catalogue SQL and `GRANT`s that have been in Postgres for years, and the
  test suite runs each release against a real server and a real PgBouncer.
  An older server still opens; the agent logs that it is older than anything
  Argus is tested against.
- **Access is a word, not a grant list.** An admin gives a team or a person
  *Read*, *Write*, *Owner* or *DBA* on a database, from the database's page or
  the server's. Argus turns the level into Postgres group roles
  (`argus_read_<db>` … `argus_dba_<db>`) and gives each person a role of their
  own, so a statement the level does not allow is refused by Postgres itself,
  not by a parser in front of it. *DBA* is never a superuser.
- **No standing password anywhere.** The person's role is `NOLOGIN` until a
  session opens; the agent then sets a one-time SCRAM password that expires
  with the session and locks the role again when it ends. The agent itself
  signs in as the `postgres` account over the socket (peer authentication),
  as a short-lived helper, never from the daemon's own process. Argus stores
  no database password, in any table or file. The one exception is a pool
  (below), which you set up with an application role's password: that stays
  on the database's own server, in a root-only file only the pool's service
  reads, and is never sent to the control plane or recorded.
- **Production is careful by default.** *Write* and above on a database
  labelled production asks for approval each time unless an admin turns that
  off for a row; approvals land on the same page as server requests. Every
  statement runs with a statement timeout, an idle-in-transaction timeout, a
  lock timeout, a row ceiling and a rate limit, all set per database under
  **Safety**.
- **A session is a session.** It shows under Activity with the others, can be
  ended by an admin while it runs, and replays as the list of statements with
  what Postgres answered. The recording (`.argussql`) is JSON lines, each
  hashing the one before; `argus-verify` checks it like a terminal recording
  and names the first altered line. Results are never recorded, only each
  one's row count and SHA-256.
- **DBA work is in the workspace, and recorded too.** *Activity & locks*
  shows every connection to the database, who is waiting on whom and the
  statement each one runs, with *Cancel* and *End* for a DBA. *Roles &
  access* shows every role on the server, what it holds here and how many
  connections it has; a DBA can give an application's own role a level, take
  it back, or end its connections. Both panels are ordinary statements run as
  the person's role, so they are in the session recording like anything else,
  and Postgres, not the console, decides what each level may see and do.
  MySQL and MariaDB have both panels at DBA, run by the agent as the server's
  administrator, because the person's account sees only its own threads and
  grants: *Activity & locks* lists the threads here and whoever blocks one,
  with *Stop* (`KILL QUERY`) and *End* (`KILL CONNECTION`); *Roles & access*
  makes accounts and roles, gives roles and grants and revokes on the
  database or its tables, but never changes, locks or drops an account that
  holds another database, and never grants `ON *.*`. Granting the whole
  database, or the right to pass privileges or a role on, waits for approval
  on every database.
  They also have *Integrity*, which runs `CHECK TABLE` (optionally `QUICK`)
  on the tables picked and shows what the server answered for each, with no
  repair offered, and *Events*, which lists the database's scheduled events,
  warns when `event_scheduler` is off, and turns one on or off with `ALTER
  EVENT … ENABLE|DISABLE`. A check and a change each wait for approval where
  changes do; a table or event not in this database is refused.
  MySQL, MariaDB and SQL Server also have the *Diagram* and *Build a
  query*: the builder reads each engine's own catalogue as the person's role
  and writes its SQL (backticks and `LIMIT`, or brackets and `TOP`), with
  filter values sent as parameters. Its results are read only there.
  A script of plain `TRUNCATE`s is looked at and confirmed once there too,
  with one phrase. Nothing goes to Trash on those engines, so the review
  says so and offers a backup first. MySQL runs a set that holds both ends
  of a foreign key with its key checks off for the session, then puts them
  back, and refuses a set that would leave rows pointing at an emptied
  table; SQL Server refuses a table any key points at, and runs the rest in
  one transaction, rolled back if one fails.
- **Maintenance runs from the workspace (Postgres, DBA).** *Maintenance*
  runs `ANALYZE`, `VACUUM (ANALYZE)`, `VACUUM (FREEZE, ANALYZE)` and
  `REINDEX … CONCURRENTLY` on a table, an index or the whole database (never a
  whole-database rebuild), one at a time per database. Argus builds the
  statement from a kind and a target, so nothing typed reaches Postgres; the
  agent runs it as `postgres` with `application_name = argus-maint:<run>`,
  shows its phase and progress from Postgres's progress views, and says what
  it waits for. *Cancel* cancels the statement in Postgres and drops the
  `_ccnew` index a stopped rebuild leaves, keeping invalid indexes that were
  there before. A rebuild refuses to start without room for the copy, and
  nothing runs on a standby. Analyze never waits; vacuum, freeze and rebuild
  wait for an approver where the database's changes do (production, by
  default). Performance's vacuum and analyze findings open it filled in.
  Every run is kept with its statement, sizes before and after, and who asked,
  decided and cancelled, and is in the audit log as `db.maint_*`.
- **What a Postgres database needs (Due).** Every 6 hours, or on *Survey
  now* (DBA, at most every 15 minutes), the agent reads the statistics of the
  500 largest tables and indexes, the 50 oldest by transaction ID age, invalid
  indexes, sequences at half their range or more, and transactions holding
  back cleanup for over 5 minutes (never their query text). The control
  plane turns that into *Due*: tables near freeze age or wraparound, dead
  rows, stale statistics, invalid indexes (including a cancelled rebuild's
  `_ccnew`), bloated btree indexes and tables (estimates from statistics, and
  labelled so), sequences running out, a long transaction blocking vacuum,
  and autovacuum turned off. Each item says what was measured and offers the
  run that fixes it. New kinds: `VACUUM FULL` on one table and `DROP INDEX
  CONCURRENTLY` of an index that is still invalid, which always wait for an
  approver and are confirmed in the form, and per-table autovacuum settings,
  whose run keeps the settings as they were so *Undo* puts them back.
  Wraparound past 1.2 billion (critical past 1.6) and a sequence 80% used
  ring an alert for administrators, closed when a later survey no longer
  finds it. `pg_repack` is not offered yet.
- **Index changes Argus makes as the table's owner (Postgres, DBA).**
  Postgres lets only a table's owner index it, so a DBA whose role does not
  own an application's table could not add or drop an index there. On the
  *Indexes* page a DBA can choose *Run as: Argus, as the table owner* for a
  new index or a drop (and is offered it when Postgres answers "must be
  owner"). It goes as a maintenance run (`pg.create_index`,
  `pg.drop_index`): a new index waits for an approver where the database's
  changes do, a drop always; then the agent runs `CREATE INDEX
  CONCURRENTLY` or `DROP INDEX CONCURRENTLY` as `postgres`, so the DBA's own
  login never needs owner rights and the index belongs to the table's owner.
  The statement is built from structured options (columns, direction,
  `INCLUDE`, method, unique), never typed text: a partial or expression
  index, whose `WHERE` or expression would run as the admin account, is
  still made as the person's own role. A build that fails (duplicates under
  a unique key) or is cancelled leaves an invalid index; the agent drops it,
  and finishes a drop that was stopped after it marked the index invalid. It
  refuses a partitioned table, a taken name (pointing at *Drop invalid
  index* when that name is a failed build's), and an index a constraint
  stands on. The audit log has who asked (`db.maint_requested`), who
  approved (`db.maint_approved`) and how it ended, naming both.
- **Statements Argus runs as their object's owner (Postgres, DBA).** The
  same holds beyond indexes: `ALTER TABLE`, `COMMENT ON`, `GRANT` and the
  rest are the owner's, and `ALTER ROLE … SET` the role's own. When Postgres
  refuses one in a query tab with 42501, a DBA can *Ask Argus to run it as
  the owner*: the dialog shows the statement and whose owner it runs as, as
  the control plane reads it (a check that makes nothing), and the request
  goes as a maintenance run (`pg.as_owner`) that waits for someone else on
  every database. The agent then runs it with `SET ROLE` to that owner (the
  table's, the schema's, or for `ALTER ROLE … SET` the role itself), with a
  lock timeout, over the extended protocol, which takes one statement only.
  It never runs as a superuser: Postgres checks the statement as the
  owner's, so a `DEFAULT` that reads a server file is refused as it would be
  for the owner. The agent refuses an owner that is a superuser, one of
  Postgres's own roles, one that may read or write the server's files or run
  programs, and Argus's own roles. Accepted: `ALTER` of a table, view,
  materialized view, sequence, index, foreign table or schema; `COMMENT ON`;
  `GRANT`/`REVOKE` on one table, sequence or schema; `CREATE TABLE` in a
  named schema, made as that schema's owner; `CREATE`/`DROP INDEX`
  (partial and expression indexes included); `CREATE`/`ALTER`/`DROP POLICY`
  or `TRIGGER`; `REFRESH MATERIALIZED VIEW`; and `ALTER ROLE … SET`/`RESET`.
  The run and the audit log record who it ran as, beside who asked and who
  approved.
- **Changing an object's owner (Postgres, DBA).** `ALTER TABLE … OWNER TO`
  (or a view, sequence, materialized view, foreign table or schema) cannot
  run as the owner: Postgres lets an owner give its object only to a role it
  belongs to. A DBA picks *Change owner…* in the ⋯ menu beside the object or
  schema in the tree, or *Ask Argus to change the owner* under the refusal.
  After approval, Argus runs its own statement, built from the object's and
  the role's names, on its admin account. It first checks that the new owner
  is not a superuser, one of Postgres's or Argus's own roles, or a role with
  file or program access, and that it may create in the schema. It never
  hands over Postgres's own schemas. The audit log says who owned the object
  before and who owns it now.
- **New tables, schemas and indexes (Postgres).** *New table* and *New
  schema* are buttons above the schema tree, and *Indexes, new index…* is in
  a table's ⋯ menu. DBA needs no ownership of the database for any of them:
  it may create in every schema, and index an application's tables. The
  exception is a table owned by a role that can create roles (before
  Postgres 16, also one that can create databases, replicate or bypass row
  security), which no Argus level is made a member of; its indexes go to
  Argus after approval. A new table belongs to the DBA level and runs like
  any statement. Where the schema's owner is an ordinary role, a DBA can have
  Argus make the table as that role instead, after approval.
- **Databases behind a proxy.** A session that goes through PgBouncer or
  argus-dbproxy on the database's server can still use pg_hba, PITR and
  extension setup, because those sign in to Postgres directly. Maintenance
  runs, owner changes and the Due survey never go through a pool. They go to
  Postgres itself, including a Postgres on another server that this server's
  PgBouncer sends the database to, signed in with a password PgBouncer has,
  as sessions are.
- **Maintenance plans and windows (Postgres, DBA).** A plan names the Due
  work it takes on (stale statistics, dead rows, freezing, bloated and
  invalid indexes) and a window: days, a start and a length, on the database
  server's clock (the organization's time zone, else the agent's). Inside the
  window the control plane starts that work by itself, one run at a time,
  only from a survey under 12 hours old and never twice in one window, and
  cancels a run the window closes on. Nothing that locks a table runs from a
  plan. Saving a plan is its approval; where changes need an approver, a new
  plan or a change waits for one (turning a plan off never does), and the
  version in force keeps running until it is decided. Any run can also be
  sent to the database's next window instead of starting now; it waits as
  *scheduled* and runs first in the window, or is *skipped* when no plan is
  left on. A plan run names the plan and version that started it and who
  approved that version.
- **SQL Server maintenance (DBA).** The same *Maintenance* panel, runs and
  plans work on SQL Server: update statistics, reorganize an index, rebuild
  one online (waiting at low priority for its locks) or offline, DBCC
  CHECKDB (or pages only), clearing msdb backup and job history, and cycling
  the error log. Where the edition allows (2017+ Enterprise or Developer) a
  rebuild of one index is resumable: a cancel or the end of a window pauses
  it, SQL Server keeps what it built, and Due offers to resume or abandon it.
  A plan gives a resumable rebuild a time limit 5 minutes short of the
  window's end. Due comes from a survey of fragmentation (indexes of at
  least 1,000 pages), statistics modifications, paused rebuilds, the last
  clean CHECKDB, suspect pages, msdb history and the error log; a CHECKDB
  14 days overdue raises a warning, and suspect pages a critical alert.
  Online rebuilds are refused on Standard and Express, every run is refused
  on a readable secondary, and CHECKDB on a secondary is not offered yet.
- **MySQL and MariaDB maintenance (DBA).** The *Maintenance* panel, runs and
  plans work on MySQL and MariaDB too: ANALYZE TABLE, MySQL 8 histograms
  (MariaDB's PERSISTENT FOR ALL), OPTIMIZE TABLE online on InnoDB, a rebuild
  that copies the table with writes held (for FULLTEXT, MyISAM and Aria
  tables), and CHECK TABLE. ANALYZE and OPTIMIZE can be kept off the binary
  log, so replicas do not run them too. Every run waits at most a few seconds
  for its metadata lock, and a cancel is KILL QUERY. Due comes from a survey
  of the catalog: a table whose free space (DATA_FREE) is a fifth of it and
  at least 256 MB, where each InnoDB table has its own file, and InnoDB
  tables with a fifth of their rows changed since their statistics. Progress
  is a percentage on MariaDB, and on MySQL only where performance_schema's
  stage events are on; Argus does not turn them on. A read-only server (a
  replica) is refused.
- **MongoDB maintenance (DBA).** *Maintenance* opens from the MongoDB
  workspace's rail: validate in the background, clear a collection's plan
  cache, compact, and rebuild an index. On a replica set compact works a
  member at a time: each secondary in turn, waiting for it to catch up
  before the next, while the primary keeps serving; compacting the primary
  is a step of its own that steps it down first, and always waits for an
  approver. A standalone server is compacted in place. An index is rebuilt by
  dropping it and building it again from its own definition (unique indexes
  are refused); once it is dropped a cancel no longer stops it. Every command
  carries the run's tag as its comment, which is how progress (an index
  build's count) and a cancel (killOp) find it. Due comes from the storage
  statistics: collections whose free space is a fifth of them and at least
  256 MB, the TTL monitor turned off or expired documents piling up behind a
  TTL index, and collections Argus has not validated in a month; a validate
  that finds damage is high and points at Backups. Plans validate monthly
  and compact the secondaries; they never step a primary down.
- **ClickHouse maintenance (DBA).** *Maintenance* opens from the ClickHouse
  workspace's rail: merge a partition's parts (OPTIMIZE … PARTITION), merge
  everything into one part per partition (FINAL, which always waits for an
  approver), apply a changed TTL to the parts already written
  (MATERIALIZE TTL, followed in system.mutations to the end), kill a
  mutation that keeps failing, and drop the detached parts ClickHouse set
  aside. KILL QUERY does not stop an OPTIMIZE's merge, so a cancel stops the
  table's merges for a moment, which aborts it, and starts them again; the
  parts stay as they were. A cancelled or failed MATERIALIZE TTL kills its
  mutation, so ClickHouse does not retry it for ever. Due comes from the
  system tables: partitions with too many active parts against
  parts_to_delay_insert and parts_to_throw_insert, failing and day-old
  mutations, detached parts (parts a person detached are listed, never
  offered to drop), and the server's log tables without a TTL. A partition
  past the delay threshold rings an alert, critical at four fifths of the way
  to refusing inserts. Plans merge partitions with too many parts, never with
  FINAL. On a replicated table the statements go to the replica the agent
  reaches, which needs Keeper; a read-only replica is refused.
- **Redis and Valkey maintenance (DBA).** *Maintenance* opens from the
  Redis workspace's rail. Everything on it is the whole server's, whichever
  db number the entry is for: rewrite the append-only file (BGREWRITEAOF,
  followed in INFO persistence to its end; once started it cannot be
  stopped, so a cancel lets it finish), defragment memory (activedefrag on
  until the server finds nothing more to move or the time limit, 30 minutes
  by default, then back off; a cancel turns it off at once), and give the
  allocator's empty pages back (MEMORY PURGE). Defragmenting and purging need
  jemalloc, and defragmenting needs Redis's own build of it: a distribution's
  redis-server often refuses activedefrag, and the run says so. Due comes
  from INFO and MEMORY DOCTOR: memory fragmentation (the run it offers is
  defragmenting where the holes are inside the allocator's pages, MEMORY
  PURGE where they are empty pages), swapping, an append-only file grown to
  twice its rewritten size, a failed rewrite or write, and what MEMORY DOCTOR
  reports. Plans rewrite the file and defragment, within the window.
- **Maintenance across every database.** *Databases › Maintenance* puts
  the maintenance of every database you can open on one page: what each
  one's latest survey says is due, most severe first, with the survey that
  failed or has not run yet named rather than read as nothing due; every
  window of the plans turned on over the coming week, on the day it opens in
  your time zone; and the runs waiting, going or ended in the week before.
  Each database links to its own *Maintenance* panel, where runs are started
  and plans edited. It reads what Argus already stored, so it asks no agent
  anything and works with servers offline. An auditor sees every database;
  anyone else sees the ones assigned to them, not those they could only ask
  for (`GET /api/v1/maintenance`).
- **It lives beside your applications.** Argus adds roles named `argus_…`
  and grants to them; it never alters, revokes from, drops or disconnects a
  role it did not make. An application's users, grants and default privileges
  are exactly as they were (there is a test that takes a snapshot and checks).
- **PgBouncer works.** If applications on the server connect through
  PgBouncer, set its address under the database's **Connection** tab and
  sessions go through it too, in session or transaction pooling: every
  statement carries its own `SET LOCAL` role and limits, so nothing of Argus's
  is left on a pooled connection. The tab shows the one-time setup: a lookup
  function PgBouncer's `auth_query` can use that answers only for roles Argus
  made, so PgBouncer learns nothing about anyone else's password. If PgBouncer
  refuses a session, Argus goes straight to Postgres and says so in the
  workspace header.

- **Tuning** (DBA) recommends memory, write-ahead log, planner and parallel
  settings from the server's size, the disks and the workload, and leaves
  alone anything already within a fifth. *Open in editor* puts `ALTER SYSTEM`
  and a reload in a query tab, so the usual checks, approvals and recording
  apply; *Open undo* gives the statements that put back what was read.
  `ALTER SYSTEM` needs a superuser, which the DBA role is not, so at DBA
  *Apply as postgres* makes the same change through the agent as the
  server's postgres account (and reloads; a restart is still yours to do),
  recorded and, on production, approved first. The Performance panel's
  settings fixes, and a refused `ALTER SYSTEM` in the editor, offer the same.
  `ALTER ROLE` typed in the editor is refused the same way for a role the
  DBA role did not create (since Postgres 16, `CREATEROLE` covers only roles
  held with `ADMIN OPTION`), so the refusal offers *Change as postgres*, the
  change *Roles & access* makes: login, attributes, password (stored only as
  a SCRAM verifier), connection limit, expiry and name. `ALTER ROLE … SET`
  is not offered.
  Only memory, WAL, planner, parallel, autovacuum, statistics and timeout
  settings: never one that runs a program, loads code or names a file.
  MySQL and MariaDB have their own Tuning: the InnoDB buffer pool, redo log
  and I/O settings and the in-memory temporary table limits. On MySQL 8 the
  statements are `SET PERSIST`; MariaDB and MySQL 5.7 have none, so they are
  `SET GLOBAL` plus the lines to put in the server's config file.
  SQL Server's Tuning sets max server memory (leaving the system 1 GB, plus
  1 GB per 4 GB up to 16 GB and 1 GB per 8 GB above), max degree of
  parallelism, cost threshold for parallelism, optimize for ad hoc workloads
  and backup compression, as `sp_configure` and `RECONFIGURE`; the
  statements turn advanced options on only while they run.
- **Network** (DBA) on SQL Server on Linux chooses between the loopback and
  every address with `network.ipaddress` in `/var/opt/mssql/mssql.conf`,
  and lets the firewall choose the machines. It never writes a list of
  addresses: SQL Server refuses to start with one. It stops at a SQL login
  with no password, and at the loopback while Argus reaches the server as
  anything but `127.0.0.1`. On Windows, SQL Server's addresses stay as SQL
  Server Configuration Manager sets them, and the panel changes Windows
  Firewall alone: selected machines or anywhere while it listens on every
  address, the loopback while it listens there.
- **Sign-in rules** (DBA, a Postgres on the agent's own server) is
  `pg_hba.conf`, rule by rule, in the order Postgres reads it: add, change,
  reorder and remove rules, then save, which writes the file and reloads
  Postgres. The whole list is sent with the hash of the file it was read
  from, so a file changed meanwhile is refused, never merged. The agent
  refuses a change that would stop Argus signing in (the helper as `postgres`
  over the socket, or people's sessions with a password); the file is put
  back if Postgres would not load it (`pg_hba_file_rules`), and put back and
  reloaded again if Argus cannot sign in after the reload. The file as it was
  is kept as `pg_hba.conf.argus-previous`. A change waits for approval of the
  rules as the file will hold them where the database's changes wait, always
  on production, and on every database when a rule lets other machines in
  with `trust`. Network's own lines (ending `# argus`) are left to Network.
  Audited as `db.hba_change`.
- **Connections** (DBA, Postgres on the agent's own server) lists every
  connection to the server, by role, application, address, state and how long
  (never what it runs), ends the ones picked, and keeps slots for Argus. A
  full server refuses everyone but superusers with SQLSTATE 53300, people
  opening a database through Argus included, and Argus does not hand out
  superuser for it. On Postgres 16 and later it sets `reserved_connections`
  and grants `pg_use_reserved_connections` to `argus_people`, so Argus's
  people still get in when applications have taken the rest; that works from
  Postgres's next restart, which Argus does only when asked. On every
  version, a DBA session opens on a full server anyway, for Connections only:
  the agent's helper reads and ends connections as the server's postgres
  account, on a superuser slot. Ending connections and keeping slots are
  recorded, and wait for approval where the database's changes do. The change
  capture watch also rings the bell for admins when nine in ten of the slots
  ordinary roles may open are taken. A session refused for want of a slot now
  says so, instead of pointing at `pg_hba.conf`.
- **Pooling** (DBA, Linux servers with systemd) runs connection pools on the
  database's server: argus-dbproxy, the pooler from
  [nextar](https://github.com/gsoultan/nextar)'s `pkg/pgproxy`, as a systemd
  service of the agent's. A pool is one role on one port. Applications connect
  to it as that role with its usual password, and the pool signs in to
  Postgres as the same role, so Postgres's permissions and audit still see the
  application. Hundreds of application connections run on a few real ones.
  Argus checks the password before it installs anything, signs in through the
  new pool before calling it done, and removes it again if that fails.
  Setting up, editing and removing are recorded like any change. The form
  suggests sizes, each with its reason: server connections at 2 per CPU core,
  held to half of the connections Postgres has free, and application
  connections at 3 times the database's connections now. A pool can be edited
  in place. A new server connection count applies live, by a reload, with no
  application disconnected. A new application connection count, replication
  connection count or password restarts the pool. An edit that does not take
  is put back. Session pinning
  is on by default: an application that takes a session advisory lock,
  LISTENs, SETs a setting or creates a temporary table keeps its server
  connection until that state is gone, so Flyway and Liquibase work through
  the pool. A cap (a quarter of the server connections unless set) refuses
  statements past it with SQLSTATE 53300, and "always a session" rules pin
  applications by role or application_name. The panel shows how many are
  pinned, what was refused, and each pinned application with its reason and
  backend PID. Pinning settings apply live. A pool can also pass replication
  connections through, for change data capture such as Hermod's, which no
  transaction pool can carry: each gets a Postgres connection of its own for
  as long as it streams. That is off (0) unless set, because anyone who can
  sign in to the pool can then read the WAL its role may; the role needs the
  REPLICATION attribute. A pool does not open the firewall; the Network panel
  does that.
- **Pooling**, a server's own tab (admins, Linux; called Database proxy
  before), runs argus-dbproxy in front of that server's own Postgres,
  Postgres databases on other servers and their replicas, or both. One proxy listens on one port and holds
  up to 64 databases. Each database has a name applications ask for, which
  always reaches whichever of its servers is the primary now: the proxy asks
  each server whether it is in recovery, so it follows a failover without a
  change in Argus. With replicas, it also has a read name (`<name>_ro` unless
  set) that spreads connections over the replicas and falls back to the
  primary when none answers. There is no SQL parsing: an application chooses
  writes or reads by the name it connects to. Applications sign in as the
  database's role with its usual password; one role has one password on a
  proxy. Argus checks every server from the proxy's server before writing
  anything, signs in through the proxy before calling a change done, and puts
  the files back if that fails. Adding, changing or removing a database is
  applied live, without dropping a connection. The connection to each server
  is encrypted unless set to "not encrypted" for a private network, which
  saves the proxy about half its CPU per query; a CA certificate can be given
  for verify-ca and verify-full. The proxy can offer TLS to applications with
  a certificate the agent makes, and pass replication (CDC) connections to the
  primary. Each query crosses one more hop, about 0.1 to 0.5 ms within one
  zone. For several proxies behind one address, put a TCP load balancer in
  front of them; Argus does not build one. Passwords go to the agent in a
  frame of their own, never in a grant, a log or Activity.
  A proxy may also run on the database server itself, in front of its own
  Postgres, as a server-wide pool in PgBouncer's place: a database there can
  take **any user**, where each application signs in as its own role, checked
  against Postgres through `argus_auth.pgbouncer_lookup` by a lookup role of
  the admin's (a member of `argus_pgbouncer`, as PgBouncer's auth_user is),
  and the proxy signs in to Postgres as that same role. No application
  password is given to Argus or kept by it. The lookup answers only for the
  roles Argus made for people and the application roles it was told of. Such
  a proxy can also listen on Postgres's own socket directory
  (`/run/postgresql/.s.PGSQL.<port>`), where libpq looks for a local server.
  A per-database pool serves its own database's name only; a client asking
  it for another database is refused rather than handed this one.
- **Replacing PgBouncer** (the Pooling tab, when the server runs one) is one
  button, **Replace PgBouncer**, and asks for no role or password. Nothing
  is uninstalled or deleted. The card says what carries over: this server's
  databases, by name, each taking any user; a `*` to this server's Postgres
  becomes every database it has, each by name; a database on another
  server stays with PgBouncer. After a confirmation that lists the steps,
  the agent, as root:
  1. makes its own sign-in check in Postgres through the pg-admin helper,
     which runs as the postgres account outside the agent's sandbox (the
     sandbox cannot change user) and signs in over the local socket:
     Argus's lookup function in the `postgres` database and a
     login role `argus_pool_lookup` in `argus_pgbouncer`, with a new random
     password of which only the SCRAM verifier reaches Postgres. The
     roles PgBouncer let in are added to `argus_pool_apps`, so the lookup
     answers for them: every name in its `auth_file`, and with an
     `auth_query` every login role that is not a superuser. Superusers are
     never looked up, so one that signed in through PgBouncer cannot sign
     in through the pool. The databases a `*` reaches are listed in the same
     step, as postgres: on a server at `max_connections` only a superuser's
     reserved connection is free while PgBouncer holds the rest;
  2. starts the pool on port 16432 beside PgBouncer, with PgBouncer's pool
     sizes, and checks it;
  3. asks PgBouncer to finish its transactions and stop (SIGINT, its safe
     shutdown), and after 30 seconds stops it at once (SIGTERM, then SIGKILL), ending any
     transaction still open;
  4. moves the pool onto PgBouncer's port and socket and checks it there,
     including that it can sign in to Postgres to check applications, once
     PgBouncer's own connections are closed.

  While it runs, the card shows these steps as the agent reports them:
  which are done, the one running with what it waits on and for how long,
  a progress bar and the time taken. The console reads them from the pool
  list every 1.5 seconds; the agent keeps them for ten minutes after the
  run ends, so a failure shows the step that failed and why.

  If any step fails PgBouncer starts again and the pool is removed, and for
  15 minutes after, the agent puts PgBouncer back by itself if the pool
  stops answering (an agent restart ends that watch). **Try it beside
  PgBouncer first** runs only step 2, for a test on 16432; Replace then uses
  that pool. **Keep the pool** disables PgBouncer's service so a reboot does
  not start it; **roll back** stops the pool and starts PgBouncer. The pool
  form opens on the next free port, beside PgBouncer, and points PgBouncer's
  own port to this card; a port that is taken names the process listening
  on it. Only a PgBouncer the agent found itself, run by systemd, is acted on.
- Once a server has a pool of its own, **Database › Pooling** shows where
  the database is pooled and sets up no new per-database pool. A pool it
  still has can be **moved into the server's pool**: the database joins it
  with that pool's role and password, which stay on the server (or as any
  user, when the pool has a lookup role), and the old pool keeps running
  until it is removed, so applications move when their owners are ready.
  A pool's **limits** show its application connections and what its
  databases here may open to the local Postgres; changing the application
  limit restarts the pool.
- **How a pooler performs** is charted under both: the Pooling panel, one
  pool at a time, and each pool on the server's Pooling tab. It shows what the
  pooler carries (transactions and queries a second, the figures PgBouncer
  calls xact_count and query_count, applications connected and waiting,
  server connections open and busy, the average wait for one) beside what it
  uses (its share of the server's processor, resident memory, open
  descriptors against its limit). The pooler counts these itself; the agent
  reads them once a minute with the server's usage, and the control plane
  keeps 5-minute buckets for 30 days. Admins, owners and auditors see them,
  as the server's own Metrics tab. A pool started by an older agent shows its
  connections only until it is restarted on the new one.

- **Backups** (DBA) takes encrypted backups on a schedule or by hand, keeps
  them on the server, in control-plane storage or a backup destination (or
  on the server and off it), and restores any of them into a new database or
  over the old one (approved first). Backup destinations (Settings, admins)
  are any S3-compatible bucket (Amazon S3, Cloudflare R2, MinIO, Synology)
  or an SMB share (Windows, Samba, a Synology or QNAP shared folder, with
  signing required). The database's server sends a backup straight to a
  bucket it can reach, through short-lived links the control plane signs for
  each part, so a server in AWS with a VPC endpoint for S3 keeps the traffic
  there. A share takes one from the servers too, once its destination says
  that servers write to it themselves: the control plane signs the server in,
  so the password stays where it is, but while a copy runs the server can do
  on the share what that account can, so give it an account that reaches only
  the backup folder. When the server cannot reach the bucket or share, the
  backup goes through the control plane instead (the backup's note says why),
  which passes it on as it arrives and keeps nothing on its
  own disk. A destination that goes away in the middle is waited for, up to
  ten minutes, and the file goes on from where it was; it takes its name only
  once its size and hash are those of the file the agent wrote. When the connection between a server and Argus drops, the
  server goes on with the backup, and hands it over from where it was once it
  is connected again, if that is within ten minutes. A scheduled
  backup lost on the way is tried again after 5, 20 and 60 minutes, unless
  its next time comes first, and what a failed one left at the destination is
  removed. Restores, test
  restores and verifies fetch the file from the bucket or share the same way. A download
  from the console goes through the control plane. A destination's
  key or password never reaches a database server; it is sealed at rest and
  never shown again. Saving one writes, reads back and deletes a test file.
  A destination that holds backups cannot be moved or deleted. A schedule's
  File name pattern names the copy that leaves the server, with
  placeholders such as `{db}_{type}_{YYYYMMDD}_{HHmmss}` (`{type}` is full,
  diff, incr, or part for a selective full; times by the control plane's
  clock); a name already used there is never overwritten, the backup's id
  is added instead. Empty keeps Argus's own naming by backup id. Back up now
  starts with the schedule's pattern and can name that one backup by its
  own, from the same placeholders and suggestions. A Postgres
  full can hold only some of the database: whole schemas, tables (with their
  data, indexes, constraints, triggers, partitions and the sequences they
  own) and functions, picked from what the agent lists. A function a picked
  table needs comes along; a foreign key to a table left out is dropped and
  the backup says so. Such a backup restores into a new database only, is
  not test-restored, and a schedule can take one when it runs fulls only.
  A Postgres full can instead exclude tables: each excluded table stays in
  the backup with its columns, indexes, keys and triggers but none of its
  rows (a partitioned table's partitions too), for logs, sessions and
  caches; a foreign key pointing at one is dropped and named. It too
  restores into a new database only and is scheduled with fulls only, but
  it is test-restored like a whole one: the test restores what it holds,
  and leaves the excluded tables out of its counts against the live
  database and the last test.
  Every engine's backups can be proven, three ways. **Verify** (Owner and
  above, a button on each backup) hashes every copy, on the server and in
  the destination, against the SHA-256 recorded when it was taken, then
  reads it to the end with the engine's own reader (`pg_restore --list`;
  each file of a whole-server backup against its `backup_manifest`; the
  dump to mysqldump's last line; `RESTORE VERIFYONLY … WITH CHECKSUM`; each
  file of a ClickHouse backup against its CRC-32; every collection of a
  mongodump archive against its CRC-64). Nothing is restored. A
  **test restore** restores into a throwaway `argus_test_…` database on
  the same server, counts every table against what the backup holds and
  the live database's own estimate, runs the corruption check on the copy
  and the admin's own read-only checks (not on SQL Server), and drops it.
  The **corruption check** runs the engine's checker on the live database
  (`pg_amcheck`, `CHECK TABLE`, `DBCC CHECKDB`, ClickHouse `CHECK TABLE`,
  MongoDB `validate`, in the background on a replica set),
  changing nothing. With a test schedule, each run also verifies every kept
  backup not verified within the interval and, if turned on, checks the
  live database. A failure flags the backup on the list, alerts admins and
  is audited.
  A Postgres backup can also leave its server. **Restore** takes another
  server Argus manages and creates the database there, under any name that is
  free (Owner on both; roles are not copied and grants to them are left
  out). **Download** gives either the encrypted file or, for pgAdmin and
  `pg_restore`, a plain custom-format dump (DBA, audited). A backup kept only
  on its own server works for both too: the agent there sends it, straight
  through, so that agent has to be connected.
  **Upload a dump** (admins) takes a `pg_dump -Fc` file made anywhere, encrypts
  it as it arrives and keeps it until deleted, to restore like any other
  backup. Use a `pg_restore` at least as new as the `pg_dump` that made the
  file: Argus says so before it starts.
  There are
  three types. A *full* saves everything. A *differential* saves what changed
  since the last full. An *incremental* saves what changed since the backup
  before it. Every backup is a moment you can go back to: pick it and Argus
  reads the backups it needs, checks each one's hash, and puts them together.
  Schedules set a rhythm for each type, such as a weekly full with daily
  incrementals. Retention keeps whole chains, so a full is never deleted
  while a kept backup still builds on it, and deleting a backup also deletes
  what builds on it. If a chain is broken, the next run is a full and says
  why. On Postgres, differentials and incrementals need Postgres 17 or later.
  They back up the whole server with `pg_basebackup --incremental`, and Argus
  turns `summarize_wal` on (a reload, audited). A restore rebuilds the server
  with `pg_combinebackup` beside the live one, under the postgres account's
  home, on a private socket, copies the one database out, and removes the
  copy. A full of just one database (`pg_dump`) restores into any version.
  On SQL Server, a differential is `BACKUP DATABASE … WITH DIFFERENTIAL` and
  an incremental is a log backup (`BACKUP LOG`), which needs the FULL
  recovery model: Argus switches a SIMPLE database to FULL only when
  incrementals are asked for, says so first, and audits it. The full they
  build on is an ordinary (not copy-only) full; a full on its own stays
  copy-only, so other backup tools are not affected. Before each run Argus
  checks that the chain is still its own: another tool's full or log backup
  makes the next run a full, and Argus leaves the log alone while another
  tool backs it up. A restore applies the full and then each backup after
  it, in order, and from a log backup it can stop at any moment inside it
  (`RESTORE LOG … STOPAT`), so a database goes back to the second before a
  bad change rather than to the last backup. On MySQL, a backup is a full of one database with
  `mysqldump --single-transaction` (writes keep going), compressed with zstd
  and encrypted; it is verified by reading it back to mysqldump's closing
  line. A MySQL backup restores into a new database or over the existing
  one, loaded with the `mysql` client. MySQL cannot rename a database, so a
  replace first copies the current database to the kept name, checks the
  copy holds the same tables, views, routines, triggers and events, and
  only then empties it; the copy needs as much room again on the server.
  The agent passes the password in a 0600 option file, never on the
  command line. Where the server keeps a binary log in ROW format,
  differentials and incrementals copy it: a full records the binary log
  position it was taken at, and each later backup flushes the log and
  copies the closed files with `mysqlbinlog --read-from-remote-server`. A
  restore loads the full and replays only that database's changes from
  each part, renamed if it goes into a new database, and can stop at any
  second inside the last one (`--stop-datetime`). A purged log file or a
  different server makes the next run a full, which says why. On ClickHouse,
  a backup is a full of one database with ClickHouse's own `BACKUP DATABASE`,
  written into its backups folder (`<data path>/backups`, which a stock
  install allows, or `backup_dir =` / `backup_disk =` in the admin file),
  then compressed, encrypted and deleted there; it is verified by reading it
  back to the zip's end record. It restores into a new database only, with
  `RESTORE DATABASE … AS`. ClickHouse in a container needs `backup_dir` set to
  a folder the agent sees at the same path. On MongoDB, a backup is a full of
  one database with `mongodump --archive` (collections, indexes, views and
  time series; users and roles are not in it), compressed, encrypted, and
  verified by reading every collection back against the archive's CRC-64.
  Writes keep going, and each collection is copied as it stands when its
  turn comes, so a backup is not one moment across collections. It restores
  into a new database only, with `mongorestore --nsFrom … --nsTo` on the
  replica set's primary; a failed restore drops what it made. The agent
  needs MongoDB's Database Tools (the `mongodb-database-tools` package) and
  signs them in through a 0600 config file, never the command line.
- **Partitions** (Postgres, MySQL / MariaDB, SQL Server, ClickHouse) lists
  every partitioned table and its partitions with rows and size, and suggests
  which tables to partition, by which column and by what period, from how each
  is used (size, deletes, which columns queries filter on). The suggested
  ranges start at the oldest row, read cheaply through the column's index.
  It partitions a new or an existing table, and adds, drops, attaches,
  detaches, empties and merges partitions. Every change shows the statements
  first and runs as the person's own role, recorded and, where the database
  needs it, approved; a drop or a detach asks for its name typed. Splitting
  an existing table runs in one transaction that waits at most 5 s for the
  table's lock, so it never holds other queries up, and any failure (a
  timeout, a lost connection, a killed server) leaves the table as it was.
  The old table stays beside it as `<name>_unpartitioned` until the person
  drops it. A copy too big for the database's statement limit is warned about
  first. ClickHouse, which has no transactions, copies into
  `<name>__partitioned` and swaps with `EXCHANGE TABLES`; a copy left by a
  failed try is named, never dropped automatically. MongoDB has no table
  partitions: the page makes time series collections (new, or copied from a
  collection) with a keep time, and writes out the sharding command for a
  cluster admin. Redis and Valkey have none either, and the page says how
  keys are split by period instead.
- **Change capture** (Postgres, SQL Server, MySQL / MariaDB and MongoDB) lists every replication slot on the
  server, who reads it now or last read it (application, address, the Argus
  server there), the WAL each keeps and how fast it grows, and when the disk
  under `pg_wal` is full at that rate. Every 5 minutes the control plane reads
  each Postgres server through its agent and rings the bell, for admins, when
  a slot has had no reader for 30 minutes, keeps more than 10 GB, is lost, or
  the disk is less than 24 hours from full; it closes the alert when the
  reader is back. A reader that is reading back the WAL it missed shows as
  catching up, with how much is left and when it is done, and the advice is
  to leave it running. One that reconnects at three readings in a row without
  confirming anything is starting over each time: the bell rings even if the
  slot is quieted, and the panel offers a longer `wal_sender_timeout` for its
  role, or in its connection string when the role cannot be altered (42501).
  A DBA can quiet a slot for up to 30 days, or drop it, which
  goes through the database's approval like any other change. An admin can
  change the thresholds and turn on the disk guard (off by default): it drops
  the slot keeping the most WAL among those nobody has read for 24 hours, only
  once the disk is less than 2 hours from full, and records and announces it.
  On SQL Server the same panel shows one database's change data capture: its
  capture and cleanup jobs, the programs that read the change tables
  (remembered for 30 days), and the columns each capture instance misses. The
  bell rings when SQL Server Agent or the capture job stops, the cleanup job
  fails, the log fills while it waits for capture, or a reader stays away for
  more than half the retention. While *Fix what loses nothing* is on (the
  default), Argus starts a stopped capture job, a failed cleanup job, and
  Agent on Windows by itself, at most three times an hour per job, then stops
  and rings. Everything else, such as a longer retention or a new capture
  instance, opens in the editor and goes through the database's approval.
  Streaming replicas' slots that Argus made are shown but never alerted on or
  dropped here. The panel also flags tables a publication covers without a
  key, logical slots a failover would strand, and an unlimited
  `max_slot_wal_keep_size`.
  On Postgres, the database's **Replication** page has a *Slots* tab too: every
  slot on the server read live, whether a reader is connected now, who it is,
  and the WAL it keeps; a slot nobody reads now shows the reader Change
  capture last saw on it and when. Readers are named by tool from their
  application name (Debezium, Hermod, Postgres subscriptions, pg_recvlogical,
  Kafka Connect, Airbyte, Fivetran, standbys and more; anything else by its
  own name), here, in Change capture and in its alerts. A DBA creates a logical (`pgoutput` by default) or
  physical slot there, or drops one, through the database's approval; a
  slot of a streaming replica Argus made is left to the replica.
  MySQL and MongoDB keep nothing for a reader: the binary logs expire and
  the oplog wraps, and a reader away longer has lost its place. So Argus
  remembers, for 30 days, every binlog reader (replicas, Debezium, Maxwell:
  the Binlog Dump threads) and every change stream (`$currentOp`, by app
  name, on the member read) it has seen, and shows how long one that went
  away has before its place is gone. The bell rings when a reader is away
  for more than half the binary logs' expiry or the oplog's window, and
  closes when it is back. The panel also checks `log_bin`, `binlog_format`,
  `binlog_row_image`, GTIDs, `log_replica_updates` on a replica and binary
  logs that never expire, and on MongoDB a server that is not a replica set
  and pre- and post-images grown past the size limit; these are shown, not
  rung for. A MySQL fix opens in the editor for approval; a MongoDB one runs
  on the admin database, which the editor does not, so it is offered to
  copy. Argus changes nothing on these engines by itself. Reading MongoDB
  needs `clusterMonitor` on the account in its admin file.
- **Point-in-time** (DBA, Linux servers) restores the Postgres server as it
  was at any moment since its oldest base backup, to the minute. Postgres
  archives its write-ahead log on its own server with a plain `cp`, so
  archiving never depends on the agent. A restore starts a *copy* of the
  whole server on its own port, on 127.0.0.1 only, beside the live server,
  which is never written to. Copy a database out of it with **Backups**, or
  inspect it on the server. Turning archiving on needs one restart of
  Postgres. Argus does not replace an `archive_command` a server already has.
- **Standby & failover** (under Replication; DBA, Postgres on Linux servers)
  adds a node: a copy of the whole server on another server Argus manages,
  made with `pg_basebackup` once a second person approves. You say what the
  node is for. A **standby** takes reads and is never promoted; it can apply
  the primary's changes late (15 minutes to 24 hours,
  `recovery_min_apply_delay`, set with a reload and read back from the
  standby), so a table dropped or rows updated by mistake can still be read on
  it. **Recover data** pauses its replay, shows the moment it holds, and
  resumes it; a delayed or paused standby is kept out of the read endpoint, and
  its lag rings the bell only past its delay. A **failover** node is never
  delayed: it joins the database's cluster once it streams, or makes one with
  the primary when there is none. A node's purpose and delay can be changed
  later; a failover node switched to standby leaves the cluster, except the
  last one.
- **Cluster** (DBA, Linux servers) makes a primary and the failover nodes
  Argus made of it fail over to one another. Each member's agent and
  the control plane vote on whether the primary is reachable, and a replica is
  promoted only with a majority and only once the old primary has stopped:
  either the agent confirms it fenced the server, or the primary's lease ran
  out. The agent keeps the lease: while Argus cannot renew it and no replica
  streams from the server, the agent stops Postgres itself after three checks
  in a row, so a cut-off primary cannot keep taking writes beside the new one.
  A lost control plane alone never stops a primary that has replicas.
  *Make primary* switches over to a caught-up replica with nothing lost;
  *Fail over* without the vote asks a second time and says how much would be
  lost. A former primary rejoins as a replica as it is when it can, and is
  copied afresh otherwise, keeping its old data directory beside the new one.
  Failback to a preferred member can run on its own inside a window
  (`02:00-04:00`). Applications should connect with the multi-host string the
  panel shows, which ends `target_session_attrs=read-write`, so they find the
  primary wherever it is. Automatic failover is off until you turn it on.
  The same panel runs **MySQL and MariaDB** clusters (MySQL 8.0+, MariaDB
  10.5+): servers Argus knows that already replicate from the primary by
  GTID. Making the cluster gives every member a replication account of its
  own, `argus_repl_<member>`, whose password stays on that member's server
  (the primary gets only a verifier), and points each replica at the primary
  with it. Fencing sets `super_read_only` (`read_only` on MariaDB), keeps it
  across a restart with an option file, then stops the service. Promotion
  applies the relay log first. A former primary rejoins by following the new
  one, and is refused, left read only, when it holds transactions the new
  primary never got. Lag is counted in transactions. **SQL Server** clusters
  are availability groups with `CLUSTER_TYPE = NONE` (SQL Server 2017+ on
  Linux), with the group's other replicas Argus knows as members; WSFC and
  Pacemaker groups fail over by themselves and are refused. Argus does not
  make the group. Fencing takes the group offline on the primary, promotion
  is a forced failover once the candidate holds the primary's log, and the
  former primary is made a secondary and resumed, as Microsoft documents for
  such groups. A failover moves every database in the group. A rejoin is
  refused when the former primary committed past what the new primary had
  when it was promoted.
  **Rolling upgrade** installs the server's own package updates the members
  have waiting (Postgres, MySQL or MariaDB, or `mssql-server`), one at a
  time, so the database keeps taking writes: the replicas
  first, a switchover, the old primary as a replica, and back to the
  preferred member. Each install is an ordinary package run on that server,
  under the same approval policy as its Updates tab, and starting one needs
  an organization admin as well as a DBA. A member must stream again before
  the next starts. A new major Postgres version is refused on a server in a
  cluster, since it would stop its replicas following; on the other engines
  a new major version is a new package, which the upgrade never installs.
- **Replication** on a RabbitMQ broker shows where each queue of the vhost
  keeps its copies: the nodes, the quorum leaders and members each one holds,
  and every queue with what it can lose. A quorum queue or stream running
  short of a member, one without a majority, one with fewer copies than the
  cluster could give it, and a classic queue that lives on one node are named
  first. Kafka shows under-replicated partitions and NATS each stream's
  replicas in their own workspaces.

The grant that opens a session is the same single-use, signed, minute-long
grant as a terminal's, bound to the person, the server, the database and the
level; the agent checks it before touching Postgres. If the server's
`pg_hba.conf` only lets local roles in with `peer`, add the line
`argus-agent install` prints (`local all +argus_people scram-sha-256`), or
leave `host ... 127.0.0.1/32 scram-sha-256` in place: the agent tries the
socket and then loopback.

### Direct SSH logins

Sessions are meant to open from the console. What happens when someone runs
`ssh`, `scp` or `sftp` straight to a server is a setting, **Settings → How
people connect → Direct SSH logins**, and each server can override it on its
own page:

| Setting | What happens |
|---|---|
| **Refuse** (the default) | The agent refuses the login before anything runs, tells the person to use the console, and writes `session.direct_refused` to the audit log with the account, source address and command. |
| **Ask for approval** | The person's terminal says the login is waiting. It shows on **Access requests** with the server, account, source address and command, for an approver, admin or owner to approve or deny. Nobody answering in two minutes, a denial, or the control plane being unreachable all refuse it. Each step is in the audit log (`session.direct_requested`, `_approved`, `_denied`, `_expired`). |
| **Allow and record** | The login opens with nobody approving it and is reported as `session.direct_allowed`. |

A server can also give named login accounts a setting of their own, under
**Different for some accounts** on its page: for example `staging` allowed and
recorded, `sys-admin` held for approval, and `root` refused, while every other
account follows the server. An account's setting wins over the server's, which
wins over the deployment's, and changing one is audited as
`asset.direct_ssh_account_changed` (a warning when it lets more logins in).

The same list shows **every account that can log in** directly, from the
agent's scan of passwd, shadow, each account's `authorized_keys` and
`sshd_config` (following its `Include`s): whether it has a password sshd would
accept and how many keys it holds. A password is only ever reported as set,
empty or locked, never its hash. Run `argus-agent scan` on the server for the
same list.

Each direct login also says **how it signed in**: a password, or which key,
named by its comment when the agent finds that key in the account's
`authorized_keys`. That shows on the approval and in the audit log. It needs
`ExposeAuthInfo yes` in `sshd_config`, which the install snippet now adds; on
a server installed before, add it and reload sshd (the server page says when
it is missing).

Whatever the setting, a login that is let in is recorded like any other
session. A direct login only tells Argus the server account and the address it
came from, not which person it was, so its recording is attributed to
`account@server`; an approval records who let it in.

| Path | What happens |
|---|---|
| A server whose agent is not connected | Nothing opens from the console. The Servers page says the agent is offline and when it last checked in. |
| An agent restarted while the control plane is down | It keeps applying the last setting it heard; it remembers it in its state directory. Under **Ask for approval** that means refusing, since there is nobody to ask. |
| An agent older than the setting | It refuses direct logins under **Refuse** and **Ask for approval**, and records them under **Allow and record**. |
| An agent older than per-account settings | It applies the strictest setting any account on the server has to every account, so a named account is never more open than it was set to be. The control plane still decides each approval for the account it is asked about. |

The machine's own console (hypervisor or physical) is not affected, and is the
break-glass path when the control plane is down.

## Installing

Releases publish `.deb`, `.rpm` and `.apk` for amd64 and arm64, built by
GoReleaser in CI and signed with Sigstore.

```sh
# The newest release; its tag (v1.2.3) is where /releases/latest leads.
TAG=$(curl -fsSLI -o /dev/null -w '%{url_effective}' https://github.com/gsoultan/argus/releases/latest)
TAG=${TAG##*/}; VERSION=${TAG#v}
ARCH=amd64               # or arm64
PKG=argus-control        # or argus-agent, argus-verify
FMT=deb                  # deb (Debian/Ubuntu), rpm (RHEL/Rocky/Alma), apk (Alpine)
BASE=https://github.com/gsoultan/argus/releases/download/$TAG

curl -fsSLO "$BASE/${PKG}_${VERSION}_linux_${ARCH}.${FMT}"
curl -fsSLO "$BASE/checksums.txt"
curl -fsSLO "$BASE/checksums.txt.sig"
curl -fsSLO "$BASE/checksums.txt.pem"
```

Check the download ([Verifying a download](#verifying-a-download)), then:

```sh
sudo apt install "./${PKG}_${VERSION}_linux_${ARCH}.deb"      # Debian / Ubuntu
sudo dnf install "./${PKG}_${VERSION}_linux_${ARCH}.rpm"      # RHEL / Rocky / Alma
sudo apk add --allow-untrusted "./${PKG}_${VERSION}_linux_${ARCH}.apk"   # Alpine
```

`apt install ./file.deb` and `dnf install ./file.rpm` resolve dependencies,
where `dpkg -i` and `rpm -i` do not. Install the control plane together with
`argus-verify` in one command, as [docs/install.md](docs/install.md) does, so
both land at the same version.

macOS and Windows get archives rather than packages:
`argus_<version>_darwin_<arch>.tar.gz` (control plane, verifier and the macOS
agent with its launchd job) and `argus_<version>_windows_<arch>.zip` (control
plane, verifier and the Windows agent, which installs itself with
`argus-agent service install`). Nothing else installs a service from them.
The Windows agent also has an installer,
`argus-agent_<version>_windows_<arch>.msi`, which installs the service and can
enroll the server unattended; see
[docs/install.md](docs/install.md#windows-servers). To check recordings
from a workstation, `argus-verify` from the archive is all you need.

### First run: `/setup`

**Nothing starts on install.** You need a PostgreSQL 13+ database and a role
that owns it; then:

```sh
sudo systemctl enable --now argus-control
sudo cat /var/lib/argus-control/setup-token
```

Open `https://<that host>:8080`. With no configuration, the control plane makes
its own CA and certificate, serves only its setup page, and sends every address
to `/setup` (the API answers 503 until setup is done). The page asks for:

1. **The setup token** from the host. It proves you have the host, and works once.
2. **The database**, with **Test connection**. A database that already holds an
   Argus deployment keeps its accounts.
3. **Addresses**: where people open the console, where servers reach the
   control plane if that differs (behind a Cloudflare Tunnel, for one), the
   port, and whether agents may use QUIC.
4. **Certificate**: the control plane's own, or yours.
5. **The first administrator**.

**Finish setup** writes the configuration, its secrets and certificates, runs
migrations and starts properly in the same process. `control.installed` and
`user.created` are the first entries in the audit log. There is no YAML or env
file to edit, and no default account: nothing is seeded, because a product that
ships a default administrator has shipped a backdoor.

### Settings

After setup, everything is on the console's **Settings** page, for owners and
administrators. Pick a section on the left; each fits on one screen:

| Section | Holds |
|---|---|
| SSH channels, Recording, Hosts and trust | the session policy |
| Addresses | console and fleet addresses, listeners, QUIC, CORS origins |
| Sign-in and limits | session and ticket lifetimes, agent silence, rate limits, trusted proxies, log level |
| Database | where PostgreSQL is, with a connection test |
| Certificate | what is served, upload a replacement, download the CA |
| Object storage | the S3-compatible bucket recordings are copied to |
| Alerts | sign-in alerts (who is told when someone signs in), and the email, Telegram and Firebase push channels session alerts go to |
| People | add, disable and enable accounts |

Edits in several sections wait for one **Save and apply**. Secrets are
write-only. The save is checked with the same checks start-up runs, then the
control plane reloads in place within a few seconds; if it cannot start on the
new settings, it puts the previous ones back and says why. Every save is a
`settings.changed` entry in the audit log.

Where things live, for backups and the curious:

| Path | Holds |
|---|---|
| `/var/lib/argus-control/control.yaml` | the configuration, written by setup and Settings |
| `/var/lib/argus-control/secrets/` | database URL, signing secret, reporter token, alert credentials; one owner-only file each |
| `/var/lib/argus-control/tls/` | the control plane's own CA and server certificate, renewed automatically |
| `/var/lib/argus/` | on each server: the agent's state and recordings, root's only |

A control plane installed before setup moved into the console keeps reading
`/etc/argus/control.yaml` until the first save from Settings moves it across.
The commands on the host (`users list|add|disable`, `audit verify`,
`backup run|verify`) find the configuration themselves.

### Enrolling servers

Admins add servers from **Servers > Manage > Add a server**, which hands you
the one command to run on each one:

```sh
sudo apt install ./argus-agent_<version>_linux_amd64.deb
sudo argus-agent enroll --control-url https://argus.example.com:8080 \
    --pin sha256/... --token argus-enrol-...      # copied from the console
sudo systemctl enable --now argus-agent
sudo argus-agent install    # prints the sshd_config lines; add them, then reload sshd
```

The token works once and expires within the hour; the pin means the first
connection cannot be intercepted. The server then shows its tunnel as
**Connected** (QUIC, with the round trip) or **Connected over HTTPS**. Open
`8080/udp` on the control plane if you can; QUIC is smoother on a lossy
network. macOS servers work the same way with the agent from the darwin archive;
see [docs/install.md](docs/install.md#macos-servers).

To take the agent off a server, run `sudo argus-agent uninstall` there before
removing the package; see [docs/install.md](docs/install.md#uninstalling-the-agent).
Uninstalling leaves `/var/lib/argus` and `/var/lib/argus-control` in place.
Removing the software must never destroy the evidence it produced.

### What the packages set up

A system account `argus` with `nologin`, used by the control plane. The **agent
runs as root**, deliberately: sessions run as whoever connected, so if the
daemon were not root the recorded user could edit the record of their own
session. Recordings are `0700 root:root` for that reason.

The systemd units are hardened, not merely present: `ProtectSystem=strict`, an
empty `CapabilityBoundingSet` where none is needed, and a syscall filter. The
agent keeps four capabilities: `CAP_DAC_READ_SEARCH`, because its posture scan
reads other users' `authorized_keys`, `CAP_BPF` with `CAP_PERFMON`, which
load the probe that records commands as the kernel saw them, and
`CAP_SYS_PTRACE`, used only to read `/proc/<pid>/io` so the Metrics tab can say
which programs use the disk (the `ptrace` syscall itself stays filtered). Its filter returns
`EPERM` rather than killing the agent, because a dead agent makes sshd refuse
every login on the host.

### Backups

`argus-backup.timer` takes a `pg_dump`, a checksum manifest and, with object
storage, an incremental mirror of recordings, after checking the audit chain is
intact. `sudo argus-control backup verify -scratch-db <url> <dir>` proves a
backup by restoring it into a scratch database. See
[docs/install.md](docs/install.md#4-backups).

### Verifying a download

Every release signs `checksums.txt` with Sigstore keyless signing from the
release workflow, so a package can be traced to this repository's CI rather
than to whoever handed it over. With [cosign](https://docs.sigstore.dev/cosign/system_config/installation/),
in the directory holding the downloads:

```sh
cosign verify-blob checksums.txt \
  --signature checksums.txt.sig --certificate checksums.txt.pem \
  --certificate-identity-regexp 'https://github.com/gsoultan/argus/.*' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
sha256sum -c checksums.txt --ignore-missing
```

Both must succeed. A package that fails either is not ours. On macOS use
`shasum -a 256 -c checksums.txt --ignore-missing`; in PowerShell compare
`Get-FileHash <file>` against its line in `checksums.txt`.

## Reaching the console through a Cloudflare Tunnel

The console can be published through a
[Cloudflare Tunnel](https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/),
so people reach `https://argus.example.com` with no inbound port open on the
control plane. Terminals, file transfers and desktops are WebSockets to the
control plane, so they go through the tunnel too and need nothing else
published.

Agents cannot use the tunnel: their connection is QUIC (UDP) or a protocol
upgrade Cloudflare does not forward, and their reports need a client
certificate that Cloudflare's TLS termination would strip. So the control plane
gives the two audiences separate listeners:

| Setting | Value |
|---|---|
| Addresses > Listen | `:8080`, for agents (TLS and QUIC); keep it reachable from your servers only |
| Addresses > Console listen | `127.0.0.1:8090`, for cloudflared |
| Addresses > Console address | `https://argus.example.com` |
| Addresses > Address servers use | `https://argus-internal.example.com:8080` |
| Sign-in and limits > Trusted proxies | `127.0.0.1/32` and `::1/128`, so the real address comes from CF-Connecting-IP |

A fresh install's `/setup` page works through the tunnel and still needs the
token from the host. The full cloudflared config, the checks and Cloudflare
Access notes are in
[docs/install.md](docs/install.md#through-a-cloudflare-tunnel).

## Servers, assignments and roles

The sidebar has **Overview, Servers, Sessions, Access requests**, and a folded
**Admin** group (Coverage, Audit log, Users & roles, Settings). **Servers** has
two views:

- **Connect**, the default for everyone: a card per server you may use.
- **Manage**, for admins, owners and auditors: the inventory table, Coverage,
  **Add a server** (with a count waiting for approval) and **Add by hand**. It is
  in the URL as `?view=manage`, and any inventory filter opens it. Operators
  only ever get Connect.

| | Servers page | Add, edit, retire | Assign | Connect | Sessions & recordings |
| :--- | :--- | :--- | :--- | :--- | :--- |
| owner, admin | Connect and Manage, the fleet | yes | yes | any server | all |
| auditor | Manage, the fleet | no | no | no sessions at all | all |
| operator | Connect, assigned servers only | no | no | assigned servers | their own |

**Nobody can reach a server until someone is assigned it**, not even the person
who added it. Open **Who can reach** on the server, pick an account and the
principals they may log in as. A server's principal list is the authority, not
its `/etc/passwd`, and an assignment can never exceed it. Assignment is
permission to ask, not to have: an elevated principal still needs an approved
access request on the day, and an approved request is also how someone reaches
a server they were never assigned, narrower than an assignment and expiring.

Admins and owners are exempt from assignment, for the same reason they are
exempt from the approval chain: someone must be able to act when the chain is
broken. Their sessions are recorded and flagged like everyone else's. Someone
else's session answers 404 rather than 403, because a 403 confirms the id is a
real session.

Argus will not guess initial assignments from who used what before; that would
be the product deciding who is authorised from past behaviour, which is what it
exists to stop.

### Signing in

Argus holds its own accounts; there is no identity provider to stand up. The
first administrator comes from `/setup`; add more under **Settings > People**, or
on the host with `sudo argus-control users add you@example.com --role admin`
(the password is read without echo). Sign in, then enrol a second factor: any
TOTP authenticator works, and enrolment issues ten single-use recovery codes,
shown once and stored only as digests.

`user_tokens:` is a bootstrap hatch that skips password, second factor and role,
so the control plane refuses to start when it is set alongside any local
account.

### Several organizations on one control plane

One `argus-control` can serve several organizations, each with its own servers,
databases, people, teams, approvals, recordings, session rules and audit chain.
Nothing one organization holds is readable, or even confirmable, from another.

- Each organization's tables live in a Postgres schema of their own, reached
  through a connection whose `search_path` is that schema alone. The queries in
  the control plane do not know organizations exist; which connection a request
  runs on is decided once, before any handler, from the credential it carried.
- An install that exists today **is** the default organization: nothing moves on
  upgrade, and until a second organization is created nobody is asked which one
  they mean.
- An owner of the default organization manages the others under **Settings >
  Organizations**: create one with its first owner, or disable it. They cannot
  see inside it; a platform owner who needs access is given an account there by
  its owner, like anyone else.
- People in another organization sign in with its short name, then their email
  and password. Every signed value (cookie, ticket, second-factor challenge)
  and every session grant is signed with a key derived for that organization,
  so a value minted in one is a forgery in every other.
- An agent enrols into one organization: its enrolment token and the credential
  it buys carry the organization in front of the secret. A server name is
  unique within an organization, not across them, and a recording is kept
  under the organization's own prefix and refused to any other.
- A disabled organization cannot sign in, its agents' reports are refused and
  their tunnels close; its data and chain are kept and it can be enabled again.
- A person belongs to one organization, which holds their password and second
  step, and can be **shared** into others: an admin there adds them by email
  with no new password, and they switch between organizations from the header.
  Sharing is off until the person's own organization allows it, so an address
  that was never allowed looks exactly like one nobody uses. Each organization
  gives the shared person its own role and can remove them on its own; being
  removed where they belong refuses them everywhere.

The database role needs `CREATE` on the database to add a schema, which the
owning role from the install steps has. See `plans/multi-tenant.md` in the
project files for the design and the threats it was checked against.

## Verifying a recording: `argus-verify`

`argus-verify` checks that a session recording has not been altered since it was
sealed. It needs no configuration, no network and no running Argus: it reads the
`.cast` file, recomputes its hash chain from the bytes on disk and compares the
result with the chain head published when the session ended. An auditor can
verify a recording without trusting Argus, its storage, or whoever handed the
file over.

Install the `argus-verify` package on Linux, or take the binary from the macOS
or Windows archive. From the session's page in the console, take the recording
(**Export .cast**, the bytes exactly as stored) and the **Chain head** under
*Recording integrity*, then:

```sh
argus-verify session.cast <chain-head>
```

```
INTACT   session.cast
  lines  1842
  head   9f2c…
```

Any byte changed, removed or appended and the heads no longer match:

```
TAMPERED session.cast
  lines     1842
  expected  9f2c…
  computed  41ab…
```

| Flag | Does |
|---|---|
| `--head` | print the computed chain head and exit |
| `--quiet` | print nothing; rely on the exit status |
| `--version` | print the version and exit |

Exit status is `0` intact, `1` tampered, `2` usage error or unreadable file, so
it drops into a compliance pipeline:

```sh
argus-verify --quiet session.cast "$HEAD" || alert "recording $ID failed verification"
```

Two related checks need the database and so live in `argus-control`:
`sudo argus-control audit verify` recomputes the audit log's chain and reports
where it breaks, and `backup verify` checks a backup end to end.

## Security posture

- **The record leaves the server as it happens.** The agent streams recording
  chunks and their chain heads to the control plane during the session.
  Anything already sent cannot be rewritten; root on a server can at most stop
  future recording, and a stream that stops mid-session shows in the console as
  a gap, never as a clean session.
- **No standing credential on the server.** For SSH the agent is root and starts
  the account's shell directly, so there is no key to place, rotate or lose.
- **Grants are checked twice**, by the control plane and by the agent, and the
  agent pins the grant key it first receives.
- **Private keys must be owner-only** (mode `0600`, or the Windows ACL
  equivalent); a readable one is refused at start-up with the fix in the message.
- **Failed logins are budgeted separately** from logins, and a 429 says nothing
  about whether anything supplied was valid.
- **Command detection from terminal output is an audit aid, not a boundary.**
  The eBPF probe gives kernel-observed `execve` evidence, the console labels
  which one produced a timeline, and a session claiming eBPF whose recording
  has no kernel events is flagged. macOS has no kernel tracing, and says so per
  session.
- **No object storage** is warned about at start-up: without it the audit chain
  and recordings exist in one database on one host.
- **`/stats`** (goroutines, heap, session count, pool size) answers loopback
  callers only, and a request carrying proxy forwarding headers is not treated
  as loopback. It is deliberately not `pprof`: a heap dump of a process relaying
  sessions is a transcript of everyone's privileged work.

## Measured capacity

One control plane relayed 1000 browser terminals at once to 50 agents, and all
1000 opened, ran and sealed their recordings. It cost about 110 KB of heap and
five goroutines per open terminal, and a keystroke's answer came back in 1–2 ms
at the median. One agent takes up to 64 sessions and file transfers at once.
On the HTTPS fallback one stream carries about 6 MB/s at an 80 ms round trip;
QUIC carries more. The method, the full tables and what was not measured are in
[docs/capacity.md](docs/capacity.md).

## Not done yet

What the design in front of this page does not cover yet, stated rather than
implied:

- **Direct logins on Windows.** The Windows agent opens and records sessions
  started in the console, but does not hook OpenSSH for Windows yet: a direct
  login to its sshd is neither refused nor recorded. Stop that service if you
  do not need it.
- **"Which logins are recorded"** is still on each server's page, but every
  direct login is now refused before it applies, so it has no effect.
- **Faster transports.** WebRTC and direct browser-to-agent paths for the
  terminal and desktop are designed but not built; today the control plane
  relays every session. The [measurements](docs/capacity.md) do not justify
  them yet: the relay adds about a millisecond to a keystroke and little CPU,
  so a direct path would only save distance, which wants a measurement from a
  deployment where the control plane is far from its users.

## Running locally

```bash
./scripts/setup.sh    # once
./scripts/dev.sh      # every day
```

Everything is a plain shell script under `scripts/`. `dev.sh` checks tool
versions, resolves stale port holders, starts Postgres and MinIO, and streams
every service into one prefixed log; Ctrl-C stops everything. The `Makefile` is
a thin wrapper (`make dev`, `make check`, …) over the scripts.

| | |
|---|---|
| Web UI | http://localhost:5290 |
| Control plane API | http://localhost:8480 |

Without a control plane configured, the web UI runs against an in-memory mock
API (`web/src/lib/api.ts`), so it is usable on its own.

To sign in against the dev control plane, make an account (nothing is seeded):

```bash
set -a; . dev/secrets.env; set +a
go run ./cmd/argus-control -config dev/control.yaml \
  users add you@example.com --role admin
```

`-config` goes **before** the subcommand (after it you get
`unknown flag "-config"`), and `dev/secrets.env` must be loaded first or the
config cannot resolve its `${VAR}` references. If the console says the control
plane could not be reached, it is down or the console points at the wrong
address; `dev.sh` names the cause on start-up.

| Script | Does |
|---|---|
| `scripts/setup.sh` | First-time setup: verify toolchain, install dependencies |
| `scripts/dev.sh` | Run every service present locally (`web`, `control`, …; `--force`, `--clean`) |
| `scripts/deps.sh` | Postgres and MinIO: `up`, `down`, `reset`, `status`, `logs` |
| `scripts/check.sh` | Typecheck, vet, test: what CI runs |
| `scripts/build.sh` | Production build |

Each takes `--help`. Requirements: **Bun** ≥ 1.4 (Node is not needed), **Go** ≥
1.25, and **Apple `container`** or Docker for Postgres and MinIO
(`brew install --cask container`, then `container system start`).
`deps.sh` handles two Apple-container quirks: `PGDATA` must be a subdirectory of
the volume mount, and containers cannot resolve each other by name.

To add a service to `dev.sh`, add a line to its `SERVICES` registry
(`name | port | colour | working dir | detect path | command`); it starts only
when its detect path exists.

### Tests

```bash
./scripts/deps.sh up
ARGUS_TEST_DATABASE_URL="postgres://argus:argus@localhost:5433/argus?sslmode=disable" go test ./...
cd web && bun run test && bun run e2e     # unit, then a real browser
```

The browser suite builds the console, serves it as deployed, and checks every
route with zero console errors, the audit chain verifying in WASM, and that
replaying a large terminal or desktop recording leaves the main-thread heap
flat.

The agent binary links no control-plane code. `cmd/argus-agent/layering_test.go`
bounds its import graph to `internal/agent/...` plus a short shared set, and
CI fails when a change crosses the line in either direction.

### Layout

```
cmd/argus-control     control plane and console server
cmd/argus-agent       the agent on each server
cmd/argus-verify      standalone recording verifier
internal/agent/       the agent and everything only it runs (exec tracing,
                      the RDP dial and CredSSP, the reporter client)
internal/control/     the control plane: API, console, PKI, config
internal/             what both ends share: tunnel, rdp, recorder, hashchain,
                      tlsconfig (client half), secrets; plus auth, storage,
                      live, notify for the control plane
web/                  React 19 · Mantine 9 · TanStack Router/Query/Form · Vite 8
docs/install.md       the production install
docs/lockout.md       what to do when nobody can SSH into a server
docs/admin-recovery.md  what to do when no administrator can sign in to the console
packaging/            systemd units, launchd job, packaged config
scripts/              setup · dev · deps · check · build
```

## License

Argus is licensed under the [PolyForm Noncommercial License 1.0.0](LICENSE).
It is free to use, change and share for any noncommercial purpose. That
includes, whatever their funding:

- nonprofit and charitable organizations
- schools, universities and public research organizations
- public safety, health and environmental organizations
- government institutions
- personal use, study and hobby projects

Using Argus for a commercial purpose, such as running it inside a business or
offering it to customers, needs a separate commercial license. To get one,
open an issue on this repository asking for a commercial license.

Argus is source-available, not open source in the OSI sense, because the
license restricts commercial use.

The pre-compiled binaries (the releases and packages) and any hosted Argus
service carry additional terms in the [EULA](EULA.md): they may not be reverse
engineered, decompiled, or disassembled, and their technical protections may not
be circumvented. Those terms layer over — and do not reduce — the rights the
source license grants over source you obtain under it, which you may still read,
build, and change for a permitted noncommercial purpose.

Contributions are welcome. By sending one you agree that it can be released
under this license and under the commercial license as well.
