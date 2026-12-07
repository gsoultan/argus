import { describe, expect, it } from 'vitest'
import fx from '~/lib/partitions/testdata.json'
import { addUnit, blankSpec, commonNotes, lastUpper, plainError, ranges, startOf, stepOf, type PtTable } from '~/lib/partitions/model'
import { analyzePg, extendFirstList, moveIndexDef, oldIndexName, parseBound, parsePartKey, pgAttach, pgFacts, pgPtDialect } from '~/lib/partitions/postgres'
import { analyzeMy, myFacts, myPtDialect } from '~/lib/partitions/mysql'
import { analyzeMs, msFacts, msPtDialect, names } from '~/lib/partitions/mssql'
import { analyzeCh, chExpression, chFacts, chPtDialect, withPartitionBy } from '~/lib/partitions/clickhouse'
import { withLockWait, withSafety, withTimeLimit } from '~/lib/partitions/safety'
import { advise, filterCounts, scoreColumn, spanSpec, unitFor } from '~/lib/partitions/advice'
import { copyToSeries, mongoAdvice, outMakesSeries, seriesOf, shardLine, topologyOf } from '~/lib/partitions/mongo'

/*
The Partitions page writes every statement it runs; these pin what it
writes. The reads are fed rows captured from real servers (testdata.json:
Postgres 17, MySQL 8.4, SQL Server 2022, ClickHouse 25.3), and every plan
pinned here also ran against those servers: split, add, detach, attach,
empty, drop, merge, a lock held elsewhere, and the server killed part way
through a split, after which each table was found as it was.
*/

type Row = (string | null)[]
const NOW = new Date(Date.UTC(2026, 11, 7))
const sqls = (p: { steps: { sql: string }[] }) => p.steps.map((s) => s.sql)

describe('dates and ranges', () => {
  it('steps by a unit and keeps what follows the date', () => {
    expect(addUnit('2026-12-01 00:00:00+00', 'month')).toBe('2027-01-01 00:00:00+00')
    expect(startOf('2026-12-09', 'week')).toBe('2026-12-07')
    expect(ranges('2026-11-01', 2, 'month')).toEqual([
      { from: '2026-11-01', to: '2026-12-01', suffix: '2026_11' },
      { from: '2026-12-01', to: '2027-01-01', suffix: '2026_12' },
    ])
    expect(ranges('0', 2, 'number', 1000).map((r) => r.to)).toEqual(['1000', '2000'])
    // A runaway count is capped, so a typo cannot write ten thousand statements.
    expect(ranges('2026-01-01', 100000, 'day')).toHaveLength(500)
  })

  it('turns a ClickHouse refusal into its sentence', () => {
    expect(plainError("Code: 395. DB::Exception: PARTITION BY x would make more than 1000 partitions: pick a coarser one: while executing 'FUNCTION throwIf(…)'. (FUNCTION_THROW_IF_VALUE_IS_NON_ZERO) (version 25.3.14.14 (official build))"))
      .toBe('PARTITION BY x would make more than 1000 partitions: pick a coarser one')
    expect(plainError('Code: 57. DB::Exception: Table app.x already exists. (TABLE_ALREADY_EXISTS) (version 25.3.14.14 (official build))')).toBe('Table app.x already exists')
    expect(plainError('relation "x" does not exist')).toBe('relation "x" does not exist')
  })
})

