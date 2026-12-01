import { describe, expect, it } from 'vitest'
import { commonNotes, explainUnused, unusedChecks, type Ix, type IxReport, type IxTable } from '~/lib/indexes/model'
import { pgDrop, pgUnusedFacts } from '~/lib/indexes/postgres'
import { myUnusedFacts } from '~/lib/indexes/mysql'
import { analyzeMsIndexes } from '~/lib/indexes/mssql'

/*
A read counter of zero only says no query here used the index while it was
counting. Before, the page stopped there: "never read" and a DROP. These
tests name the ways an index reads zero and still matters, which the
analysis under a never-read note now checks before it calls one safe.
*/

const ix = (name: string, cols: string[], extra: Partial<Ix> = {}): Ix => ({ name, columns: cols.map((c) => ({ name: c })), reads: 0, writes: 10, bytes: 8192, ...extra })
const orders = (indexes: Ix[]): IxTable => ({ key: 'public.orders', schema: 'public', name: 'orders', indexes })
const DAY = 86400
const tones = (c: { tone: string }[]) => c.map((x) => x.tone)

describe('why a never-read index may still be needed', () => {
  it('says how long reads were counted, and the badge says it too', () => {
    const t = orders([ix('orders_note_idx', ['note'])])
    const [n] = commonNotes([t], { drop: pgDrop }, 41 * DAY)
    expect(n!.badge).toBe('never read in 41 days')
    expect(unusedChecks(t, t.indexes[0]!, { countingS: 41 * DAY }).checks[0]).toEqual({ tone: 'ok', text: expect.stringContaining('41 days, long enough') })
    // Twelve days is enough to flag it, not enough to have seen a monthly job.
    const short = unusedChecks(t, t.indexes[0]!, { countingS: 12 * DAY })
    expect(short.checks[0]!.tone).toBe('warn')
    expect(short.verdict.safe).toBe(false)
  })

  it('warns when a foreign key relies on it and no other index serves the key', () => {
    const t = orders([ix('orders_customer_idx', ['customer_id'])])
    const fk = { foreignKeys: [{ table: 'public.orders', name: 'orders_customer_fk', columns: ['customer_id'] }], countingS: 60 * DAY }
    const r = unusedChecks(t, t.indexes[0]!, fk)
    expect(r.checks.find((c) => c.text.includes('orders_customer_fk'))!.tone).toBe('warn')
    expect(r.verdict).toEqual({ safe: false, text: 'Check the point marked before dropping it.' })
    // A longer index leading with the same column serves the key instead.
    const t2 = orders([ix('orders_customer_idx', ['customer_id']), ix('orders_customer_date_idx', ['customer_id', 'created_at'], { reads: 9 })])
    expect(unusedChecks(t2, t2.indexes[0]!, fk).checks).toContainEqual({ tone: 'ok', text: 'No foreign key relies on it.' })
  })

  it('says MySQL refuses the drop while a foreign key needs the index', () => {
    const t: IxTable = { key: 'orders', name: 'orders', indexes: [ix('customer_id', ['customer_id'])] }
    const f = myUnusedFacts([['orders', 'orders_ibfk_1', 'customer_id']], null)
    expect(unusedChecks(t, t.indexes[0]!, { ...f, countingS: 60 * DAY }).checks.find((c) => c.tone === 'warn')!.text).toContain('will refuse the drop')
  })

  it('counts recorded statements on its first column, only on its own table', () => {
    const t = orders([ix('orders_status_idx', ['status'])])
    const statements = [
      { text: 'SELECT * FROM orders WHERE status = $1', calls: 900 },
      { text: 'SELECT * FROM shipments WHERE status = $1', calls: 50 },
      { text: 'SELECT order_status FROM orders', calls: 5 },
    ]
    const c = unusedChecks(t, t.indexes[0]!, { countingS: 60 * DAY, statements }).checks.find((x) => x.text.includes('recorded'))!
    expect(c.text).toMatch(/^1 recorded statement uses status on orders and chose another index or a scan/)
    expect(unusedChecks(t, t.indexes[0]!, { countingS: 60 * DAY, statements: [] }).checks).toContainEqual({ tone: 'ok', text: 'No recorded statement filters on status, so nothing is even asking for it.' })
  })

  it('warns that standbys count their own reads, and that a standby’s counts are not the primary’s', () => {
    const t = orders([ix('orders_note_idx', ['note'])])
    const i = t.indexes[0]!
    expect(unusedChecks(t, i, { countingS: 60 * DAY, replicas: 2, replicaWord: 'standby' }).checks.find((c) => c.tone === 'warn')!.text).toMatch(/^2 standbys read a copy/)
    expect(unusedChecks(t, i, { countingS: 60 * DAY, replicas: 0, replicaWord: 'standby' }).checks).toContainEqual({ tone: 'ok', text: 'No standbys read from a copy, so these counts are every read.' })
    expect(unusedChecks(t, i, { countingS: 60 * DAY, isReplica: true }).checks.some((c) => c.tone === 'warn' && c.text.includes('Check the primary'))).toBe(true)
  })

  it('calls it safe only when every check passed, and leaves out what it could not read', () => {
    const t = orders([ix('orders_note_idx', ['note'], { def: 'CREATE INDEX orders_note_idx ON public.orders USING btree (note)' })])
    const r = unusedChecks(t, t.indexes[0]!, { countingS: 60 * DAY, replicas: 0, foreignKeys: [], statements: [] }, pgDrop(t, t.indexes[0]!))
    expect(tones(r.checks)).toEqual(['ok', 'info', 'ok', 'ok', 'ok', 'ok'])
    expect(r.verdict.safe).toBe(true)
    // Nothing known about foreign keys, statements or standbys: those checks are absent, not guessed.
    expect(unusedChecks(t, t.indexes[0]!, { countingS: 60 * DAY }).checks.map((c) => c.text).join(' ')).not.toMatch(/foreign key|recorded|standby/i)
  })

  it('adds the analysis to never-read notes only, and Postgres’s facts leave out a read that failed', () => {
    const t = orders([ix('orders_note_idx', ['note']), ix('orders_a', ['a'], { reads: 5 }), ix('orders_a2', ['a'], { reads: 1 })])
    const r: IxReport = { engine: 'postgres', tables: [t], countingS: 60 * DAY, notes: commonNotes([t], { drop: pgDrop }, 60 * DAY) }
    const out = explainUnused(r, pgUnusedFacts({ rows: [] }, { rows: [['false', '0']] }, { rows: [], error: { error: 'relation "pg_stat_statements" does not exist' } }))
    expect(out.notes.find((n) => n.id.startsWith('unused:'))!.checks!.map((c) => c.text)).toContain('No standbys read from a copy, so these counts are every read.')
    expect(out.notes.find((n) => n.id.startsWith('dup:'))!.checks).toBeUndefined()
    expect(out.notes.find((n) => n.id.startsWith('unused:'))!.checks!.some((c) => c.text.includes('recorded'))).toBe(false)
  })

  it('on SQL Server, says the counts run since the server started and badges the row', () => {
    const r = analyzeMsIndexes({ indexes: [{ schema: 'dbo', table: 'orders', name: 'IX_old', type: 'nonclustered', pages: 10, fragmentation: 0, seeks: 0, scans: 0, lookups: 0, updates: 500, keys: ['[region]'] }], statistics: [], missing: [] })
    const n = r.notes.find((x) => x.id.startsWith('unused:'))!
    expect(n.badge).toBe('written, never read')
    expect(n.checks![0]!.text).toContain('since SQL Server started')
  })
})
