import { useEffect, useState } from 'react'
import { Box, Group, Loader, Progress, Stack, Text, ThemeIcon } from '@mantine/core'
import { IconCheck, IconMinus, IconX } from '@tabler/icons-react'
import type { PgBouncerProgress, PgBouncerStep } from '~/lib/dbProxyApi'
import { FS, SP } from '~/theme'

/**
 * A replacement's steps as the agent reports them: which is done, which
 * runs now and what it waits on, a bar for how far it has got, and how long
 * it has taken. Stopping PgBouncer can wait up to 30 seconds for open
 * transactions, which a spinner alone made look like a hang.
 */
export function ReplaceProgress({ progress: p }: { progress?: PgBouncerProgress }) {
  const now = useNow(!p?.finished)
  if (!p) {
    return (
      <Box p="sm" style={BOX} data-testid="replace-progress">
        <Stack gap={SP.tight}>
          <Text size={FS.meta} fw={600}>Starting…</Text>
          <Progress value={100} striped animated size="sm" aria-label="Starting" />
        </Stack>
      </Box>
    )
  }
  const settled = p.steps.filter((s) => s.state === 'done' || s.state === 'skipped').length
  const running = p.steps.some((s) => s.state === 'running') ? 0.5 : 0
  const pct = p.finished && !p.error ? 100 : Math.round(((settled + running) / Math.max(p.steps.length, 1)) * 100)
  const end = p.finished ? Date.parse(p.finished) : now
  const took = Math.max(0, Math.round((end - Date.parse(p.started)) / 1000))
  const title = p.error ? 'Replacing stopped' : p.finished ? 'Done' : 'Replacing PgBouncer…'
  const color = p.error ? 'rose' : p.finished ? 'teal' : 'azure'
  return (
    <Box p="sm" style={BOX} data-testid="replace-progress">
      <Stack gap={SP.cozy}>
        <Group justify="space-between" gap="xs">
          <Text size={FS.meta} fw={600}>{title}</Text>
          <Text size={FS.micro} c="dimmed" data-testid="replace-elapsed">{seconds(took)}</Text>
        </Group>
        <Progress value={pct} color={color} size="sm" striped={!p.finished} animated={!p.finished}
          aria-label={`${pct}% done`} data-testid="replace-bar" />
        <Stack gap={SP.tight}>
          {p.steps.map((s, i) => <Step key={s.id} step={s} n={i + 1} now={now} />)}
        </Stack>
      </Stack>
    </Box>
  )
}

function Step({ step: s, n, now }: { step: PgBouncerStep; n: number; now: number }) {
  const since = s.state === 'running' && s.started ? Math.max(0, Math.round((now - Date.parse(s.started)) / 1000)) : null
  return (
    <Group gap={SP.snug} wrap="nowrap" align="flex-start" data-testid={`replace-step-${s.id}`} data-state={s.state}>
      <StepIcon state={s.state} />
      <Box>
        <Text size={FS.meta} fw={s.state === 'running' ? 600 : 400} c={s.state === 'waiting' || s.state === 'skipped' ? 'dimmed' : undefined}>
          {n}. {s.text}{since !== null ? ` · ${seconds(since)}` : ''}
        </Text>
        {s.detail && <Text size={FS.micro} c={s.state === 'failed' ? 'rose' : 'dimmed'}>{s.detail}</Text>}
      </Box>
    </Group>
  )
}

function StepIcon({ state }: { state: PgBouncerStep['state'] }) {
  if (state === 'running') return <Loader size={16} aria-label="running" />
  if (state === 'done') return <ThemeIcon size={16} radius="xl" color="teal" aria-label="done"><IconCheck size={12} /></ThemeIcon>
  if (state === 'failed') return <ThemeIcon size={16} radius="xl" color="rose" aria-label="failed"><IconX size={12} /></ThemeIcon>
  if (state === 'skipped') return <ThemeIcon size={16} radius="xl" color="gray" variant="light" aria-label="skipped"><IconMinus size={12} /></ThemeIcon>
  return <ThemeIcon size={16} radius="xl" color="gray" variant="outline" aria-label="waiting"><span /></ThemeIcon>
}

/** The time now, ticking each second while ticking is true. */
function useNow(ticking: boolean): number {
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    if (!ticking) return
    const t = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(t)
  }, [ticking])
  return now
}

function seconds(s: number): string {
  return s < 60 ? `${s} s` : `${Math.floor(s / 60)} min ${s % 60} s`
}

const BOX = { border: '1px solid var(--mantine-color-default-border)', borderRadius: 8 }