describe('Postgres', () => {
  const r = analyzePg(fx.pg.tables as Row[], fx.pg.partitions as Row[], 17, NOW)
  const events = r.tables.find((t) => t.key === 'fx.events')!
  const regions = r.tables.find((t) => t.key === 'fx.regions')!

  it('reads keys, bounds and the catch-all from the catalogs', () => {
    expect(parsePartKey('RANGE (created_at)')).toEqual({ method: 'range', keyText: 'created_at', columns: ['created_at'] })
    expect(parsePartKey('LIST (lower(region))').columns).toBeUndefined()
    expect(parseBound("FOR VALUES FROM (MINVALUE) TO ('2026-11-01')")).toEqual({ from: undefined, to: '2026-11-01' })
    expect(events.partitions.map((p) => p.name)).toEqual(['events_before', 'events_2026_11', 'events_2026_12'])
    expect(events.keyType).toBe('date')
    expect(stepOf(events)).toBe('month')
    expect(lastUpper(events)).toBe('2027-01-01')
    expect(regions.partitions.find((p) => p.name === 'regions_eu')!.values).toEqual(['de', "o'x"])
    expect(regions.partitions.at(-1)!.catchAll).toBe(true)
  })

  it('warns two weeks before the last range runs out, and not before', () => {
    expect(commonNotes([events], new Date(Date.UTC(2026, 11, 20)))[0]!.title).toBe('events’s last partition ends in 12 days')
    expect(commonNotes([events], NOW)).toEqual([])
    expect(commonNotes([events], new Date(Date.UTC(2027, 0, 2)))[0]!.title).toBe('events has no partition for today')
  })

  it('adds the next ranges, quoted, and a list value with a quote in it', () => {
    expect(sqls(pgPtDialect.addRanges!(events, ranges('2027-01-01', 1, 'month'))))
      .toEqual(["CREATE TABLE fx.events_2027_01 PARTITION OF fx.events FOR VALUES FROM ('2027-01-01') TO ('2027-02-01');"])
    const p = pgPtDialect.addList!(regions, 'regions_us', ["o'hare"])
    expect(sqls(p)).toEqual(["CREATE TABLE fx.regions_us PARTITION OF fx.regions FOR VALUES IN ('o''hare');"])
    expect(p.warnings![0]).toMatch(/default partition/)
    expect(sqls(pgAttach(events, 'fx.old', { from: '2025-01-01', to: '2025-02-01' }))).toEqual(["ALTER TABLE fx.events ATTACH PARTITION fx.old FOR VALUES FROM ('2025-01-01') TO ('2025-02-01');"])
  })

  it('marks dropping and emptying a partition destructive, and detaching not', () => {
    const acts = pgPtDialect.partitionActions(events, events.partitions[1]!)
    expect(acts.map((a) => [a.key, !!a.plan.destructive])).toEqual([['detach', false], ['truncate', true], ['drop', true]])
    expect(sqls(acts[2]!.plan)).toEqual(['DROP TABLE fx.events_2026_11;'])
  })

  // The facts and plan below are what split app.orders on Postgres 17: a
  // serial key, a partial index, a unique index, a grant.
  const orders: PtTable = { key: 'app.orders', schema: 'app', name: 'orders', partitions: [], rows: 15000, bytes: 4 * 1024 ** 2 }
  const facts = pgFacts(orders,
    [['id', 'bigint', 'true', 'false', 'false', 'app.orders_id_seq'], ['created_at', 'timestamp with time zone', 'true', 'false', 'false', ''], ['total', 'numeric', 'false', 'true', 'false', '']],
    [
      ['orders_note_uq', 'CREATE UNIQUE INDEX orders_note_uq ON app.orders USING btree (note)', 'true', 'false', '', 'note', '', '1'],
      ['orders_pkey', 'CREATE UNIQUE INDEX orders_pkey ON app.orders USING btree (id)', 'true', 'true', 'p', 'id', 'PRIMARY KEY (id)', '1'],
      ['orders_status_idx', "CREATE INDEX orders_status_idx ON app.orders USING btree (status) WHERE (status <> 'done'::text)", 'false', 'false', '', 'status', '', '1'],
    ],
    [null, null, null, '0', null, null, '0', 'postgres', 'true', '15000', String(4 * 1024 ** 2), 'r', 'postgres', null, 'false'],
    [['reader', 'SELECT', 'false']])

  it('splits in one transaction that keeps every name, and rolls back on any failure', () => {
    const plan = pgPtDialect.convert(orders, blankSpec({ method: 'range', column: 'created_at', columnType: 'timestamp with time zone', from: '2026-11-01', count: 1, before: true, after: true }), facts)
    expect(plan.refusal).toBeUndefined()
    expect(plan.undo).toEqual(['ROLLBACK;'])
    expect(sqls(plan)).toEqual([
      'BEGIN;',
      "SET LOCAL lock_timeout = '5s';",
      'ALTER TABLE app.orders RENAME TO orders_unpartitioned;',
      'ALTER INDEX app.orders_note_uq RENAME TO orders_note_uq_unpartitioned;',
      'ALTER INDEX app.orders_pkey RENAME TO orders_pkey_unpartitioned;',
      'ALTER INDEX app.orders_status_idx RENAME TO orders_status_idx_unpartitioned;',
      'CREATE TABLE app.orders (LIKE app.orders_unpartitioned INCLUDING DEFAULTS INCLUDING CONSTRAINTS INCLUDING GENERATED INCLUDING IDENTITY INCLUDING STORAGE INCLUDING COMMENTS) PARTITION BY RANGE (created_at);',
      "CREATE TABLE app.orders_before PARTITION OF app.orders FOR VALUES FROM (MINVALUE) TO ('2026-11-01');",
      "CREATE TABLE app.orders_2026_11 PARTITION OF app.orders FOR VALUES FROM ('2026-11-01') TO ('2026-12-01');",
      'CREATE TABLE app.orders_default PARTITION OF app.orders DEFAULT;',
      'INSERT INTO app.orders (id, created_at) SELECT id, created_at FROM app.orders_unpartitioned;',
      'CREATE UNIQUE INDEX orders_note_uq ON app.orders USING btree (note, created_at);',
      'ALTER TABLE app.orders ADD CONSTRAINT orders_pkey PRIMARY KEY (id, created_at);',
      "CREATE INDEX orders_status_idx ON app.orders USING btree (status) WHERE (status <> 'done'::text);",
      'ALTER SEQUENCE app.orders_id_seq OWNED BY app.orders.id;',
      'GRANT SELECT ON app.orders TO reader;',
      'COMMIT;',
    ])
    expect(plan.warnings!.join(' ')).toMatch(/orders_note_uq, orders_pkey will be unique on created_at too/)
  })

  it('refuses what a copy would leave pointing at the old table', () => {
    const f = pgFacts(orders, [], [], ['app.refs (refs_r_fkey)', 'app.v_orders', null, '0', null, null, '0', 'postgres', 'true', '0', '0', 'r', 'postgres', null, 'false'], [])
    const plan = pgPtDialect.convert(orders, blankSpec({ column: 'created_at', columnType: 'date' }), f)
    expect(plan.steps).toEqual([])
    expect(plan.refusal).toMatch(/Foreign keys in other tables point at orders/)
    expect(plan.refusal).toMatch(/app\.v_orders reads orders/)
    // Without permission to widen the keys, a key that lacks the column stops it.
    expect(pgPtDialect.convert(orders, blankSpec({ column: 'created_at', columnType: 'date', extendKeys: false }), facts).refusal).toMatch(/must include created_at/)
  })

  it('moves index definitions and names without colliding', () => {
    expect(extendFirstList('PRIMARY KEY (id)', 'day')).toBe('PRIMARY KEY (id, day)')
    expect(moveIndexDef('CREATE INDEX "Weird" ON ONLY app.t USING gin (doc)', 'app.t2')).toBe('CREATE INDEX ON app.t2 USING gin (doc)')
    expect(oldIndexName('x'.repeat(60), 3)).toBe(`${'x'.repeat(40)}_3_unpartitioned`)
  })
})

