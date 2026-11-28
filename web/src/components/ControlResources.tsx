import type { ComponentType, ReactNode } from 'react'
import { Badge, Box, Card, Group, SimpleGrid, Skeleton, Stack, Text, ThemeIcon, Tooltip } from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import {
  IconCertificate, IconCloudUpload, IconCpu, IconDatabase, IconDeviceSdCard, IconPlugConnected, IconServer2,
  IconTerminal2, IconAlertTriangle, type IconProps,
} from '@tabler/icons-react'
import { AnchorLink } from '~/components/links'
import { bytes, Mono, relTime } from '~/components/primitives'
import { isStatus } from '~/components/home/parts'
import { controlStatusQuery } from '~/lib/queries'
import type { ControlStatus, StatusProblem } from '~/lib/live'
import { FS, INK, SP } from '~/theme'

/**
 * Global › Home: argus-control's own machine at a glance. Four gauges for
 * what can run out (processor, memory, the disk, database connections) and a
 * strip of what it is carrying (agents, sessions, recordings, certificate).
 *
 * The gauges are neutral until they mean something: amber from 80% and rose
 * from 95%, or whichever the control plane itself listed as a problem. The
 * semantic colours are kept for findings (see the design-system memory).
 * Every number is the control plane's last report; nothing is guessed.
 */
export function ControlResources() {
  const { data, error } = useQuery(controlStatusQuery())
  const st = isStatus(data) ? data : undefined
  return (
    <Card padding={0} data-testid="control-resources">
      {!st ? (
        <Box p="md">
          {error || data !== undefined
            ? <Text size={FS.meta} c="dimmed">argus-control did not report its resources.</Text>
            : <Skeleton h={260} />}
        </Box>
      ) : <Body st={st} />}
    </Card>
  )
}

type Tone = 'ok' | 'amber' | 'rose'

