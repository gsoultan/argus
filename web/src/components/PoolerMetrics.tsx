import { useMemo, useState } from 'react'
import { Box, Group, SegmentedControl, SimpleGrid, Skeleton, Stack, Text } from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import { absTime, now as clockNow } from '~/components/primitives'
import { span as spanWords, useTicker } from '~/components/server/RunPanel'
import { C, Chart, Tile, niceMax } from '~/components/server/MetricsTab'
import { ControlPlaneError, get, live } from '~/lib/live'
import { bytes } from '~/lib/resourcesLow'
import { FS } from '~/theme'

/*
 * How one argus-dbproxy service performs: a database's pool (Databases >
 * Pooling) or a proxy in front of other servers (a server's Database proxy
 * tab). What the pooler itself uses, beside what it carries, so it can be
 * read against what PgBouncer's SHOW STATS used to say.
 *
 * The agent reads the service once a minute with the server's usage and the
 * control plane keeps 5-minute buckets for 30 days
 * (internal/control/pooler_history.go). A stretch with no report is a gap,
 * never zero. The server's figures, so the fleet roles alone read them.
 */

export type PoolerRange = '6h' | '24h' | '7d' | '30d'

const RANGES: { value: PoolerRange; label: string; span: number; step: number }[] = [
  { value: '6h', label: '6 h', span: 6 * 3600, step: 300 },
  { value: '24h', label: '24 h', span: 24 * 3600, step: 300 },
  { value: '7d', label: '7 days', span: 7 * 86400, step: 1800 },
  { value: '30d', label: '30 days', span: 30 * 86400, step: 7200 },
]

/** control.HostPooler: the service in the agent's last report. */
export interface PoolerNow {
  port: number
  kind: 'pool' | 'proxy'
  database?: string
  running: boolean
  clients: number
  servers: number
  in_use: number
  waiting: number
  max_conns: number
  cpu?: number
  memory?: number
  fds?: number
  fd_limit?: number
  threads?: number
  tps?: number
  qps?: number
  wait_ms?: number
}

/** control.PoolerPoint. Null is not reported in the step. */
export interface PoolerPoint {
  at: string
  samples: number
  running: number
  cpu: number | null
  cpuMax: number | null
  memory: number | null
  fds: number | null
  fdLimit: number | null
  clients: number | null
  servers: number | null
  inUse: number | null
  waiting: number | null
  maxConns: number | null
  tps: number | null
  tpsMax: number | null
  qps: number | null
  qpsMax: number | null
  waitMs: number | null
  waitMax: number | null
}

/** control.PoolerMetrics. */
export interface PoolerMetrics {
  range: PoolerRange
  stepSeconds: number
  from: string
  to: string
  reported: boolean
  latest: PoolerNow | null
  latestAt: string | null
  points: PoolerPoint[]
}

export const poolerMetricsQuery = (assetId: string, port: number, range: PoolerRange) =>
  ({
    queryKey: ['asset', assetId, 'pooler', port, range] as const,
    queryFn: () => live.orFallback(
      () => get<PoolerMetrics>(`/api/v1/assets/${encodeURIComponent(assetId)}/poolers/${port}?range=${range}`),
      async () => fixturePoolerMetrics(port, range),
    ),
    refetchInterval: 60_000,
    retry: false,
    placeholderData: (prev: PoolerMetrics | undefined) => prev,
  })