describe('MySQL and MariaDB', () => {
  const r = analyzeMy(fx.my.rows as Row[], fx.my.columns as Row[], fx.my.version, NOW)
  const events = r.tables.find((t) => t.name === 'fx_events')!
  const hits = r.tables.find((t) => t.name === 'fx_hits')!
  const my = myPtDialect(false)

  it('reads RANGE COLUMNS with MAXVALUE, and KEY', () => {
    expect(r.mariadb).toBe(false)
    expect(events.columns).toEqual(['at'])
    expect(events.partitions.map((p) => [p.name, p.from, p.to, !!p.catchAll])).toEqual([
      ['p_before', undefined, '2026-11-01', false], ['p2026_11', '2026-11-01', '2026-12-01', false], ['p_max', '2026-12-01', undefined, true],
    ])
    expect(hits.method).toBe('key')
  })

  it('adds ranges by splitting the MAXVALUE partition, and buckets by rewriting', () => {
    expect(sqls(my.addRanges!(events, ranges('2026-12-01', 1, 'month')))).toEqual([
      "ALTER TABLE `fx_events` REORGANIZE PARTITION `p_max` INTO (\n  PARTITION `p2026_12` VALUES LESS THAN ('2027-01-01'),\n  PARTITION `p_max` VALUES LESS THAN (MAXVALUE)\n);",
    ])
    expect(sqls(my.addBuckets!(hits, -1))).toEqual(['ALTER TABLE `fx_hits` COALESCE PARTITION 1;'])
    expect(my.addCatchAll!(r.tables.find((t) => t.name === 'fx_events')!).refusal).toMatch(/already has one/)
  })

  const t: PtTable = { key: 'orders', name: 'orders', partitions: [] }
  const f = myFacts(t, [['id', 'bigint', 'NO'], ['created_at', 'datetime', 'NO']], [['PRIMARY', '0', 'id', 'BTREE', ''], ['email_uq', '0', 'email', 'BTREE', '20']], [], ['InnoDB', '5000', '409600'])

  it('widens the keys in the same ALTER TABLE, keeping a prefix as it is', () => {
    const plan = my.convert(t, blankSpec({ method: 'range', column: 'created_at', columnType: 'datetime', from: '2026-11-01', count: 1, before: false, after: true }), f)
    expect(sqls(plan)).toEqual([
      'ALTER TABLE `orders` DROP PRIMARY KEY, ADD PRIMARY KEY (`id`, `created_at`),\n  DROP INDEX `email_uq`, ADD UNIQUE KEY `email_uq` (`email`(20), `created_at`)\nPARTITION BY RANGE COLUMNS (`created_at`) (\n  PARTITION `p2026_11` VALUES LESS THAN (\'2026-12-01\'),\n  PARTITION `p_max` VALUES LESS THAN (MAXVALUE)\n);',
    ])
    expect(my.convert(t, blankSpec({ column: 'created_at', columnType: 'datetime', extendKeys: false }), f).refusal).toMatch(/must include created_at/)
  })

  it('refuses what MySQL cannot partition, before anything runs', () => {
    const bad = myFacts(t, [], [['ft', '1', 'body', 'FULLTEXT', '']], [['fk_child', 'child', 'orders']], ['InnoDB', '0', '0'])
    expect(bad.refusals.join(' ')).toMatch(/foreign keys.*FULLTEXT/s)
    expect(my.convert(t, blankSpec({ column: 'at', columnType: 'timestamp' }), f).refusal).toMatch(/UNIX_TIMESTAMP/)
    // MySQL has no DEFAULT list partition; MariaDB has.
    expect(my.listDefault).toBe(false)
    expect(myPtDialect(true).listDefault).toBe(true)
  })
})

