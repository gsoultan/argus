# MySQL and MariaDB access (2026-11)

One engine, `mysql`, for both. Entry = one database (schema) on one server.
Code: `internal/tunnel/mysql.go` (names, quoting, grants),
`internal/agent/mysql.go` (sessions), `internal/control/databases.go`
(`validateMySQL`, `Database.SQL()`), migration 052.

- **Same frames as Postgres.** PGRequest/PGAnswer, FramePGRows batches and
  PGRecord `.argussql` lines, so the console's SQL workspace, recording,
  verification, watch live and replay need nothing new. `ops` the agent does not
  know (`check`, `admin`) answer "unknown operation"; the console treats that as
  an older agent.
- **Per-person users.** `MySQLUser(role, level)` = `argus-<role>-<level>`,
  hashed down to 32 chars. Kept and LOCKED between sessions (dropping would
  break DEFINER views). Open: CREATE USER IF NOT EXISTS, REVOKE ALL, the level's
  GRANTs on that database only (`_`/`%` escaped), ALTER USER one-time password
  ACCOUNT UNLOCK. Last close locks with a random password and KILLs its
  connections; a sweep locks `argus-` users left unlocked. Never touch a user
  not named `argus-`. dba = ALL on the database WITH GRANT OPTION + PROCESS.
- **Admin sign-in.** root over the unix socket (auth_socket/unix_socket), or the
  entry's option file (`[client]`, mode 0600, absolute `.cnf`), or
  `/etc/mysql/debian.cnf`. Every socket is checked against the entry's port via
  `@@port`. MySQL 5.7+ / MariaDB 10.4+.
- **Driver.** caduceus/mysql through its database/sql driver (`mysqlWay.open`),
  TLS off (socket/loopback only); go-sql-driver is gone (2026-12).
- **Statements.** `$N` → `?`, bound by the server. Cancel and timeout = KILL
  QUERY from a second connection (transaction survives). ROW_COUNT() for
  affected rows. Approved writes are held to their approved row count: own
  transaction, or SAVEPOINT argus_cap inside the person's; "in a transaction?"
  is probed with SAVEPOINT/ROLLBACK TO (error 1305 = no). MySQL 8 has no
  `@@in_transaction`.
- **Console.** `isSQLEngine()` in `web/src/lib/engines.ts` for anything SQL
  (approvals, limits, recording). The workspace hides Postgres-only parts
  (explain, builder, generate, change tracker) via `MySQLDialect` context.
- **Testing.** Agent tests need `ARGUS_TEST_MYSQL_SOCKET` (+ `_PORT`); they
  passed against MariaDB 10.11 and MySQL 8.0.

## Performance analysis (2026-11)

- **Manage › Performance** for mysql (DBA only, badge in the nav). One
  read-only admin op `mysql.perf` (`tunnel.MySQLPerf`), allowed for the mysql
  engine in `internal/control/postgres.go`, refused below DBA by the control
  plane and the agent. Not recorded (`Mutates()` false).
- **Why admin.** The person's `argus-` user has one schema only and no
  performance_schema or PROCESS view of other schemas, so the agent reads as
  the admin sign-in (`adminConn`). `internal/agent/mysql_perf.go`:
  `events_statements_summary_by_digest` (top 25 by SUM_TIMER_WAIT for the
  schema, picosecond timers, with share), global status/variables
  (performance_schema, else information_schema; fixed key lists),
  information_schema TABLES/STATISTICS/INNODB_TRX (open > 5 s)/PROCESSLIST
  grouped, `table_io_waits_summary_by_index_usage`. A source that fails goes
  to `Missing`, the rest still answers.
- **Analysis.** `web/src/lib/mysqlPerformance.ts` (pure, shares Finding and
  formatters with pgPerformance). One-off statements (calls < 5) are never
  heavy; unused indexes only after 7 days of counting; PRIMARY and unique
  indexes are never proposed for dropping. Index fixes use
  `ALGORITHM=INPLACE, LOCK=NONE`. Panel: `DatabaseMySQLPerformance.tsx`,
  reusing `FindingsList`/`Stat` from DatabasePerformance.
- **Testing.** `mysqlPerformance.fixture.json` is a real MariaDB 10.11 answer;
  `TestMySQLPerfOnARealServer` needs `ARGUS_TEST_MYSQL_SOCKET`.

## Tuning (2026-11)

Databases > Tuning for MySQL/MariaDB: `lib/mysqlTuning.ts` (pure, tested) and
`DatabaseMySQLTuning.tsx`. Unlike Performance it reads as the person's own
account (`SHOW GLOBAL VARIABLES`, `VERSION()`, MySQL 8's
`performance_schema.variables_info` for what was persisted) and runs nothing:
statements open in the editor. MySQL 8: `SET PERSIST` / `PERSIST_ONLY` for
restart-only variables; undo is `RESET PERSIST IF EXISTS` + `SET GLOBAL old`,
or `SET PERSIST old` when it was persisted before. MariaDB / 5.7: `SET GLOBAL`
and config-file comments. `innodb_io_capacity_max` is ordered before
`innodb_io_capacity` when rising, so neither statement is refused. Rail entry
is a second `tuning` in MANAGE with `only: 'mysql'`.

## Activity & locks, Roles & access (2026-12)

Both run as the administrator the agent signs in as (`adminConn`), DBA only,
gated in control by `mysqlAdminGate` (approval where writes wait), recorded
before they run. Text comes from `tunnel.MySQLAdminText(op, db)`.

