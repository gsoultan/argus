import { beforeEach, describe, expect, it } from 'vitest'
import {
  durationsOf, estimate, etaText, expectFromRuns, keyOf, leftWords, recall, remember, scaledExpect, typical,
} from '~/lib/eta'
import { backupEta, restoreExpect, testExpect } from '~/lib/backupEta'
import { runExpect } from '~/lib/runEta'
import { agentUpdateExpect } from '~/lib/agentEta'
import { expectFor, learnFrom } from '~/components/DatabaseWorkspace'
import type { BackupTest, BackupsView, DatabaseBackup, DatabaseRestore } from '~/types/domain'
import type { AgentFleetRow, PackageRun } from '~/lib/live'

/**
 * Every running task in the console says how long it has left the same way.
 * Before this, only file transfers did; a backup showed a percentage scaled
 * to the last one, and everything else (a SQL statement, a restore, an
 * update run, a release upgrade) showed a spinner and nothing about when it
 * would end.
 */

const MIN = 60_000

describe('estimate', () => {
  it('uses the rate so far once enough is done', () => {
    const e = estimate({ elapsedMs: 2 * MIN, fraction: 0.5 })
    expect(e).toMatchObject({ kind: 'left', ms: 2 * MIN })
    expect(etaText(e)).toBe('about 2 min left')
  })
  it('does not trust a rate from a sliver of progress', () => {
    expect(estimate({ elapsedMs: 10_000, fraction: 0.01 }).kind).toBe('estimating')
    expect(estimate({ elapsedMs: 1000, fraction: 0.5 }).kind).toBe('estimating')
  })
  it('leans on earlier runs while the rate is young', () => {
    // 5% done in 1 min says 19 min left; earlier runs say 5 min in all.
    const e = estimate({ elapsedMs: MIN, fraction: 0.05, expectedMs: 5 * MIN })
    expect(e.kind).toBe('left')
    const ms = (e as { ms: number }).ms
    expect(ms).toBeGreaterThan(4 * MIN)
    expect(ms).toBeLessThan(19 * MIN)
  })
  it('counts down from what earlier runs took', () => {
    expect(estimate({ elapsedMs: MIN, expectedMs: 4 * MIN })).toMatchObject({ kind: 'left', ms: 3 * MIN })
  })
  it('says longer than usual rather than counting below zero', () => {
    const e = estimate({ elapsedMs: 10 * MIN, expectedMs: 4 * MIN })
    expect(e.kind).toBe('over')
    expect(etaText(e)).toBe('longer than usual (about 4 min)')
  })
  it('says it has no estimate when there is nothing to go by, and why', () => {
    const e = estimate({ elapsedMs: MIN, unknown: 'first backup' })
    expect(e).toEqual({ kind: 'unknown', basis: 'first backup' })
    expect(etaText(e)).toBe('no estimate yet')
  })
})

describe('leftWords', () => {
  it.each([
    [3000, 'a few seconds left'],
    [45_000, 'under a minute left'],
    [61_000, 'about 2 min left'],
    [59 * MIN, 'about 59 min left'],
    [62 * MIN, 'about 1 h 5 min left'],
    [200 * MIN, 'about 3 h 30 min left'],
  ])('%i ms is %s', (ms, words) => expect(leftWords(ms)).toBe(words))
})

describe('typical and scaled', () => {
  it('takes the middle, which one slow run does not drag', () => {
    expect(typical([60, 120, 6000])).toBe(120)
    expect(typical([])).toBeNull()
  })
  it('scales earlier runs by size', () => {
    // 1 ms per byte before; this one is twice the size.
    expect(scaledExpect([{ ms: 1000, size: 1000 }, { ms: 3000, size: 3000 }], 2000)).toBe(2000)
    expect(scaledExpect([{ ms: 1000 }], 2000)).toBe(1000)
  })
  it('reads durations from start and end times, newest first', () => {
    const runs = [
      { s: '2026-11-01T00:00:00Z', e: '2026-11-01T00:01:00Z' },
      { s: '2026-11-02T00:00:00Z', e: '2026-11-02T00:03:00Z' },
      { s: '2026-11-03T00:00:00Z', e: null },
    ]
    expect(durationsOf(runs, (r) => r.s, (r) => r.e)).toEqual([3 * MIN, MIN])
  })
  it('expects a run from the same server\'s finished runs only', () => {
    const r = (id: string, state: string, mins: number) =>
      ({ id, state, startedAt: '2026-11-01T00:00:00Z', finishedAt: new Date(Date.parse('2026-11-01T00:00:00Z') + mins * MIN).toISOString() })
    const now = { id: 'now', state: 'running', startedAt: '2026-11-02T00:00:00Z', finishedAt: null }
    expect(expectFromRuns(now, [now, r('a', 'done', 2), r('b', 'failed', 90), r('c', 'done', 4)])).toBe(3 * MIN)
  })
})

