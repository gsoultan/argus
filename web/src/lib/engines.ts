import type { DBEngine, DBLevel } from '~/types/domain'

/**
 * What differs between the engines a database entry can be, in the
 * console's words. Levels mean the same thing everywhere -- read, write,
 * owner, DBA -- and each engine enforces them with its own permissions; these
 * blurbs say what that comes to on each.
 */
export interface EngineInfo {
  label: string
  /** What one entry is, as a noun. */
  noun: string
  /** What dbname holds, for the add form. */
  nameLabel: string
  nameHint: string
  defaults: { dbname: string; host: string; port: number; configPath?: string }
  levels: Record<DBLevel, string>
}

export const ENGINES: Record<DBEngine, EngineInfo> = {
  postgres: {
    label: 'Postgres',
    noun: 'database',
    nameLabel: 'Database name',
    nameHint: 'As Postgres knows it. The agent connects over the local socket as the postgres account.',
    defaults: { dbname: '', host: '/var/run/postgresql', port: 5432 },
    levels: {
      read: 'Look at data and run reports. The default.',
      write: 'Read and change rows: INSERT, UPDATE, DELETE.',
      owner: 'Create, change and index tables too: the ones made through Argus or by your application’s own role. Not ones the postgres superuser made.',
      dba: 'Change or add anything in this database, including what the postgres superuser made, which is handed to the DBA level. Manage roles and grants, end other people’s queries. Never a Postgres superuser, and never Argus’s own roles.',
    },
  },
  mysql: {
    label: 'MySQL',
    noun: 'database',
    nameLabel: 'Database name',
    nameHint: 'As MySQL or MariaDB knows it. The agent signs in as root over the server’s socket, or with an option file you name below.',
    defaults: { dbname: '', host: '127.0.0.1', port: 3306 },
    levels: {
      read: 'SELECT and SHOW VIEW on this database. The default.',
      write: 'Change rows too: INSERT, UPDATE, DELETE, and run procedures.',
      owner: 'Create, alter and drop tables, views, indexes, routines and triggers.',
      dba: 'Every privilege on this database, grant them to others, see all connections. Never SUPER, nothing on other databases.',
    },
  },
  mssql: {
    label: 'SQL Server',
    noun: 'database',
    nameLabel: 'Database name',
    nameHint: 'As SQL Server knows it. The agent signs in as a sysadmin login, such as sa, with the admin file on the server.',
    defaults: { dbname: '', host: '127.0.0.1', port: 1433, configPath: '/etc/argus/mssql.conf' },
    levels: {
      read: 'db_datareader on this database, and see every definition and plan. The default.',
      write: 'Change rows too (db_datawriter), and run procedures.',
      owner: 'Create, alter and drop tables, views, procedures and indexes too (db_ddladmin).',
      dba: 'db_owner of this database, and see every connection on the server. Never sysadmin, nothing on other databases.',
    },
  },
  clickhouse: {
    label: 'ClickHouse',
    noun: 'database',
    nameLabel: 'Database name',
    nameHint: 'As ClickHouse knows it. The agent signs in over the native protocol with the admin file on the server, or as the default user on a fresh install.',
    defaults: { dbname: '', host: '127.0.0.1', port: 9000, configPath: '/etc/argus/clickhouse.conf' },
    levels: {
      read: 'SELECT, SHOW and dictGet on this database, in read-only mode. The default.',
      write: 'Insert rows too, and ALTER UPDATE and ALTER DELETE.',
      owner: 'Create, alter, drop, truncate and optimize tables, views and dictionaries too.',
      dba: 'Every privilege on this database, and grant them to others. Nothing on other databases, and no url, file, s3 or remote table functions.',
    },
  },
  mongodb: {
    label: 'MongoDB',
    noun: 'database',
    nameLabel: 'Database name',
    nameHint: 'As MongoDB knows it. The agent signs in as MongoDB’s administrator with the admin file on the server.',
    defaults: { dbname: '', host: '127.0.0.1', port: 27017, configPath: '/etc/argus/mongodb.conf' },
    levels: {
      read: 'Find, count and aggregate. MongoDB refuses every write.',
      write: 'Insert, update and delete documents too.',
      owner: 'Create and drop collections and indexes too. Not users.',
      dba: 'Everything on this database, including its users, and see what the server is running.',
    },
  },
  redis: {
    label: 'Redis',
    noun: 'Redis',
    nameLabel: 'Logical db',
    nameHint: 'The db sessions open in; SELECT moves between them. One entry covers the whole Redis or Valkey server.',
    defaults: { dbname: '0', host: '127.0.0.1', port: 6379, configPath: '/etc/redis/redis.conf' },
    levels: {
      read: 'Look at keys and values. Redis refuses every write.',
      write: 'Change values too. Not FLUSHDB, KEYS or anything that wipes or scans everything.',
      owner: 'Everything on the data, including FLUSHDB and KEYS. Nothing on the server: no CONFIG, no SHUTDOWN.',
      dba: 'Everything, including CONFIG and FLUSHALL. Dangerous commands still ask you to type the server’s name.',
    },
  },
  rabbitmq: {
    label: 'RabbitMQ',
    noun: 'vhost',
    nameLabel: 'Vhost',
    nameHint: 'One entry is one vhost. The agent reaches the management API on this server and manages users with rabbitmqctl.',
    defaults: { dbname: '/', host: '127.0.0.1', port: 15672 },
    levels: {
      read: 'See queues and exchanges, and peek at messages (they are put back).',
      write: 'Publish messages too.',
      owner: 'Purge queues, create and delete queues and bindings.',
      dba: 'See and close the vhost’s connections, and manage the apps’ users on it: their permissions, tags, limits and passwords.',
    },
  },
  kafka: {
    label: 'Kafka',
    noun: 'topic scope',
    nameLabel: 'Topics',
    nameHint: 'Which topics this entry covers: * for every topic, or a prefix such as orders. for the topics that start with it.',
    defaults: { dbname: '*', host: '127.0.0.1', port: 9092, configPath: '/etc/argus/kafka.conf' },
    levels: {
      read: 'See topics, partitions and consumer lag, and peek at messages. Nothing is committed for any group.',
      write: 'Publish messages too.',
      owner: 'Create and delete topics in the scope, and change their settings.',
      dba: 'Manage, and the apps\' users, their ACLs and limits inside this scope. Nothing on the cluster itself: no brokers, no settings.',
    },
  },
  nats: {
    label: 'NATS',
    noun: 'account',
    nameLabel: 'Account',
    nameHint: 'One entry is one NATS account, as nsc names it. The agent signs a short-lived user for each session with a signing key of the account, kept in a file on the server.',
    defaults: { dbname: '', host: '127.0.0.1', port: 4222, configPath: '/etc/argus/nats.conf' },
    levels: {
      read: 'See streams, consumers, subjects and connections, and read messages. Nothing is acked and no consumer moves.',
      write: 'Publish messages too.',
      owner: 'Create, change, purge and delete streams; create, move, pause and delete consumers.',
      dba: 'The same as Manage. Nothing on the server itself and nothing in other accounts.',
    },
  },
}

