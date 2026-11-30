import { fireEvent, screen } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import { BulkTruncateDialog, NoRoomDialog } from '~/components/BulkTruncate'
import { readFacts, truncateSet } from '~/lib/bulkTruncate'
import { renderWithProviders } from '~/test/render'

// The backup step, as a button that says what it was asked for.
vi.mock('~/components/WriteCheck', async (orig) => ({
  ...(await orig<typeof import('~/components/WriteCheck')>()),
  BackupFirst: ({ label, disabled, onGo, freshMs, required }: { label: string; disabled: boolean; onGo: () => void; freshMs?: number; required?: boolean }) => (
    <button type="button" disabled={disabled} onClick={onGo} data-fresh={freshMs} data-required={String(Boolean(required))}>{label}</button>
  ),
}))

/**
 * A script of TRUNCATEs is confirmed once: the button waits for the phrase,
 * which is the count, and sends one TRUNCATE without the extension's table.
 */

const set = truncateSet(Array.from({ length: 5 }, (_, i) => `TRUNCATE public.t${i} CASCADE;`).concat('TRUNCATE public.spatial_ref_sys CASCADE;'))!
const facts = readFacts([
  ...Array.from({ length: 5 }, (_, i) => ['table', `t${i}`, `public.t${i}`, '100', '8192', null, 'true', null]),
  ['table', 'spatial_ref_sys', 'public.spatial_ref_sys', '8500', '7000000', 'postgis', 'true', null],
  ['table', 'audit_trails', null, '7', '8192', null, 'true', null],
  ...Array.from({ length: 5 }, (_, i) => ['name', `t${i}`, `public.t${i}`, null, null, null, null, null]),
  ['name', 'spatial_ref_sys', 'public.spatial_ref_sys', null, null, null, null, null],
  ['edge', 'audit_trails', null, null, null, null, null, 't0'],
])