function Body({ st }: { st: ControlStatus }) {
  const of = (a: StatusProblem['area']) => st.problems.filter((p) => p.area === a)
  const tone = (pct: number | undefined, area?: StatusProblem['area']): Tone => {
    const ps = area ? of(area) : []
    if (ps.some((p) => p.severity === 'critical') || (pct ?? 0) >= 95) return 'rose'
    if (ps.length > 0 || (pct ?? 0) >= 80) return 'amber'
    return 'ok'
  }
  const m = st.machine
  const memUsed = m.memTotal && m.memAvailable !== undefined ? m.memTotal - m.memAvailable : undefined
  const memPct = m.memTotal && memUsed !== undefined ? (memUsed / m.memTotal) * 100 : undefined
  const disks = m.disks.slice(0, 2)
  const db = st.database
  const dbPct = db.max > 0 ? (db.inUse / db.max) * 100 : undefined
  const n = st.problems.length
  const critical = st.problems.some((p) => p.severity === 'critical')
  const f = st.fleet
  const r = st.recordings
  const c = st.certificate

  return (
    <>
      <Group justify="space-between" wrap="nowrap" p="md" pb="sm" align="flex-start">
        <Group gap="sm" wrap="nowrap" style={{ minWidth: 0 }}>
          <ThemeIcon variant="light" color="slate" size={36} radius="md"><IconServer2 size={20} /></ThemeIcon>
          <Box style={{ minWidth: 0 }}>
            <Group gap={SP.snug} wrap="nowrap">
              <Text fw={650} size="md">argus-control</Text>
              {n === 0
                ? <Badge color="teal" variant="light">Healthy</Badge>
                : <Badge color={critical ? 'rose' : 'amber'} variant="light">{n} problem{n === 1 ? '' : 's'}</Badge>}
            </Group>
            <Text size={FS.meta} c="dimmed" lineClamp={1}>
              <Mono>{st.hostname}</Mono>{m.os && ` · ${m.os}`} · {m.cores} core{m.cores === 1 ? '' : 's'} · <Mono>{st.version || 'unknown'}</Mono> · up {uptime(st.uptimeSeconds)}
            </Text>
          </Box>
        </Group>
        <AnchorLink to="/global" search={{ section: 'status' }} size={FS.meta} style={{ flexShrink: 0 }}>Full status ›</AnchorLink>
      </Group>

      <SimpleGrid cols={{ base: 2, md: 4 }} spacing={0} style={{ borderTop: '1px solid var(--color-line)' }}>
        <Gauge icon={IconCpu} label="Processor" pct={m.cpuBusy} tone={tone(m.cpuBusy)}
          value={m.cpuBusy === undefined ? '—' : `${Math.round(m.cpuBusy)}%`}
          sub={m.load1 !== undefined ? `load ${m.load1.toFixed(2)} on ${m.cores} core${m.cores === 1 ? '' : 's'}` : 'measured from the next look'} />
        <Gauge icon={IconDeviceSdCard} label="Memory" pct={memPct} tone={tone(memPct, 'memory')}
          value={memUsed !== undefined && m.memTotal ? bytes(memUsed) : '—'}
          of={m.memTotal ? `of ${bytes(m.memTotal)}` : undefined}
          sub={`argus-control uses ${bytes(st.process.memoryBytes)}`} />
        {disks.length === 0 ? (
          <Gauge icon={IconDatabase} label="Disk" pct={undefined} tone="ok" value="—" sub="not reported" />
        ) : disks.slice(0, 1).map((d) => {
          const pct = d.total ? (1 - d.avail / d.total) * 100 : 0
          return (
            <Gauge key={d.path} icon={IconDatabase} label="Disk" pct={pct} tone={tone(pct, 'disk')}
              value={bytes(d.total - d.avail)} of={`of ${bytes(d.total)}`}
              sub={<>{bytes(d.avail)} free · <Mono>{d.path}</Mono></>} />
          )
        })}
        <Gauge icon={IconPlugConnected} label="Database" pct={db.ok ? dbPct : 100} tone={db.ok ? tone(dbPct, 'database') : 'rose'}
          value={db.ok ? `${db.inUse}` : 'down'} of={db.ok ? `of ${db.max} connections` : undefined}
          sub={db.ok ? `${ms(db.latencyMs)} ms${db.sizeBytes ? ` · ${bytes(db.sizeBytes)}` : ''}` : (db.error ?? 'not answering')} last />
      </SimpleGrid>

      <SimpleGrid cols={{ base: 2, md: 4 }} spacing={0} style={{ borderTop: '1px solid var(--color-line)', background: 'var(--color-raised)' }}>
        <Stat icon={IconPlugConnected} label="Agents connected"
          value={f ? `${f.agentsConnected} / ${f.agentsEnrolled}` : '—'}
          sub={f ? `${st.process.tunnels} tunnels open · ${f.organizations} organization${f.organizations === 1 ? '' : 's'}` : 'not counted'}
          warn={f !== undefined && f.agentsConnected < f.agentsEnrolled} />
        <Stat icon={IconTerminal2} label="Sessions now"
          value={f ? `${f.sessionsActive}` : '—'}
          sub={f ? `${f.sessionsToday} today${f.sessionsSilent ? ` · ${f.sessionsSilent} silent` : ''}` : 'not counted'} />
        <Stat icon={IconCloudUpload} label="Recordings"
          value={bytes(r.bytes)}
          sub={r.where === '' ? 'storage not set up' : `+${bytes(r.weekBytes)} this week${r.lastUpload ? ` · last ${relTime(r.lastUpload)}` : ''}`}
          warn={r.where === '' || of('recordings').length > 0} />
        <Stat icon={c && c.daysLeft < 30 ? IconAlertTriangle : IconCertificate} label="Certificate"
          value={c ? (c.daysLeft < 0 ? 'Expired' : `${c.daysLeft} days`) : '—'}
          sub={c ? (c.managed ? 'renewed by Argus' : c.subject) : 'not reported'}
          warn={c !== undefined && (c.daysLeft < 30 || of('certificate').length > 0)} last />
      </SimpleGrid>
    </>
  )
}

const RING = 64
const STROKE = 7