describe('SQL Server', () => {
  const r = analyzeMs(fx.ms.tables as Row[], fx.ms.partitions as Row[], fx.ms.bounds as Row[], NOW)
  const t = r.tables[0]!

  it('reads the function, scheme and boundaries as ISO dates', () => {
    expect([t.fn, t.scheme, t.rangeRight, t.columns]).toEqual(['pf_fx', 'ps_fx', true, ['at']])
    expect(t.partitions.map((p) => p.bound)).toEqual(['< 2026-11-01', '≥ 2026-11-01 and < 2026-12-01', '≥ 2026-12-01'])
    expect(t.partitions.map((p) => p.rows)).toEqual([1, 2, 0])
  })

  it('adds a boundary with NEXT USED, and refuses to empty one partition while an index is not aligned', () => {
    expect(sqls(msPtDialect.addRanges!(t, ranges('2026-12-01', 1, 'month')))).toEqual([
      'ALTER PARTITION SCHEME [ps_fx] NEXT USED [PRIMARY];', "ALTER PARTITION FUNCTION [pf_fx]() SPLIT RANGE (N'2027-01-01');",
    ])
    expect(msPtDialect.partitionActions({ ...t, unaligned: ['ix_status'] }, t.partitions[1]!)[0]!.plan.refusal).toMatch(/ix_status is not/)
    expect(sqls(msPtDialect.partitionActions(t, t.partitions[1]!)[0]!.plan)).toEqual(['TRUNCATE TABLE [dbo].[fx] WITH (PARTITIONS (2));'])
  })

  it('rebuilds the primary key with the column on the scheme, in one transaction', () => {
    const o: PtTable = { key: 'dbo.orders', schema: 'dbo', name: 'orders', partitions: [] }
    const f = msFacts(o, [['id', 'int', '1', '0'], ['at', 'date', '1', '0']], [['PK_orders', '1', '1', '1', 'id']], ['10', '8192'], ['pf_orders_at'])
    const plan = msPtDialect.convert(o, blankSpec({ column: 'at', columnType: 'date', from: '2026-11-01', count: 1 }), f)
    expect(sqls(plan)).toEqual([
      'BEGIN TRANSACTION;',
      "CREATE PARTITION FUNCTION [pf_orders_at_2] (date) AS RANGE RIGHT FOR VALUES (N'2026-11-01', N'2026-12-01');",
      'CREATE PARTITION SCHEME [ps_orders_at_2] AS PARTITION [pf_orders_at_2] ALL TO ([PRIMARY]);',
      'ALTER TABLE [dbo].[orders] DROP CONSTRAINT [PK_orders];\nALTER TABLE [dbo].[orders] ADD CONSTRAINT [PK_orders] PRIMARY KEY CLUSTERED ([id], [at]) ON [ps_orders_at_2]([at]);',
      'COMMIT TRANSACTION;',
    ])
    expect(plan.undo).toEqual(['IF @@TRANCOUNT > 0 ROLLBACK TRANSACTION;'])
    // A name a dropped table left behind is skipped, not collided with.
    expect(names({ name: 'orders' }, 'at', ['PF_ORDERS_AT', 'ps_orders_at_2'])).toEqual({ fn: 'pf_orders_at_3', scheme: 'ps_orders_at_3' })
  })
})