describe('BulkTruncateDialog', () => {
  it('asks once for the count, and runs one TRUNCATE without the extension’s table', () => {
    const onRun = vi.fn()
    renderWithProviders(<BulkTruncateDialog state={{ tab: 'q1', set, facts }} db="crm" label="production" onRun={onRun} onClose={vi.fn()} />)
    expect(screen.getByText('Empty 6 tables?')).toBeInTheDocument()
    expect(screen.getByText(/Left out: public.spatial_ref_sys\./)).toBeInTheDocument()
    expect(screen.getByText(/CASCADE also empties 1 table your script does not name/)).toBeInTheDocument()
    const go = screen.getByRole('button', { name: 'Empty 6 tables' })
    expect(go).toBeDisabled()
    fireEvent.change(screen.getByLabelText(/to go ahead/), { target: { value: 'crm/5 table' } })
    expect(go).toBeDisabled()
    fireEvent.change(screen.getByLabelText(/to go ahead/), { target: { value: 'crm/5 tables' } })
    fireEvent.click(go)
    expect(onRun).toHaveBeenCalledWith('TRUNCATE public.t0, public.t1, public.t2, public.t3, public.t4 CASCADE', 'crm/5 tables', expect.any(Number))
  })

  const big = readFacts([
    ['table', 't0', 'public.t0', '1', '8192', null, 'true', null], ['table', 't1', 'public.t1', '1', String(2 * 1024 ** 3), null, 'true', null],
    ['name', 't0', 'public.t0', null, null, null, null, null], ['name', 't1', 'public.t1', null, null, null, null, null],
  ])
  const bigSet = truncateSet(['TRUNCATE public.t0', 'TRUNCATE public.t1'])!

  it('lets the person continue without a copy when Trash cannot keep one, with its own phrase', () => {
    const onRun = vi.fn()
    renderWithProviders(<BulkTruncateDialog state={{ tab: 'q1', set: bigSet, facts: big }} db="crm" label="development" databaseId="d1" canBackup onRun={onRun} onClose={vi.fn()} />)
    expect(screen.getByText(/public.t1 is over 1 GB, too big for Trash to keep a copy of/)).toBeInTheDocument()
    expect(screen.queryByLabelText(/to go ahead/)).toBeNull()
    fireEvent.click(screen.getByLabelText(/Continue without a copy/))
    expect(screen.getByText(/This cannot be undone from Argus/)).toBeInTheDocument()
    expect(screen.getByText('crm/public.t0, public.t1 without a copy')).toBeInTheDocument()
    fireEvent.change(screen.getByLabelText(/to go ahead/), { target: { value: 'crm/public.t0, public.t1 without a copy' } })
    // A backup from the last hour first, and no going on without it.
    const go = screen.getByRole('button', { name: 'Empty 2 tables without a copy' })
    expect(go.dataset.fresh).toBe(String(3600 * 1000))
    expect(go.dataset.required).toBe('true')
    fireEvent.click(go)
    expect(onRun).toHaveBeenCalledWith('TRUNCATE public.t0, public.t1', 'crm/public.t0, public.t1 without a copy', undefined)
  })

  it('needs someone who can take the backup', () => {
    renderWithProviders(<BulkTruncateDialog state={{ tab: 'q1', set: bigSet, facts: big }} db="crm" label="development" onRun={vi.fn()} onClose={vi.fn()} />)
    fireEvent.click(screen.getByLabelText(/Continue without a copy/))
    expect(screen.getByRole('button', { name: 'Empty 2 tables' })).toBeDisabled()
    expect(screen.getByText(/only an owner or DBA can take/)).toBeInTheDocument()
  })

  it('never offers it where changes wait for approval', () => {
    renderWithProviders(<BulkTruncateDialog state={{ tab: 'q1', set: bigSet, facts: big }} db="crm" label="production" needsApproval onRun={vi.fn()} onClose={vi.fn()} />)
    expect(screen.queryByLabelText(/Continue without a copy/)).toBeNull()
    expect(screen.getByText(/Trash always keeps a copy here/)).toBeInTheDocument()
    expect(screen.queryByLabelText(/to go ahead/)).toBeNull()
  })
})

describe('NoRoomDialog', () => {
  const state = { tab: 'q1', sql: 'TRUNCATE public.events', why: 'A copy of these tables needs about 9 GB, and the database server\'s disk has 3 GB to spare, so nothing was emptied', confirm: 'crm/public.events', script: true }
  it('says why, warns, and stops', () => {
    const onStop = vi.fn()
    renderWithProviders(<NoRoomDialog state={state} label="development" onContinue={vi.fn()} onStop={onStop} />)
    expect(screen.getByText(/needs about 9 GB/)).toBeInTheDocument()
    expect(screen.getByText(/this cannot be undone from Argus/)).toBeInTheDocument()
    // No way to take the backup first: continuing waits for someone who can.
    expect(screen.getByRole('button', { name: 'Continue without a copy' })).toBeDisabled()
    fireEvent.click(screen.getByRole('button', { name: 'Stop' }))
    expect(onStop).toHaveBeenCalled()
  })
  it('continues after the backup', () => {
    const onContinue = vi.fn()
    renderWithProviders(<NoRoomDialog state={state} label="development" databaseId="d1" canBackup onContinue={onContinue} onStop={vi.fn()} />)
    const go = screen.getByRole('button', { name: 'Continue without a copy' })
    expect(go.dataset.required).toBe('true')
    fireEvent.click(go)
    expect(onContinue).toHaveBeenCalled()
  })
  it('offers only Stop where changes wait for approval', () => {
    renderWithProviders(<NoRoomDialog state={state} label="production" needsApproval onContinue={vi.fn()} onStop={vi.fn()} />)
    expect(screen.queryByRole('button', { name: 'Continue without a copy' })).toBeNull()
    expect(screen.getByText(/Trash always keeps a copy here/)).toBeInTheDocument()
  })
})
