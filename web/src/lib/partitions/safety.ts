/*
What every change on the Partitions page runs inside, on top of what each
dialect writes.

A change that alters a table takes its strongest lock, and while it waits
for that lock every other query on the table queues behind it. Postgres
sessions already give up after Argus’s lock_timeout (10 s, and 5 s inside a split). MySQL's
lock_wait_timeout is a year by default and SQL Server waits for ever, so on
those a change sets a 5 s wait first and puts the default back after,
whether it worked or not: a long transaction elsewhere then costs the change
a refusal, not the database an outage.

A split is one statement that copies the table, and the session stops any
statement after the database's time limit. On a table big enough to reach
it the plan says so, and what is left then.
*/

import type { PtDialect } from '~/lib/partitions/dialect'
import { sizePhrase, type Plan, type PtEngine } from '~/lib/partitions/model'

export const LOCK_WAIT_S = 5

const LOCK: Partial<Record<PtEngine, { set: string; reset: string }>> = {
  mysql: { set: `SET SESSION lock_wait_timeout = ${LOCK_WAIT_S};`, reset: 'SET SESSION lock_wait_timeout = DEFAULT;' },
  mssql: { set: `SET LOCK_TIMEOUT ${LOCK_WAIT_S * 1000};`, reset: 'SET LOCK_TIMEOUT -1;' },
}

/** A plan with the engine's bounded lock wait around it, and the reset in its undo. */
export function withLockWait(engine: PtEngine, plan: Plan): Plan {
  const l = LOCK[engine]
  if (!l || plan.refusal || !plan.steps.length) return plan
  return {
    ...plan,
    steps: [
      { title: `Wait at most ${LOCK_WAIT_S} s for the table’s lock, so other queries are never held up longer`, sql: l.set },
      ...plan.steps,
      { title: 'Put the lock wait back', sql: l.reset },
    ],
    undo: [...(plan.undo ?? []), l.reset],
  }
}

const ROLLBACK: Record<PtEngine, string> = {
  postgres: 'Postgres stops it and rolls everything back: nothing changes.',
  mysql: 'it is stopped and rolled back: nothing changes.',
  mssql: 'SQL Server stops it and rolls everything back: nothing changes.',
  clickhouse: 'ClickHouse stops it before anything is swapped: the table is as it was, and the partial copy is left to drop.',
}

/** Smallest table whose copy is worth a word about the time limit. */
export const SLOW_COPY = 256 * 1024 ** 2

export function withTimeLimit(engine: PtEngine, plan: Plan, t: { rows?: number; bytes?: number }, limitS: number): Plan {
  if (plan.refusal || (t.bytes ?? 0) < SLOW_COPY) return plan
  return {
    ...plan,
    warnings: [...(plan.warnings ?? []), `The copy of ${sizePhrase(t)} runs as one statement, and this database stops a statement after ${limitS} s. If it takes longer, ${ROLLBACK[engine]} Raise the statement limit in the database’s safety settings for the change, and set it back after.`],
  }
}

/** The dialect as the page uses it: every plan with a bounded lock wait, a split with its time limit said. */
export function withSafety(d: PtDialect, limitS: number): PtDialect {
  const e = d.engine
  const w = (p: Plan) => withLockWait(e, p)
  return {
    ...d,
    ...(d.addRanges ? { addRanges: (t, rs) => w(d.addRanges!(t, rs)) } : {}),
    ...(d.addList ? { addList: (t, n, v) => w(d.addList!(t, n, v)) } : {}),
    ...(d.addCatchAll ? { addCatchAll: (t) => w(d.addCatchAll!(t)) } : {}),
    ...(d.addBuckets ? { addBuckets: (t, n) => w(d.addBuckets!(t, n)) } : {}),
    partitionActions: (t, p) => d.partitionActions(t, p).map((a) => ({ ...a, plan: w(a.plan) })),
    tableActions: (t) => d.tableActions(t).map((a) => ({ ...a, plan: w(a.plan) })),
    convert: (t, s, f) => w(withTimeLimit(e, d.convert(t, s, f), t, limitS)),
    create: (schema, name, cols, s, extra) => w(d.create(schema, name, cols, s, extra)),
  }
}