/** Sample history for the fixture console: a working day's traffic and a restart. */
export function fixturePoolerMetrics(port: number, range: PoolerRange): PoolerMetrics {
  const r = RANGES.find((x) => x.value === range)!
  const to = clockNow()
  const from = to - r.span * 1000
  const points: PoolerPoint[] = []
  const n = Math.floor(r.span / r.step)
  let seed = port
  const rnd = () => ((seed = (seed * 16807) % 2147483647) / 2147483647)
  for (let i = 0; i < n; i++) {
    if (i > n * 0.6 && i < n * 0.62) continue // restarted for an upgrade
    const t = from + (i + 1) * r.step * 1000
    const day = Math.max(0, Math.sin(((t / 3_600_000) % 24) / 24 * 2 * Math.PI - 1.4))
    const tps = Math.round((180 + 900 * day + rnd() * 120) * 10) / 10
    const qps = Math.round(tps * (3.2 + rnd() * 0.4) * 10) / 10
    const clients = Math.round(60 + 140 * day + rnd() * 20)
    const inUse = Math.min(20, Math.round(3 + 14 * day + rnd() * 3))
    points.push({
      at: new Date(Math.floor(t / (r.step * 1000)) * r.step * 1000).toISOString(), samples: r.step / 60, running: r.step / 60,
      cpu: Math.round((0.4 + 2.6 * day + rnd() * 0.4) * 10) / 10, cpuMax: Math.round((1 + 4 * day + rnd()) * 10) / 10,
      memory: Math.round((24 + 10 * day + rnd() * 2) * 1024 * 1024), fds: clients + inUse + 14, fdLimit: 776,
      clients, servers: Math.min(20, inUse + 4), inUse, waiting: day > 0.9 ? Math.round(rnd() * 4) : 0, maxConns: 20,
      tps, tpsMax: Math.round(tps * 1.4), qps, qpsMax: Math.round(qps * 1.4),
      waitMs: Math.round((0.05 + (day > 0.9 ? 2 * rnd() : 0)) * 100) / 100, waitMax: Math.round((0.4 + 6 * day * rnd()) * 100) / 100,
    })
  }
  const last = points[points.length - 1]
  return {
    range, stepSeconds: r.step, from: new Date(from).toISOString(), to: new Date(to).toISOString(), reported: true, points,
    latestAt: new Date(to - 40_000).toISOString(),
    latest: last ? {
      port, kind: 'pool', running: true, clients: last.clients!, servers: last.servers!, in_use: last.inUse!, waiting: last.waiting!,
      max_conns: 20, cpu: last.cpu!, memory: last.memory!, fds: last.fds!, fd_limit: 776, threads: 9,
      tps: last.tps!, qps: last.qps!, wait_ms: last.waitMs!,
    } : null,
  }
}

/** Transactions or queries a second, short. */
export function perSecond(v: number): string {
  if (v >= 10_000) return `${Math.round(v / 1000)}k/s`
  if (v >= 1000) return `${(v / 1000).toFixed(1)}k/s`
  return `${v >= 100 ? Math.round(v) : Math.round(v * 10) / 10}/s`
}

/** Milliseconds of wait, short. */
export function waitWords(ms: number): string {
  if (ms >= 1000) return `${(ms / 1000).toFixed(1)} s`
  return `${ms >= 10 ? Math.round(ms) : Math.round(ms * 100) / 100} ms`
}

export function PoolerMetricsView({ assetId, port, what }: {
  assetId: string
  port: number
  /** "pool" or "proxy", for the words. */
  what: 'pool' | 'proxy'
}) {
  const [range, setRange] = useState<PoolerRange>('24h')
  const { data: m, error, isLoading } = useQuery(poolerMetricsQuery(assetId, port, range))
  const forbidden = error instanceof ControlPlaneError && error.status === 403
  return (
    <Box data-testid={`pooler-metrics-${port}`} style={{ border: '1px solid var(--color-line)', borderRadius: 8 }}>
      <Group justify="space-between" wrap="wrap" gap="sm" px="md" py="sm" style={{ borderBottom: '1px solid var(--color-line)' }}>
        <Text component="h3" fw={600} size="sm" style={{ margin: 0 }}>How the {what} on port {port} performs</Text>
        <SegmentedControl size="xs" value={range} onChange={(v) => setRange(v as PoolerRange)} aria-label="Range"
          data={RANGES.map((r) => ({ value: r.value, label: r.label }))} />
      </Group>
      {forbidden ? (
        <Text size={FS.meta} c="dimmed" p="md">
          These are the server&apos;s own figures, so only the admin, owner and auditor roles see them.
        </Text>
      ) : error ? (
        <Text size={FS.meta} c="dimmed" p="md">The history could not be read. Try again in a moment.</Text>
      ) : isLoading || !m ? (
        <Skeleton h={200} m="md" />
      ) : !m.reported ? (
        <Text size={FS.meta} c="dimmed" p="md">No agent reports for this server, so there is nothing to show.</Text>
      ) : (
        <Stack gap={0}>
          <PoolerNowTiles m={m} what={what} />
          {m.points.length === 0 ? (
            <Text size={FS.meta} c="dimmed" p="md" ta="center">
              Nothing recorded in this range yet. Recording starts with the agent&apos;s first report after it and the control plane are updated,
              about one a minute.
            </Text>
          ) : (
            <PoolerHistory m={m} />
          )}
          <Text size={FS.micro} c="dimmed" px="md" py="sm" lh={1.5} style={{ borderTop: '1px solid var(--color-line)' }}>
            The {what} reports these itself; the agent reads them once a minute and they are kept 30 days. A transaction is a server
            connection coming back idle, a query each statement or batch answered: what PgBouncer&apos;s SHOW STATS calls xact_count and
            query_count. Each point averages {m.stepSeconds >= 3600 ? `${m.stepSeconds / 3600} hours` : `${m.stepSeconds / 60} minutes`};
            dashed lines are the busiest minute in it. A shaded stretch had no report.
          </Text>
        </Stack>
      )}
    </Box>
  )
}