function Gauge({ icon: Icon, label, pct, tone, value, of, sub, last }: {
  icon: ComponentType<IconProps>
  label: string
  pct: number | undefined
  tone: Tone
  value: string
  of?: string
  sub: ReactNode
  last?: boolean
}) {
  const r = (RING - STROKE) / 2
  const len = 2 * Math.PI * r
  const p = Math.max(0, Math.min(100, pct ?? 0))
  const color = tone === 'rose' ? 'var(--mantine-color-rose-6)' : tone === 'amber' ? 'var(--mantine-color-amber-6)' : 'var(--mantine-color-slate-5)'
  return (
    <Group gap="md" wrap="nowrap" p="md" data-gauge={label} data-tone={tone}
      style={{ borderRight: last ? undefined : '1px solid var(--color-line)' }}>
      <Tooltip label={pct === undefined ? 'Not measured yet' : `${Math.round(p)}% used`} withArrow>
        <Box pos="relative" w={RING} h={RING} style={{ flexShrink: 0 }}>
          <svg width={RING} height={RING} viewBox={`0 0 ${RING} ${RING}`} role="img" aria-label={`${label} ${pct === undefined ? 'not measured' : `${Math.round(p)}% used`}`}>
            <circle cx={RING / 2} cy={RING / 2} r={r} fill="none" stroke="var(--color-line)" strokeWidth={STROKE} />
            {pct !== undefined && (
              <circle cx={RING / 2} cy={RING / 2} r={r} fill="none" stroke={color} strokeWidth={STROKE} strokeLinecap="round"
                strokeDasharray={`${(p / 100) * len} ${len}`} transform={`rotate(-90 ${RING / 2} ${RING / 2})`}
                style={{ transition: 'stroke-dasharray 400ms ease' }} />
            )}
          </svg>
          <Box pos="absolute" inset={0} style={{ display: 'grid', placeItems: 'center' }}>
            <Icon size={20} stroke={1.6} color={tone === 'ok' ? 'var(--mantine-color-dimmed)' : color} />
          </Box>
        </Box>
      </Tooltip>
      <Stack gap={2} style={{ minWidth: 0 }}>
        <Text size={FS.micro} c="dimmed" fw={600} tt="uppercase" style={{ letterSpacing: '.05em' }}>{label}</Text>
        <Group gap={6} align="baseline" wrap="nowrap">
          <Text fw={700} fz={22} lh={1.1} c={tone === 'rose' ? INK.denied : tone === 'amber' ? INK.pending : undefined}>{value}</Text>
          {of && <Text size={FS.meta} c="dimmed" style={{ whiteSpace: 'nowrap' }}>{of}</Text>}
        </Group>
        <Text size={FS.micro} c="dimmed" lineClamp={2}>{sub}</Text>
      </Stack>
    </Group>
  )
}

function Stat({ icon: Icon, label, value, sub, warn, last }: {
  icon: ComponentType<IconProps>
  label: string
  value: string
  sub: string
  warn?: boolean
  last?: boolean
}) {
  return (
    <Group gap="sm" wrap="nowrap" px="md" py="sm" align="flex-start" data-stat={label}
      style={{ borderRight: last ? undefined : '1px solid var(--color-line)' }}>
      <Icon size={17} stroke={1.6} color={warn ? 'var(--mantine-color-amber-6)' : 'var(--mantine-color-dimmed)'} style={{ marginTop: 2, flexShrink: 0 }} />
      <Box style={{ minWidth: 0 }}>
        <Text size={FS.micro} c="dimmed">{label}</Text>
        <Text fw={600} size="sm" c={warn ? INK.pending : undefined}>{value}</Text>
        <Text size={FS.micro} c="dimmed" lineClamp={1}>{sub}</Text>
      </Box>
    </Group>
  )
}

function ms(v: number): string {
  return v < 10 ? v.toFixed(1) : String(Math.round(v))
}

function uptime(secs: number): string {
  const d = Math.floor(secs / 86400)
  if (d > 0) return `${d} day${d === 1 ? '' : 's'}`
  const h = Math.floor(secs / 3600)
  return h > 0 ? `${h} h` : `${Math.floor(secs / 60)} min`
}
