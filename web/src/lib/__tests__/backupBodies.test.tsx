import { describe, expect, it, vi, beforeEach } from 'vitest'
import { renderHook } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { ReactNode } from 'react'

const live = vi.hoisted(() => ({ setBackupSchedule: vi.fn(), restoreBackup: vi.fn() }))
vi.mock('~/lib/live', async (orig) => ({ ...(await orig<typeof import('~/lib/live')>()), ...live }))

import { useRestoreBackup } from '~/lib/backupRestoreQueries'
import { useSetBackupSchedule } from '~/lib/queries'

const wrapper = ({ children }: { children: ReactNode }) =>
  <QueryClientProvider client={new QueryClient()}>{children}</QueryClientProvider>

// The control plane refuses a body with a field it does not know. The hooks
// take the ids that go in the path together with the body, and once sent them
// in both places: every schedule save and every restore answered
// `invalid JSON: json: unknown field "id"`.
describe('backup request bodies', () => {
  beforeEach(() => { live.setBackupSchedule.mockReset(); live.restoreBackup.mockReset() })

  it('saves a schedule without the database id in the body', async () => {
    const body = { enabled: true, every: 'daily' as const, atHour: 2, atMinute: 0, weekday: 0, destination: 'control' as const, targetId: 't1', keepLast: 7, keepDays: 0 }
    const { result } = renderHook(() => useSetBackupSchedule(), { wrapper })
    await result.current.mutateAsync({ id: 'db1', ...body })
    expect(live.setBackupSchedule.mock.calls[0]).toStrictEqual(['db1', body])
  })

  it('restores without the database or backup id in the body', async () => {
    const body = { mode: 'new' as const, newName: 'copy' }
    const { result } = renderHook(() => useRestoreBackup(), { wrapper })
    await result.current.mutateAsync({ id: 'db1', backupId: 'b1', ...body })
    expect(live.restoreBackup.mock.calls[0]).toStrictEqual(['db1', 'b1', body])
  })
})
