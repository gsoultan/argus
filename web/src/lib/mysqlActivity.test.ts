import { describe, expect, it } from 'vitest'
import { endWords, headBlockers, secs, summarize, type MySQLThread } from '~/lib/mysqlActivity'

const t = (over: Partial<MySQLThread>): MySQLThread => ({ id: 1, user: 'app', command: 'Sleep', timeS: 0, ...over })

describe('mysql activity', () => {
  it('finds the head of a chain, not a thread that is itself waiting', () => {
    const threads = [
      t({ id: 10, trxS: 30 }),
      t({ id: 11, command: 'Query', blockedBy: [10] }),
      t({ id: 12, command: 'Query', blockedBy: [11] }),
    ]
    expect([...headBlockers(threads)]).toEqual([10])
  })

  it('counts an idle thread with a transaction open apart from one running', () => {
    const s = summarize({ threads: [
      t({ id: 1, trxS: 40 }),
      t({ id: 2, command: 'Query', trxS: 2, blockedBy: [1], timeS: 12 }),
      t({ id: 3, command: 'Query', blockedBy: [1], timeS: 3 }),
      t({ id: 4 }),
    ] })
    expect(s).toEqual({ threads: 4, running: 2, idleInTransaction: 1, blocked: 2, longestWaitS: 12 })
  })

  it('says a transaction is rolled back when the connection ends', () => {
    expect(endWords(t({ host: '10.0.0.5:51234', trxS: 125, trxRows: 4000 })))
      .toBe('app from 10.0.0.5. The connection is closed. Its transaction, open for 2 min 5 s with 4,000 rows locked, is rolled back, which can take about as long as the work it undoes.')
    expect(endWords(t({ host: 'localhost' }))).toBe('app from localhost. The connection is closed.')
  })

  it('writes seconds the way the panel shows them', () => {
    expect([secs(0), secs(45), secs(185), secs(7800)]).toEqual(['', '45 s', '3 min 5 s', '2 h 10 min'])
  })
})
