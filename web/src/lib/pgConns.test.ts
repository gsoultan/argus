import { describe, expect, it } from 'vitest'
import {
  durationWords, full, groupBackends, idleFor, isFullRefusal, nearlyFull, ordinary, reserveCeiling, reserveDoneWords, reserveState,
  versionWords, type PGBackend, type PGConns,
} from '~/lib/pgConns'

const conns = (o: Partial<PGConns> = {}): PGConns => ({
  versionNum: 160004, max: 100, superuserReserved: 3, reserved: 0, inUse: 10, reservedNext: 0, backends: [], ...o,
})
const b = (o: Partial<PGBackend>): PGBackend => ({ key: '1@1', pid: 1, role: 'app', stateS: 0, ageS: 0, ...o })

describe('a Postgres server’s connections', () => {
  // Same lines as the agent's PGConnCount and the watch's alert.
  it('counts what ordinary roles may open, and calls nine in ten nearly full', () => {
    const c = conns({ reserved: 5 })
    expect(ordinary(c)).toBe(92)
    expect(nearlyFull({ ...c, inUse: 82 })).toBe(false)
    expect(nearlyFull({ ...c, inUse: 83 })).toBe(true)
    expect(full({ ...c, inUse: 92 })).toBe(true)
  })
  // The refusal used to read "pg_hba.conf must let it in"; a full server is
  // known by its code, not by those words.
  it('knows a refusal for want of a slot by its code', () => {
    expect(isFullRefusal('the agent on db-01 refused the session: Postgres on this server has no connections left for ana (SQLSTATE 53300): …')).toBe(true)
    expect(isFullRefusal('could not sign in to Postgres as ana: password authentication failed (SQLSTATE 28P01)')).toBe(false)
    expect(isFullRefusal(null)).toBe(false)
  })
  it('says where keeping slots for Argus stands', () => {
    expect(reserveState(conns({ versionNum: 150008 }))).toBe('old')
    expect(reserveState(conns())).toBe('offer')
    expect(reserveState(conns({ argusReserved: true, reservedNext: 3, pendingRestart: true }))).toBe('waiting')
    expect(reserveState(conns({ argusReserved: true, reserved: 3, reservedNext: 3 }))).toBe('kept')
    // Slots kept, but not for argus_people: still an offer.
    expect(reserveState(conns({ reserved: 3, reservedNext: 3 }))).toBe('offer')
  })
  it('never offers more than leaves the applications ten', () => {
    expect(reserveCeiling(conns())).toBe(20)
    expect(reserveCeiling(conns({ max: 20 }))).toBe(7)
    expect(reserveCeiling(conns({ max: 10 }))).toBe(0)
  })
  it('picks idle connections, never a superuser’s', () => {
    const bs = [
      b({ key: 'a', state: 'idle', stateS: 700 }),
      b({ key: 'b', state: 'idle in transaction', stateS: 4000 }),
      b({ key: 'c', state: 'active', stateS: 9000 }),
      b({ key: 'd', state: 'idle', stateS: 9000, superuser: true }),
      b({ key: 'e', state: 'idle', stateS: 30 }),
    ]
    expect(idleFor(bs, 600)).toEqual(['a', 'b'])
    expect(idleFor(bs, 3600)).toEqual(['b'])
    const g = groupBackends([...bs, b({ key: 'f', role: 'etl', app: 'airflow', state: 'idle' })])
    expect(g[0]).toMatchObject({ role: 'app', count: 5, idle: 3, idleInTx: 1, longestS: 9000 })
    expect(g[1]).toMatchObject({ role: 'etl', app: 'airflow', count: 1 })
  })
  it('says when the kept slots start working', () => {
    expect(reserveDoneWords(conns({ reserved: 3, argusReserved: true, restarted: true }), 3).text).toContain('3 slots are kept for Argus now')
    expect(reserveDoneWords(conns({ reservedNext: 3, pendingRestart: true }), 3).text).toContain('from Postgres’s next restart')
    expect(reserveDoneWords(conns({ restartError: 'unit failed' }), 3).ok).toBe(false)
  })
  it('words', () => {
    expect(versionWords(160004)).toBe('16.4')
    expect(versionWords(90624)).toBe('9.6')
    expect(durationWords(45)).toBe('45s')
    expect(durationWords(3900)).toBe('1h 5m')
    expect(durationWords(2 * 86400 + 4 * 3600)).toBe('2d 4h')
  })
})