function PoolerNowTiles({ m, what }: { m: PoolerMetrics; what: 'pool' | 'proxy' }) {
  const t = useTicker(5_000)
  const p = m.latest
  if (!p || !m.latestAt) {
    return (
      <Text size={FS.meta} c="dimmed" px="md" py="sm">
        The agent&apos;s last report did not include this {what}: an agent from before pooler metrics, or the {what} was set up since.
      </Text>
    )
  }
  const age = Math.max(0, t - Date.parse(m.latestAt))
  const stale = age > 5 * 60_000
  if (!p.running) {
    return (
      <Text size={FS.meta} c="rose.7" px="md" py="sm" data-testid="pooler-not-running">
        Not running at the last report, {spanWords(age)} ago.
      </Text>
    )
  }
  const dash = '—'
  const newer = `needs the ${what} restarted on a newer agent`
  return (
    <Stack gap={4} px="md" py="sm">
      <SimpleGrid cols={{ base: 2, sm: 3, lg: 6 }} spacing="xs">
        <Tile label="Transactions" value={p.tps == null ? dash : perSecond(p.tps)} sub={p.qps == null ? newer : `${perSecond(p.qps)} queries`} />
        <Tile label="Processor" value={p.cpu == null ? dash : `${p.cpu < 10 ? p.cpu.toFixed(1) : Math.round(p.cpu)}%`}
          sub={p.cpu == null ? 'after two reports' : 'of the server'} />
        <Tile label="Memory" value={p.memory ? bytes(p.memory) : dash} sub={p.threads ? `${p.threads} threads` : 'resident'} />
        <Tile label="Applications" value={String(p.clients)} sub={p.waiting > 0 ? `${p.waiting} waiting` : 'none waiting'}
          tone={p.waiting > 0 ? 'amber' : undefined} />
        <Tile label="Server connections" value={`${p.in_use} busy`} sub={`${p.servers} open of ${p.max_conns}`}
          tone={p.max_conns > 0 && p.in_use >= p.max_conns ? 'amber' : undefined} />
        <Tile label="Descriptors" value={p.fds == null ? dash : String(p.fds)} sub={p.fd_limit ? `of ${p.fd_limit} allowed` : 'open'}
          tone={p.fds != null && !!p.fd_limit && p.fds >= p.fd_limit * 0.9 ? 'rose' : undefined} />
      </SimpleGrid>
      <Text size={FS.micro} c={stale ? 'amber.7' : 'dimmed'} title={absTime(m.latestAt)} data-testid="pooler-reported">
        Reported {spanWords(age)} ago{p.wait_ms != null ? ` · a transaction waited ${waitWords(p.wait_ms)} for a server connection on average` : ''}
      </Text>
    </Stack>
  )
}

