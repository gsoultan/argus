import { screen } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import { PoolerHistory, perSecond, waitWords, type PoolerMetrics, type PoolerPoint } from '~/components/PoolerMetrics'
import { renderWithProviders } from '~/test/render'

/**
 * A pooler's charts: what it carries beside what it costs, a stretch with no
 * report drawn as a gap, and a chart for a figure an older pool does not
 * report left out rather than drawn empty.
 */

const FROM = Date.parse('2026-12-07T00:00:00Z')
const STEP = 300

const point = (i: number, over: Partial<PoolerPoint> = {}): PoolerPoint => ({
  at: new Date(FROM + (i + 1) * STEP * 1000).toISOString(), samples: 5, running: 5,
  cpu: 1.5, cpuMax: 3, memory: 30 * 1024 * 1024, fds: 70, fdLimit: 776, clients: 50, servers: 12, inUse: 6, waiting: 0, maxConns: 20,
  tps: 200, tpsMax: 300, qps: 640, qpsMax: 900, waitMs: 0.2, waitMax: 1.5, ...over,
})

const metrics = (points: PoolerPoint[]): PoolerMetrics => ({
  range: '6h', stepSeconds: STEP, from: new Date(FROM).toISOString(), to: new Date(FROM + 6 * 3600 * 1000).toISOString(),
  reported: true, latest: null, latestAt: null, points,
})

describe('PoolerHistory', () => {
  it('charts traffic, processor, memory, connections, wait and descriptors over the range', () => {
    renderWithProviders(<PoolerHistory m={metrics(Array.from({ length: 72 }, (_, i) => point(i)))} />)
    expect(screen.getByTestId('pooler-chart-rate').textContent).toContain('last 6 h: 200/s transactions, 640/s queries on average')
    expect(screen.getByTestId('pooler-chart-cpu').textContent).toContain('of the server')
    expect(screen.getByTestId('pooler-chart-mem').textContent).toContain('30 MB')
    expect(screen.getByTestId('pooler-chart-conns').textContent).toContain('most busy 6 of 20')
    expect(screen.getByTestId('pooler-chart-clients').textContent).toContain('most connected at once 50 · none waited')
    expect(screen.getByTestId('pooler-chart-wait').textContent).toContain('0.2 ms')
    expect(screen.getByTestId('pooler-chart-fds').textContent).toContain('most 70 of 776 allowed')
  })

  it('breaks the line where the agent did not report', () => {
    const pts = [...Array.from({ length: 20 }, (_, i) => point(i)), ...Array.from({ length: 20 }, (_, i) => point(i + 40))]
    renderWithProviders(<PoolerHistory m={metrics(pts)} />)
    const rate = screen.getByTestId('pooler-chart-rate')
    expect(Number(rate.dataset.gaps)).toBeGreaterThanOrEqual(1)
    expect(rate.textContent).toContain('no reports')
  })

  // A pool still running an older agent's binary reports connections but no
  // traffic, processor or descriptors: those say so, or are left out.
  it('says what an older pool does not report', () => {
    const old = { tps: null, tpsMax: null, qps: null, qpsMax: null, cpu: null, cpuMax: null, memory: null, fds: null, fdLimit: null, waitMs: null, waitMax: null }
    renderWithProviders(<PoolerHistory m={metrics(Array.from({ length: 12 }, (_, i) => point(i, old)))} />)
    expect(screen.getByTestId('pooler-chart-rate').textContent).toContain('not reported yet')
    expect(screen.queryByTestId('pooler-chart-fds')).toBeNull()
    expect(screen.queryByTestId('pooler-chart-wait')).toBeNull()
    expect(screen.getByTestId('pooler-chart-clients').textContent).toContain('most connected at once 50')
  })
})

describe('pooler figures in words', () => {
  it('writes rates and waits short', () => {
    expect(perSecond(12.34)).toBe('12.3/s')
    expect(perSecond(1530)).toBe('1.5k/s')
    expect(perSecond(25000)).toBe('25k/s')
    expect(waitWords(0.256)).toBe('0.26 ms')
    expect(waitWords(2500)).toBe('2.5 s')
  })
})