describe('what the browser learns', () => {
  beforeEach(() => window.localStorage.clear())
  it('keys by a hash, never the text that ran', () => {
    remember(keyOf('db', 'sql', 'SELECT secret FROM vault'), 1500)
    expect(window.localStorage.getItem('argus-durations')).not.toContain('secret')
    expect(recall(keyOf('db', 'sql', 'SELECT  secret\nFROM vault'))).toEqual([1500])
  })
  it('keeps the last five per key', () => {
    for (let i = 1; i <= 7; i++) remember('k', i)
    expect(recall('k')).toEqual([7, 6, 5, 4, 3])
  })
  it('expects a statement from its own last runs, then a TRUNCATE from Trash\'s rate', () => {
    expect(expectFor('db1', 'SELECT 1')).toBeNull()
    learnFrom('db1', 'SELECT 1', 800)
    expect(expectFor('db1', 'SELECT 1')).toBe(800)
    // Trash copied 100 MB in 10 s here before: 300 MB should take 30 s.
    learnFrom('db1', 'TRUNCATE a, b', 10_000, 100 * 1024 * 1024)
    expect(expectFor('db1', 'TRUNCATE c, d, e', 300 * 1024 * 1024)).toBeCloseTo(30_000, -1)
    // Another database learned nothing.
    expect(expectFor('db2', 'TRUNCATE c, d, e', 300 * 1024 * 1024)).toBeNull()
  })
})

const at = (mins: number) => new Date(Date.parse('2026-11-01T00:00:00Z') + mins * MIN).toISOString()
const backup = (id: string, state: DatabaseBackup['state'], bytes: number, start: number, end?: number) =>
  ({ id, state, bytes, startedAt: at(start), finishedAt: end === undefined ? undefined : at(end) }) as DatabaseBackup
const view = (v: Partial<BackupsView>) => ({ backups: [], restores: [], tests: [], running: null, ...v }) as BackupsView

describe('backups', () => {
  it('measures a running backup against the newest finished one', () => {
    // An old slow one, and the newest, which is faster: the newest is the guide.
    const v = view({ backups: [backup('old', 'done', 1000, 0, 30), backup('new', 'done', 1000, 100, 104)] })
    const running = backup('run', 'running', 250, 200)
    expect(backupEta(v, running)).toEqual({ fraction: 0.25, expectedMs: 4 * MIN })
  })
  it('has no estimate for a first backup', () => {
    expect(backupEta(view({}), backup('run', 'running', 10, 0))).toEqual({ fraction: null, expectedMs: null })
  })
  it('expects a restore from a test restore of the same backup first', () => {
    const v = view({
      backups: [backup('b1', 'done', 1000, 0, 2)],
      tests: [{ id: 't', backupId: 'b1', restoreMs: 90_000, state: 'passed', startedAt: at(10), finishedAt: at(12) } as BackupTest],
    })
    expect(restoreExpect(v, { id: 'r', backupId: 'b1', backupBytes: 1000 } as DatabaseRestore)).toBe(90_000)
  })
  it('scales earlier test restores by the size of the backup', () => {
    const v = view({
      backups: [backup('b1', 'done', 1000, 0, 2), backup('b2', 'done', 4000, 5, 9)],
      tests: [{ id: 't', backupId: 'b1', restoreMs: 60_000, state: 'passed', startedAt: at(10), finishedAt: at(11) } as BackupTest],
    })
    expect(restoreExpect(v, { id: 'r', backupId: 'b2', backupBytes: 4000 } as DatabaseRestore)).toBe(240_000)
    expect(testExpect(v, { id: 'now', backupId: 'b2', state: 'running' } as BackupTest)).toBe(4 * MIN)
  })
})

describe('update runs', () => {
  const run = (id: string, mode: PackageRun['mode'], state: PackageRun['state'], planned: number, mins?: number) =>
    ({ id, mode, state, planned, startedAt: at(0), finishedAt: mins === undefined ? null : at(mins) }) as PackageRun
  it('scales the server\'s own runs of the mode by packages planned', () => {
    const now = run('now', 'all', 'running', 20)
    expect(runExpect(now, [now, run('a', 'all', 'done', 10, 5), run('b', 'reboot', 'done', 0, 1)])).toBe(10 * MIN)
  })
  it('falls back to the organization\'s for a first release upgrade', () => {
    const now = run('now', 'release_upgrade', 'running', 0)
    expect(runExpect(now, [now], { release_upgrade: { runs: 4, ms: 40 * MIN } })).toBe(40 * MIN)
    expect(runExpect(now, [now], {})).toBeNull()
  })
})

describe('agent updates', () => {
  beforeEach(() => window.localStorage.clear())
  it('learns from finished updates the fleet shows, once each', () => {
    const row = (id: string, mins: number) => ({
      request: { id, requestedAt: at(0) }, status: { id, state: 'done', at: at(mins) },
    }) as unknown as AgentFleetRow
    expect(agentUpdateExpect([row('u1', 2)])).toBe(2 * MIN)
    expect(agentUpdateExpect([row('u1', 2)])).toBe(2 * MIN)
    expect(recall(keyOf('agent-update'))).toEqual([2 * MIN])
    expect(agentUpdateExpect([])).toBe(2 * MIN)
  })
})
