import { useRef, type ReactNode } from 'react'
import { Box } from '@mantine/core'
import { useFrameHeight } from '~/components/useFrameHeight'

/**
 * The bordered frame a broker's Network panel sits in. It fills the window
 * below wherever it starts, measured rather than guessed: Kafka, NATS and
 * RabbitMQ each subtracted 220px for what sits above it, which is wrong as
 * soon as a banner or a wrapped header is there. On a phone it takes its
 * content's height and the page scrolls.
 */
export function NetworkFrame({ narrow, children }: { narrow: boolean; children: ReactNode }) {
  const ref = useRef<HTMLDivElement>(null)
  const height = useFrameHeight(ref, narrow, 'calc(100dvh - 220px)')
  return (
    <Box ref={ref} style={{ display: 'flex', flexDirection: 'column', height, minHeight: narrow ? undefined : 520,
      border: '1px solid var(--color-line)', borderRadius: 8, overflow: 'hidden' }}>
      {children}
    </Box>
  )
}