describe('ClickHouse', () => {
  const r = analyzeCh(fx.ch.tables as Row[], fx.ch.partitions as Row[], fx.ch.detached as Row[])
  const t = r.tables[0]!

  it('reads live and detached partitions', () => {
    expect(t.keyText).toBe('toYYYYMM(at)')
    expect(t.partitions.map((p) => [p.name, p.parts, !!p.detached])).toEqual([['202611', 2, false], ['202612', 1, true]])
    expect(chPtDialect.partitionActions(t, t.partitions[1]!).map((a) => a.key)).toEqual(['attach', 'drop-detached'])
    expect(chPtDialect.partitionActions(t, t.partitions[0]!).map((a) => a.key)).toEqual(['optimize', 'detach', 'drop'])
  })

  it('puts PARTITION BY where ClickHouse wants it', () => {
    expect(withPartitionBy('MergeTree ORDER BY (kind, at) SETTINGS index_granularity = 8192', 'toYYYYMM(at)')).toBe('MergeTree PARTITION BY toYYYYMM(at) ORDER BY (kind, at) SETTINGS index_granularity = 8192')
    expect(withPartitionBy('MergeTree PARTITION BY toYear(at) ORDER BY v', 'toYYYYMM(at)')).toBe('MergeTree PARTITION BY toYYYYMM(at) ORDER BY v')
    expect(chExpression(blankSpec({ column: 'n', columnType: 'UInt64', unit: 'number', step: 1e6 }))).toBe('intDiv(n, 1000000)')
  })

  const plain: PtTable = { key: 'events', name: 'events', partitions: [], engine: 'MergeTree', engineFull: 'MergeTree ORDER BY (kind, at)', rows: 10 }

  it('copies, checks the count, then swaps atomically; the table is not touched before', () => {
    const plan = chPtDialect.convert(plain, blankSpec({ column: 'at', columnType: 'DateTime', unit: 'month' }), chFacts(plain, [['at', 'DateTime', '']], '', [], 'Atomic'))
    expect(sqls(plan)).toEqual([
      "SELECT throwIf(uniq(toYYYYMM(at)) > 1000, 'PARTITION BY toYYYYMM(at) would make more than 1000 partitions: pick a coarser one') FROM events;",
      'CREATE TABLE events__partitioned AS events ENGINE = MergeTree PARTITION BY toYYYYMM(at) ORDER BY (kind, at);',
      'INSERT INTO events__partitioned SELECT * FROM events SETTINGS max_partitions_per_insert_block = 1000;',
      "SELECT throwIf((SELECT count() FROM events) != (SELECT count() FROM events__partitioned), 'rows changed during the copy: nothing was renamed');",
      'EXCHANGE TABLES events AND events__partitioned;',
      'RENAME TABLE events__partitioned TO events__unpartitioned;',
    ])
    expect(sqls(chPtDialect.convert(plain, blankSpec({ column: 'at', columnType: 'DateTime' }), chFacts(plain, [], '', [], 'Ordinary'))).at(-1)).toBe('RENAME TABLE events TO events__unpartitioned, events__partitioned TO events;')
  })

  it('names a partial copy left by a try that was stopped, instead of failing on it', () => {
    const f = chFacts(plain, [], 'app.mv', ['events__partitioned'])
    expect(f.refusals.join(' ')).toMatch(/events__partitioned is left from an earlier try/)
    expect(f.refusals.join(' ')).toMatch(/app\.mv reads the rows/)
  })
})