export function PoolerHistory({ m }: { m: PoolerMetrics }) {
  const times = useMemo(() => m.points.map((p) => Date.parse(p.at)), [m])
  const from = Date.parse(m.from)
  const to = Date.parse(m.to)
  const common = { times, from, to, step: m.stepSeconds * 1000, events: [] }
  const pick = (f: (p: PoolerPoint) => number | null) => m.points.map(f)
  const peak = (vs: (number | null)[]) => Math.max(0, ...vs.filter((v): v is number => v !== null))
  const seen = (vs: (number | null)[]) => vs.some((v) => v !== null)
  const avg = (vs: (number | null)[]) => {
    const xs = vs.filter((v): v is number => v !== null)
    return xs.length ? xs.reduce((a, b) => a + b, 0) / xs.length : null
  }
  const last = (vs: (number | null)[]) => [...vs].reverse().find((v) => v !== null) ?? null
  const over = `last ${RANGES.find((r) => r.value === m.range)?.label ?? m.range}`

  const tps = pick((p) => p.tps)
  const qps = pick((p) => p.qps)
  const tpsMax = pick((p) => p.tpsMax)
  const qpsMax = pick((p) => p.qpsMax)
  const cpu = pick((p) => p.cpu)
  const cpuMax = pick((p) => p.cpuMax)
  const mem = pick((p) => p.memory)
  const fds = pick((p) => p.fds)
  const clients = pick((p) => p.clients)
  const servers = pick((p) => p.servers)
  const inUse = pick((p) => p.inUse)
  const waiting = pick((p) => p.waiting)
  const wait = pick((p) => p.waitMs)
  const waitMax = pick((p) => p.waitMax)
  const maxConns = last(pick((p) => p.maxConns))
  const fdLimit = last(pick((p) => p.fdLimit))
  const ratePeak = Math.max(peak(qpsMax), peak(qps))
  const fdPeak = peak(fds)
  const cpuPeak = peak(cpuMax)
  const count = (v: number) => (v >= 10_000 ? `${Math.round(v / 1000)}k` : v >= 1000 ? `${(v / 1000).toFixed(1)}k` : `${Math.round(v)}`)
  const near = (p: number, lim: number | null) => !!lim && p >= lim * 0.25
  const tAvg = avg(tps)
  const qAvg = avg(qps)
  return (
    <SimpleGrid cols={{ base: 1, lg: 2 }} spacing={0}>
      <Chart title="Traffic" testId="pooler-chart-rate" {...common} max={niceMax(Math.max(ratePeak, 1) * 1.05)} fmt={perSecond}
        summary={tAvg === null || qAvg === null ? 'not reported yet' : `${over}: ${perSecond(tAvg)} transactions, ${perSecond(qAvg)} queries on average`}
        lines={[
          { label: 'transactions', color: C.azure, values: tps },
          { label: 'queries', color: C.teal, values: qps },
          { label: 'busiest transactions', color: C.azureSoft, dashed: true, values: tpsMax },
        ]} />
      <Chart title="Processor" testId="pooler-chart-cpu" {...common} max={Math.max(5, niceMax(cpuPeak * 1.1))}
        fmt={(v) => `${v < 10 ? v.toFixed(1) : Math.round(v)}%`}
        summary={seen(cpu) ? `${over}: average ${(avg(cpu) ?? 0).toFixed(1)}% of the server · busiest ${cpuPeak.toFixed(1)}%` : 'not reported yet'}
        lines={[{ label: 'average', color: C.azure, values: cpu }, { label: 'busiest', color: C.azureSoft, dashed: true, values: cpuMax }]} />
      <Chart title="Memory" testId="pooler-chart-mem" {...common} max={niceMax(peak(mem) * 1.1)} fmt={(v) => (v === 0 ? '0' : bytes(v))}
        summary={seen(mem) ? `${over}: latest ${bytes(last(mem) ?? 0)} · most ${bytes(peak(mem))}` : 'not reported yet'}
        lines={[{ label: 'resident', color: C.teal, values: mem }]} />
      <Chart title="Applications" testId="pooler-chart-clients" {...common} max={niceMax(Math.max(peak(clients), 1) * 1.05)} fmt={count}
        summary={seen(clients) ? `${over}: most connected at once ${Math.round(peak(clients))}${peak(waiting) > 0 ? ` · most waiting ${Math.round(peak(waiting))}` : ' · none waited'}` : 'not reported'}
        lines={[
          { label: 'connected', color: C.azure, values: clients },
          ...(peak(waiting) > 0 ? [{ label: 'waiting for a server connection', color: C.rose, values: waiting }] : []),
        ]} />
      <Chart title="Server connections" testId="pooler-chart-conns" {...common}
        max={niceMax(Math.max(peak(servers), 1, near(peak(servers), maxConns) ? maxConns! : 0) * 1.05)} fmt={count}
        limit={maxConns && near(peak(servers), maxConns) ? { value: maxConns, label: `${maxConns} allowed` } : undefined}
        summary={seen(servers) ? `${over}: most busy ${Math.round(peak(inUse))}${maxConns ? ` of ${maxConns}` : ''} · most open ${Math.round(peak(servers))}` : 'not reported'}
        lines={[
          { label: 'open', color: C.teal, values: servers },
          { label: 'busy', color: C.sky, dashed: true, values: inUse },
        ]} />
      {seen(wait) && (
        <Chart title="Wait for a server connection" testId="pooler-chart-wait" {...common} max={niceMax(Math.max(peak(waitMax), 1) * 1.05)} fmt={waitWords}
          summary={`${over}: average ${waitWords(avg(wait) ?? 0)} · longest minute ${waitWords(peak(waitMax))}`}
          lines={[{ label: 'average', color: C.amber, values: wait }, { label: 'longest minute', color: C.slate, dashed: true, values: waitMax }]} />
      )}
      {seen(fds) && (
        <Chart title="Open descriptors" testId="pooler-chart-fds" {...common}
          max={niceMax(Math.max(fdPeak, near(fdPeak, fdLimit) ? fdLimit! : 0) * 1.05)} fmt={count}
          limit={fdLimit && near(fdPeak, fdLimit) ? { value: fdLimit, label: `limit ${fdLimit}` } : undefined}
          summary={`${over}: most ${Math.round(fdPeak)}${fdLimit ? ` of ${fdLimit} allowed` : ''}`}
          lines={[{ label: 'open', color: C.slate, values: fds }]} />
      )}
    </SimpleGrid>
  )
}