/** The engines the Add database form offers, in its order. */
export const DATABASE_ENGINES: DBEngine[] = ['postgres', 'mysql', 'mssql', 'clickhouse', 'mongodb', 'redis']

/** The engines the Add broker form offers, in its order. */
export const BROKER_ENGINES: DBEngine[] = ['rabbitmq', 'kafka', 'nats']

/** The kinds the agent's "what runs here" report uses for an engine. */
export const ENGINE_APPS: Record<DBEngine, string[]> = {
  postgres: ['postgres'], mysql: ['mysql', 'mariadb'], mssql: ['mssql'], clickhouse: ['clickhouse'], mongodb: ['mongodb'],
  redis: ['redis', 'valkey'], rabbitmq: ['rabbitmq'], kafka: ['kafka'], nats: ['nats'],
}

/** Engines shown under Brokers instead of Databases. */
export function isBroker(e: string | undefined): boolean {
  return e === 'rabbitmq' || e === 'kafka' || e === 'nats'
}

export function engineOf(e: string | undefined): EngineInfo {
  return ENGINES[(e as DBEngine) in ENGINES ? (e as DBEngine) : 'postgres']
}

/** A sessions-list protocol that is a database's statement recording. */
export function isStatementProtocol(protocol: string | undefined): boolean {
  return protocol === 'postgres' || protocol === 'mysql' || protocol === 'mssql' || protocol === 'clickhouse' || protocol === 'mongodb' || protocol === 'redis' || protocol === 'rabbitmq' || protocol === 'kafka' || protocol === 'nats'
}

/** An engine the SQL workspace opens: Postgres, MySQL and MariaDB, SQL Server, or ClickHouse. */
export function isSQLEngine(e: string | undefined): boolean {
  return e === undefined || e === '' || e === 'postgres' || e === 'mysql' || e === 'mssql' || e === 'clickhouse'
}

// engineVersion names the server a session reached from the version its agent
// reported: "Postgres 16.4", "MySQL 8.0.46" or "MariaDB 10.11.14" (MariaDB
// reports itself as "10.11.14-MariaDB-…"). SQL Server reports its build,
// "16.0.4135.4", which reads as "SQL Server 2022 (16.0.4135.4)". ClickHouse
// reports "24.8.14.39", read as "ClickHouse 24.8.14.39".
export function engineVersion(engine: string | undefined, version: string): string {
  const v = version.split(' ')[0] ?? ''
  if (engine === 'mssql') {
    const y = ({ 13: 2016, 14: 2017, 15: 2019, 16: 2022, 17: 2025 } as Record<string, number>)[v.split('.')[0] ?? '']
    return y ? `SQL Server ${y} (${v})` : `SQL Server ${v}`
  }
  if (engine === 'clickhouse') return `ClickHouse ${v}`
  if (engine !== 'mysql') return `Postgres ${v}`
  const n = v.split('-')[0]
  return /mariadb/i.test(version) ? `MariaDB ${n}` : `MySQL ${n}`
}

/**
 * A level's name as the person reads it. The levels are the same four
 * everywhere, but "Owner" and "DBA" are database words: on a broker they are
 * Manage and Admin, which say what they let you do there.
 */
export function levelName(level: DBLevel, engine?: string): string {
  if (isBroker(engine)) return { read: 'Read', write: 'Write', owner: 'Manage', dba: 'Admin' }[level]
  return { read: 'Read', write: 'Write', owner: 'Owner', dba: 'DBA' }[level]
}
