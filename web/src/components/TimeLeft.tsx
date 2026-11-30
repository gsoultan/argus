import { Text, Tooltip } from '@mantine/core'
import { useTicker } from '~/components/server/RunPanel'
import { estimate, etaText, type EtaInput } from '~/lib/eta'
import { FS, INK } from '~/theme'

/**
 * How long a running task has left, in words, with how that was worked out
 * on hover. Every running task in the console shows this one line (see
 * lib/eta.ts), so "about 4 min left" means the same thing everywhere.
 */
export function TimeLeft({ startedAt, fraction, expectedMs, unknown, prefix, size = FS.micro }: {
  /** When it started: epoch ms or an ISO time. */
  startedAt: number | string | null | undefined
  fraction?: number | null
  expectedMs?: number | null
  unknown?: string
  /** Text before it on the same line, as " · " when it follows something. */
  prefix?: string
  size?: string
}) {
  const t = useTicker()
  const at = typeof startedAt === 'string' ? Date.parse(startedAt) : startedAt
  if (at == null || !Number.isFinite(at)) return null
  const input: EtaInput = { elapsedMs: Math.max(0, t - at), fraction, expectedMs, unknown }
  const e = estimate(input)
  return (
    <Tooltip label={e.basis} withArrow multiline maw={280} openDelay={300}>
      <Text span size={size} c={e.kind === 'over' ? INK.pending : 'dimmed'} data-testid="time-left" data-eta={e.kind}
        style={{ whiteSpace: 'nowrap', fontVariantNumeric: 'tabular-nums' }}>
        {prefix}{etaText(e)}
      </Text>
    </Tooltip>
  )
}