describe('safety around every change', () => {
  const t: PtTable = { key: 'orders', name: 'orders', partitions: [], rows: 9e6, bytes: 3 * 1024 ** 3 }

  it('bounds the lock wait on MySQL and SQL Server and puts it back, also after a failure', () => {
    const p = withLockWait('mysql', { steps: [{ title: 'x', sql: 'ALTER TABLE x;' }] })
    expect(sqls(p)).toEqual(['SET SESSION lock_wait_timeout = 5;', 'ALTER TABLE x;', 'SET SESSION lock_wait_timeout = DEFAULT;'])
    expect(p.undo).toEqual(['SET SESSION lock_wait_timeout = DEFAULT;'])
    expect(withLockWait('mssql', { steps: [{ title: 'x', sql: 'x' }], undo: ['IF @@TRANCOUNT > 0 ROLLBACK TRANSACTION;'] }).undo).toEqual(['IF @@TRANCOUNT > 0 ROLLBACK TRANSACTION;', 'SET LOCK_TIMEOUT -1;'])
    // Postgres sessions already carry a lock_timeout; a refusal stays a refusal.
    expect(sqls(withLockWait('postgres', { steps: [{ title: 'x', sql: 'x' }] }))).toEqual(['x'])
    expect(withLockWait('mysql', { steps: [], refusal: 'no' }).steps).toEqual([])
  })

  it('says a big copy may meet the statement limit, and what is left if it does', () => {
    expect(withTimeLimit('postgres', { steps: [{ title: 'x', sql: 'x' }] }, t, 60).warnings![0]).toMatch(/stops a statement after 60 s.*nothing changes/)
    expect(withTimeLimit('clickhouse', { steps: [{ title: 'x', sql: 'x' }] }, t, 60).warnings![0]).toMatch(/partial copy is left to drop/)
    expect(withTimeLimit('postgres', { steps: [{ title: 'x', sql: 'x' }] }, { bytes: 1024 }, 60).warnings).toBeUndefined()
    const d = withSafety(myPtDialect(false), 120)
    const plan = d.convert(t, blankSpec({ column: 'at', columnType: 'date' }), myFacts(t, [['at', 'date', 'NO']], [], [], ['InnoDB', '9000000', String(3 * 1024 ** 3)]))
    expect(plan.steps[0]!.sql).toBe('SET SESSION lock_wait_timeout = 5;')
    expect(plan.warnings!.at(-1)).toMatch(/after 120 s/)
  })
})

describe('suggestions', () => {
  it('scores the column named for when a row happened, used by queries', () => {
    expect(scoreColumn({ name: 'created_at', type: 'timestamptz', notNull: true, leadsIndex: true, filters: 5 }).score).toBe(9)
    expect(scoreColumn({ name: 'updated_at', type: 'timestamptz' }).score).toBe(0)
    expect(unitFor(100 * 1024 ** 3)).toBe('day')
    expect(unitFor(1024 ** 3)).toBe('month')
    expect(filterCounts(['SELECT * FROM orders WHERE created_at >= $1', 'SELECT * FROM "orders" o WHERE o.status = $1 AND created_at < $2', 'SELECT * FROM refunds WHERE created_at > $1'], 'orders', ['created_at', 'status']))
      .toEqual(new Map([['created_at', 2], ['status', 1]]))
  })

  it('suggests a big table with old rows deleted, by month, and says what it rests on', () => {
    const n = advise({
      table: 'public.events', name: 'events', rows: 80e6, bytes: 24 * 1024 ** 3, inserts: 9e6, deletes: 3e6, fullScans: 40, countingS: 30 * 86400,
      columns: [{ name: 'occurred_at', type: 'timestamp with time zone', notNull: true, leadsIndex: true, filters: 3 }, { name: 'updated_at', type: 'timestamp' }],
    }, NOW)!
    expect(n.title).toBe('Partition events by occurred_at, a month a partition')
    expect(n.spec).toMatchObject({ method: 'range', column: 'occurred_at', unit: 'month', from: '2026-12-01', before: true })
    expect(n.evidence!.join(' ')).toMatch(/3.0M rows deleted while 9.0M were inserted: old rows are being cleaned out/)
    // Small, or with nothing dated, is left alone.
    expect(advise({ table: 't', name: 't', rows: 1000, bytes: 1e6, columns: [{ name: 'at', type: 'date' }] }, NOW)).toBeNull()
    expect(advise({ table: 't', name: 't', rows: 9e7, bytes: 9e10, columns: [{ name: 'id', type: 'bigint' }] }, NOW)).toBeNull()
  })

  it('lays the ranges from the oldest row, not from today', () => {
    // A suggestion used to start at the current period, so every row already
    // in the table landed in the one partition for older rows.
    const spec = { method: 'range' as const, column: 'at', unit: 'month' as const, from: '2026-12-01', count: 4, before: true }
    expect(spanSpec(spec, '2025-03-17 10:00:00+00', '2026-12-06 23:59:59+00')).toMatchObject({ unit: 'month', from: '2025-03-01', count: 22 + 3 })
    // Too many ranges for the unit: the next coarser one.
    expect(spanSpec({ ...spec, unit: 'day' }, '2020-01-01', '2026-12-06')).toMatchObject({ unit: 'week', from: '2019-12-30' })
    // Nothing read, or an empty table: left as it was.
    expect(spanSpec(spec, null, null)).toBe(spec)
  })
})

