import { renderHook } from '@testing-library/react'
import { QueryClient } from '@tanstack/react-query'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { AGENT_LAG_MS, followRun, refreshAfterChange, resetAfterChange, useOnRunsEnded } from '~/lib/afterChange'
import { changeLine } from '~/components/server/RunPanel'
import { inSentence } from '~/components/primitives'

afterEach(() => {
  resetAfterChange()
  vi.useRealTimers()
})

const keysRefreshed = (spy: ReturnType<typeof vi.spyOn>, qc: QueryClient) => {
  const cache = qc.getQueryCache()
  const out = new Set<string>()
  for (const [arg] of spy.mock.calls as [{ queryKey?: unknown[]; predicate?: (q: unknown) => boolean }][]) {
    for (const q of cache.getAll()) {
      const hit = arg.predicate ? arg.predicate(q) : JSON.stringify(q.queryKey).startsWith(JSON.stringify(arg.queryKey).slice(0, -1))
      if (hit) out.add(JSON.stringify(q.queryKey))
    }
  }
  return out
}

describe('refreshAfterChange', () => {
  it('reads every tab of the server again, and its agent reports again while they land', () => {
    vi.useFakeTimers()
    const qc = new QueryClient()
    for (const k of [['asset', 'a1', 'applications'], ['asset', 'a1', 'system'], ['disks', 'asset', 'a1'], ['logs', 'asset', 'a1'],
      ['software', 'installed', 'a1', false], ['asset', 'a2', 'applications'], ['asset', 'a1', 'login-accounts']]) {
      qc.setQueryData(k, {})
    }
    const spy = vi.spyOn(qc, 'invalidateQueries')
    refreshAfterChange(qc, 'a1')
    const now = keysRefreshed(spy, qc)
    for (const k of ['["asset","a1","applications"]', '["asset","a1","system"]', '["disks","asset","a1"]', '["logs","asset","a1"]',
      '["software","installed","a1",false]']) {
      expect(now).toContain(k)
    }
    expect(now).not.toContain('["asset","a2","applications"]')
    expect(now).not.toContain('["asset","a1","login-accounts"]')

    // The agent's facts and scans arrive seconds later: read again then, but
    // not the installed list, which is asked of the agent itself.
    spy.mockClear()
    vi.advanceTimersByTime(AGENT_LAG_MS[0])
    const later = keysRefreshed(spy, qc)
    expect(later).toContain('["asset","a1","applications"]')
    expect(later).not.toContain('["software","installed","a1",false]')
    spy.mockClear()
    vi.advanceTimersByTime(AGENT_LAG_MS[AGENT_LAG_MS.length - 1] ?? 0)
    expect(spy.mock.calls.length).toBe(AGENT_LAG_MS.length - 1)
  })
})

describe('followRun', () => {
  it('refreshes once the run it follows has ended, whatever tab is open', async () => {
    vi.useFakeTimers()
    const qc = new QueryClient()
    qc.setQueryData(['asset', 'a1', 'applications'], {})
    const spy = vi.spyOn(qc, 'invalidateQueries')
    const states = ['running', 'running', 'done']
    const read = vi.fn(async () => ({ state: states.shift() ?? 'done' }))
    followRun(qc, 'a1', 'run-1', read, (s) => s === 'done')
    followRun(qc, 'a1', 'run-1', read, (s) => s === 'done') // followed once
    await vi.advanceTimersByTimeAsync(3_000 * 2)
    expect(spy).not.toHaveBeenCalled()
    await vi.advanceTimersByTimeAsync(3_000)
    expect(read).toHaveBeenCalledTimes(3)
    expect(keysRefreshed(spy, qc)).toContain('["asset","a1","applications"]')
  })
})

describe('useOnRunsEnded', () => {
  it('notices a run that ended while the tab was closed', () => {
    const onEnd = vi.fn()
    const first = renderHook(({ ended }) => useOnRunsEnded('software:a1', ended, onEnd), {
      initialProps: { ended: undefined as string[] | undefined },
    })
    first.rerender({ ended: ['old'] }) // first sight: nothing new
    expect(onEnd).not.toHaveBeenCalled()
    first.unmount()
    // Back on the tab after the removal ended elsewhere.
    const again = renderHook(({ ended }) => useOnRunsEnded('software:a1', ended, onEnd), {
      initialProps: { ended: undefined as string[] | undefined },
    })
    again.rerender({ ended: ['new', 'old'] })
    expect(onEnd).toHaveBeenCalledTimes(1)
    // An older run dropping off the list is not a run ending.
    again.rerender({ ended: ['new'] })
    expect(onEnd).toHaveBeenCalledTimes(1)
  })
})

describe('words', () => {
  it('says removed and installed rather than a dangling arrow', () => {
    expect(changeLine({ name: 'cloudflared', from: '2022.12.1', to: '' })).toBe('cloudflared 2022.12.1 removed')
    expect(changeLine({ name: 'redis-tools', to: '7.0.15' })).toBe('redis-tools 7.0.15 installed')
    expect(changeLine({ name: 'nginx', from: '1.24', to: '1.26' })).toBe('nginx 1.24 → 1.26')
  })
  it('puts a message in a sentence without doubling its full stop', () => {
    expect(inSentence("The repository is no longer signed. ")).toBe('The repository is no longer signed')
    expect(inSentence('timed out')).toBe('timed out')
  })
})
