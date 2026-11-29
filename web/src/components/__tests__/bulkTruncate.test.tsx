import { fireEvent, screen } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import { BulkTruncateDialog } from '~/components/BulkTruncate'
import { readFacts, truncateSet } from '~/lib/bulkTruncate'
import { renderWithProviders } from '~/test/render'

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
    expect(onRun).toHaveBeenCalledWith('TRUNCATE public.t0, public.t1, public.t2, public.t3, public.t4 CASCADE', 'crm/5 tables')
  })

  it('waits for a table too big to keep to be left out', () => {
    const big = readFacts([
      ['table', 't0', 'public.t0', '1', '8192', null, 'true', null], ['table', 't1', 'public.t1', '1', String(2 * 1024 ** 3), null, 'true', null],
      ['name', 't0', 'public.t0', null, null, null, null, null], ['name', 't1', 'public.t1', null, null, null, null, null],
    ])
    renderWithProviders(<BulkTruncateDialog state={{ tab: 'q1', set: truncateSet(['TRUNCATE public.t0', 'TRUNCATE public.t1'])!, facts: big }}
      db="crm" label="staging" onRun={vi.fn()} onClose={vi.fn()} />)
    expect(screen.queryByLabelText(/to go ahead/)).toBeNull()
    fireEvent.click(screen.getByLabelText(/Leave it out and empty the other 1/))
    expect(screen.getByLabelText(/to go ahead/)).toBeInTheDocument()
    expect(screen.getByText('crm/public.t0')).toBeInTheDocument()
  })
})
