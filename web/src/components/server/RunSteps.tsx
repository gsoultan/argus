import { useEffect, useState } from 'react'
import { Box, Group, Loader, Stack, Text, ThemeIcon } from '@mantine/core'
import { IconCheck, IconMinus, IconX } from '@tabler/icons-react'
import { FS, SP } from '~/theme'

/** One step of something the server does, as the console knows it. */
export interface RunStep {
  id: string
  text: string
  state: 'waiting' | 'running' | 'done' | 'skipped' | 'failed'
  /** When it started, for a running step's time so far. */
  since?: string | null
  detail?: string
}

/**
 * A run's steps, one line each: which is done, which runs now and for how
 * long, and why one failed. A spinner alone made a scan or a cleanup that
 * waited for days look like one about to finish.
 */
export function RunSteps({ steps, testId }: { steps: RunStep[]; testId: string }) {
  const now = useNow(steps.some((s) => s.state === 'running'))
  return (
    <Stack gap={SP.tight} data-testid={testId}>
      {steps.map((s, i) => {
        const took = s.state === 'running' && s.since ? Math.max(0, Math.round((now - Date.parse(s.since)) / 1000)) : null
        return (
          <Group key={s.id} gap={SP.snug} wrap="nowrap" align="flex-start" data-testid={`${testId}-${s.id}`} data-state={s.state}>
            <StepIcon state={s.state} />
            <Box>
              <Text size={FS.meta} fw={s.state === 'running' ? 600 : 400}
                c={s.state === 'waiting' || s.state === 'skipped' ? 'dimmed' : undefined}>
                {i + 1}. {s.text}{took !== null ? ` · ${elapsed(took)}` : ''}
              </Text>
              {s.detail && <Text size={FS.micro} c={s.state === 'failed' ? 'rose' : 'dimmed'} lh={1.4}>{s.detail}</Text>}
            </Box>
          </Group>
        )
      })}
    </Stack>
  )
}

function StepIcon({ state }: { state: RunStep['state'] }) {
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

/** A duration in seconds, as a person reads it. */
export function elapsed(s: number): string {
  if (s < 60) return `${s} s`
  if (s < 3600) return `${Math.floor(s / 60)} min ${s % 60} s`
  const h = Math.floor(s / 3600)
  if (h < 48) return `${h} h ${Math.floor((s % 3600) / 60)} min`
  return `${Math.floor(h / 24)} days`
}