describe('MongoDB', () => {
  it('reads the deployment and its time series collections from MongoDB 8.0 answers', () => {
    expect(topologyOf({ msg: 'isdbgrid' })).toBe('sharded')
    expect(topologyOf({ setName: 'rs0' })).toBe('replica-set')
    expect(topologyOf({ isWritablePrimary: true })).toBe('standalone')
    expect(seriesOf([
      { name: 'metrics', type: 'timeseries', options: { timeseries: { timeField: 'ts', metaField: 'host', granularity: 'minutes', bucketMaxSpanSeconds: 86400 }, expireAfterSeconds: { $numberLong: '2592000' } } },
      { name: 'readings', type: 'collection', options: {} },
    ])).toEqual([{ name: 'metrics', timeField: 'ts', metaField: 'host', granularity: 'minutes', bucketSpanS: 86400, expireS: 2592000 }])
    expect(outMakesSeries('7.0.2')).toBe(false)
    expect(outMakesSeries('8.0.4')).toBe(true)
  })

  it('copies into a new time series with $out, and never over a collection in use', () => {
    expect(copyToSeries('app', 'readings', { name: 'readings_series', timeField: 'at', metaField: 'sensor', granularity: 'minutes', keepDays: 90 }, ['readings'])).toEqual({
      problem: '',
      steps: [
        'db.readings.aggregate([{ $out: { db: "app", coll: "readings_series", timeseries: { timeField: "at", metaField: "sensor", granularity: "minutes" } } }])',
        'db.runCommand({ collMod: "readings_series", expireAfterSeconds: 7776000 })',
      ],
    })
    expect(copyToSeries('app', 'readings', { name: 'metrics', timeField: 'at', metaField: '', granularity: '', keepDays: '' }, ['readings', 'metrics']).problem).toMatch(/would replace it/)
    expect(copyToSeries('app', 'readings', { name: 'x', timeField: 'at', metaField: 'at', granularity: '', keepDays: '' }, []).problem).toMatch(/cannot be the time field/)
  })

  it('writes the shard command for an admin, warning about a key that only grows', () => {
    expect(shardLine('app', 'orders', { fields: ['customer_id'], hashed: true })).toEqual({ line: 'sh.shardCollection("app.orders", { customer_id: "hashed" })', warning: '' })
    expect(shardLine('app', 'orders', { fields: ['created_at'], hashed: false }).warning).toMatch(/every insert to the last shard/)
  })

  it('suggests a time series for a big collection with a date, in documents', () => {
    const [n] = mongoAdvice([{ name: 'readings', count: 30e6, bytes: 3 * 1024 ** 3, sample: { _id: { $oid: '0' }, at: { $date: '2026-01-01T00:00:00Z' }, v: 1 } }], NOW)
    expect(n!.title).toBe('Make readings a time series on at')
    expect(n!.evidence![0]).toBe('3.0 GB, 30.0M documents.')
  })
})