- **Activity** (`mysql.activity` / `mysql.kill`, tunnel/mysqlactivity.go):
  processlist + INNODB_TRX + lock waits (`INNODB_LOCK_WAITS` on MariaDB/5.7,
  `performance_schema.data_lock_waits` on MySQL 8). Only threads in this
  schema, or blocking one there, are listed or killable.
- **Access** (`mysql.accounts`, `mysql.objects`, `mysql.user.*`,
  `mysql.role.*`, `mysql.member`/`unmember`, `mysql.grant`/`revoke`,
  tunnel/mysqlaccess.go). Accounts are server-wide, so the agent refuses to
  change, lock or drop an account or role that holds any privilege on another
  database or ON *.*, and to give a role that does. Never grants ON *.*.
  information_schema GRANTEE for a MariaDB role is `'r'@''`. Roles: MariaDB
  `roles_mapping` + `user.default_role` (one default; `SET DEFAULT ROLE r FOR
  u`), MySQL 8 `role_edges` + `default_roles` (`SET DEFAULT ROLE ALL TO u`);
  the member op carries the flavour and the agent checks it. ALL PRIVILEGES on
  the database, WITH GRANT OPTION and WITH ADMIN OPTION always need approval
  (`MySQLAlwaysApproval`, `makesDBOwner`).
- **MySQL 8 bug 110582**: a role's grant on an escaped db name (`a\_b`.*)
  does not let the holder USE it (tables still work). Reported as
  `roleUseBug`; never widened to the unescaped pattern.

## Explain and saved queries (2026-12)

Saved queries are engine-agnostic text: the routes take `savedEngines`
(Postgres, MySQL, SQL Server). Explain for MySQL/MariaDB/SQL Server is in
`web/src/lib/explainOther.ts`, chosen from the session's `ready.version`:
MySQL 8 `EXPLAIN FORMAT=TREE` / `EXPLAIN ANALYZE` (8.0.18+), MariaDB
`EXPLAIN|ANALYZE FORMAT=JSON` (no costs in 10.x: bars show rows), MySQL 5.7
`EXPLAIN FORMAT=JSON` only, SQL Server `SET SHOWPLAN_ALL ON` (runs nothing) or
`SET STATISTICS PROFILE ON` as separate batches, always turned off after.
An analyze that writes runs in START TRANSACTION / BEGIN TRANSACTION and is
rolled back. Parsers are tested on captured real output
(`explainOther.fixture.json`).

## Replication (2026-12)

`mysql.replication` (read) and `mysql.repl.start|stop` (tunnel/mysqlrepl.go,
agent/mysql_repl.go), DBA only, as the administrator. Replica side: `SHOW
REPLICA STATUS` (MySQL 8.0.22+), `SHOW SLAVE STATUS` (older), `SHOW ALL
SLAVES STATUS` (MariaDB, every named connection); columns read under both
Source/Master and Replica/Slave names (`pick`). Source side: binlog dump
threads from the processlist, `SHOW BINARY LOG STATUS` falling back to `SHOW
MASTER STATUS`. Start/stop text depends on flavour (FOR CHANNEL vs a
connection name) and `Legacy` (SLAVE before MySQL 8.0.22 / MariaDB 10.5.1);
the op carries both and the agent refuses a mismatch. No skip, reset or
CHANGE SOURCE. Test with a real replica by pointing ARGUS_TEST_MYSQL_SOCKET
at it.

## Integrity and Events (2026-12)

`mysql.integrity`, `mysql.events` (reads) and `mysql.check`,
`mysql.event.enable` (changes; tunnel/mysqlintegrity.go,
agent/mysql_integrity.go), DBA only, as the administrator. Before a change
the agent re-reads the schema and refuses a table or event not in it
(`myIntegrityReach`); at most `MySQLCheckMax` tables per CHECK TABLE, with a
2 h timeout. The admin pool holds one connection, so rows must be closed
before the next query on it. CHECK TABLE can block writers on a large InnoDB
table and the server exits on a corrupt page; the confirmation says so.
REPAIR is deliberately absent. The web ConfirmOp takes `onResult` so a panel
can show the change's answer (the check rows).


## Clusters (failover)
- Same voting, lease, terms and order as Postgres (`control/db_cluster_run.go`); engine specifics in `control/db_cluster_engines.go` and agent `mycluster.go`. Members are servers Argus knows that already replicate from the primary by GTID; Argus does not make MySQL replicas yet.
- Positions are transaction counts (MySQL: gtid_executed ∪ Retrieved_Gtid_Set; MariaDB: sum of seq_no), so `MaxLagBytes` is transactions for MySQL clusters. Errant check: `GTIDSet.Minus` / `MariaPos.Ahead` (`tunnel/gtid.go`).
- Per-member account `argus_repl_<member>`: password and salt made and kept by that member's agent (`<leases dir>/<port>.account.json`, root only); only the verifier (`tunnel/myauth.go`: native `*SHA1(SHA1)`, caching_sha2 `$A$005$`) goes to the primary, created with `CREATE USER … AS`.
- Read only is kept across restarts by `zz-argus-cluster-read-only.cnf` in the first existing of `myConfDirs`; MySQL also `RESET PERSIST` read_only/super_read_only. A start in the fence's own term turns it off again.
- The admin pool has one connection: statements while a `*sql.Conn` is held go through it (`myExecer`).
