import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import { DISCARD_ALL_SQL, DISCARD_SQL, RESTORE_SQL, TRASH_LIST_SQL, TrashNotice, TrashPanel } from '~/components/DatabaseTrash'
import type { Collected } from '~/components/DatabaseAdmin'
import { renderWithProviders } from '~/test/render'
import { notifyOk } from '~/lib/notify'

vi.mock('~/lib/notify', () => ({ notifyOk: vi.fn(), notifyError: vi.fn() }))

/**
 * What a DELETE, DROP or TRUNCATE put in the trash is said under its result
 * with Undo, and listed in the Trash panel with Restore. Putting something
 * back is one statement with the item's number as a parameter.
 */

describe('Trash', () => {
  it('offers Undo under a DELETE, and sends the restore', async () => {
    const collect = vi.fn(async (): Promise<Collected> => ({ cols: [], rows: [['1']] }))
    renderWithProviders(<TrashNotice collect={collect} canRestore busy={false}
      items={[{ id: 7, kind: 'rows', source: 'public.orders', rows: 3, expires: '2026-12-04T06:00:00Z' }]} />)
    expect(screen.getByText(/Deleted 3 rows from public.orders\. A copy is kept until/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Undo' }))
    await waitFor(() => expect(collect).toHaveBeenCalledWith(RESTORE_SQL, 1, ['7']))
    expect(await screen.findByText('Put back: public.orders.')).toBeInTheDocument()
  })

  it('offers nothing to put back at read access', () => {
    renderWithProviders(<TrashNotice collect={vi.fn()} canRestore={false} busy={false}
      items={[{ id: 8, kind: 'table', source: 'public.old', expires: '2026-11-11T06:00:00Z' }]} />)
    expect(screen.getByText(/Moved public.old to the trash until/)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Restore' })).toBeNull()
  })

  it('lists the trash and restores from it', async () => {
    const collect = vi.fn(async (sql: string): Promise<Collected> => sql === TRASH_LIST_SQL
      ? { cols: [], rows: [
          ['3', 'table', 'public.audit_old', '1200', '81920', 'ana_sari', '2026-11-04T06:00:00Z', '2026-11-11T06:00:00Z', null, null],
          ['2', 'rows', 'public.orders', '3', null, 'ana_sari', '2026-11-03T06:00:00Z', '2026-12-03T06:00:00Z', '2026-11-03T07:00:00Z', 'budi'],
        ] }
      : { cols: [], rows: [['3']] })
    renderWithProviders(<TrashPanel collect={collect} level="owner" narrow={false} onBack={vi.fn()} />)
    expect(await screen.findByText('public.audit_old')).toBeInTheDocument()
    expect(screen.getByText('Dropped table')).toBeInTheDocument()
    expect(screen.getByText('80 KB')).toBeInTheDocument()
    expect(screen.getByText('Put back by budi')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Restore' }))
    await waitFor(() => expect(collect).toHaveBeenCalledWith(RESTORE_SQL, 1, ['3']))
  })

  it('says when the database has no trash yet', async () => {
    const collect = vi.fn(async (): Promise<Collected> => ({ cols: [], rows: [], error: { error: 'schema "argus_trash_fn" does not exist' } }))
    renderWithProviders(<TrashPanel collect={collect} level="read" narrow onBack={vi.fn()} />)
    expect(await screen.findByText(/This database has no trash yet/)).toBeInTheDocument()
  })
})

describe('Trash, many tables at once', () => {
  it('says one line for a set and puts them all back in one go', async () => {
    const { RESTORE_GROUP_SQL } = await import('~/components/DatabaseTrash')
    const collect = vi.fn(async (): Promise<Collected> => ({ cols: [], rows: [['1'], ['2'], ['3'], ['4']] }))
    renderWithProviders(<TrashNotice collect={collect} canRestore busy={false}
      items={[11, 12, 13, 14].map((id) => ({ id, kind: 'empty', source: `public.t${id}`, rows: 5, expires: '2026-12-06T06:00:00Z' }))} />)
    expect(screen.getByText(/Emptied 4 tables in one transaction \(20 rows\)/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Put all back' }))
    await waitFor(() => expect(collect).toHaveBeenCalledWith(RESTORE_GROUP_SQL, 5, ['11']))
    expect(await screen.findByText('Put back: all 4 tables.')).toBeInTheDocument()
  })

  it('lists a set as one line in the panel', async () => {
    const row = (id: number, grp: number | null) => [String(id), 'empty', `public.t${id}`, '5', '8192', 'ana_sari', '2026-11-29T06:00:00Z', '2026-12-06T06:00:00Z', null, null, grp === null ? null : String(grp)]
    const collect = vi.fn(async (sql: string): Promise<Collected> => sql === TRASH_LIST_SQL
      ? { cols: [], rows: [row(21, 21), row(22, 21), row(23, 21), row(30, null)] }
      : { cols: [], rows: [] })
    renderWithProviders(<TrashPanel collect={collect} level="owner" narrow={false} onBack={vi.fn()} />)
    expect(await screen.findByText('3 emptied tables')).toBeInTheDocument()
    expect(screen.getByText('public.t21, public.t22, public.t23')).toBeInTheDocument()
    expect(screen.getAllByRole('button', { name: /Put all back|Restore/ })).toHaveLength(2)
  })
})

describe('Trash, deleted early', () => {
  const row = (id: number, grp: number | null) => [String(id), 'empty', `public.t${id}`, '5', String(1024 ** 3), 'ana_sari', '2026-11-29T06:00:00Z', '2026-12-06T06:00:00Z', null, null, grp === null ? null : String(grp)]
  const list = { cols: [], rows: [row(21, 21), row(22, 21), row(23, 21), row(30, null)] }

  it('deletes one entry now, a set in one statement, after the typed word', async () => {
    const collect = vi.fn(async (sql: string): Promise<Collected> => (sql === TRASH_LIST_SQL ? list : { cols: [], rows: [['21'], ['22'], ['23']] }))
    renderWithProviders(<TrashPanel collect={collect} level="owner" narrow={false} onBack={vi.fn()} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Delete public.t21, public.t22, public.t23 from Trash now' }))
    expect(screen.getByText(/can be put back afterwards/)).toBeInTheDocument()
    const go = screen.getByRole('button', { name: 'Delete now' })
    expect(go).toBeDisabled()
    fireEvent.change(screen.getByLabelText(/to go ahead/), { target: { value: 'delete' } })
    fireEvent.click(go)
    await waitFor(() => expect(collect).toHaveBeenCalledWith(DISCARD_SQL, 2001, ['{21,22,23}']))
  })

  it('empties the whole trash after its own phrase, and says what stayed', async () => {
    const collect = vi.fn(async (sql: string): Promise<Collected> => (sql === TRASH_LIST_SQL ? list : { cols: [], rows: [['21'], ['22'], ['23']] }))
    renderWithProviders(<TrashPanel collect={collect} level="owner" narrow={false} onBack={vi.fn()} />)
    fireEvent.click(await screen.findByRole('button', { name: 'Empty Trash' }))
    expect(screen.getByText(/This deletes 4 copies in this database's Trash \(4\.0 GB\) for good/)).toBeInTheDocument()
    const dialog = within(screen.getByRole('dialog'))
    fireEvent.change(dialog.getByLabelText(/to go ahead/), { target: { value: 'delete' } })
    expect(dialog.getByRole('button', { name: 'Empty Trash' })).toBeDisabled()
    fireEvent.change(dialog.getByLabelText(/to go ahead/), { target: { value: 'empty trash' } })
    fireEvent.click(dialog.getByRole('button', { name: 'Empty Trash' }))
    await waitFor(() => expect(collect).toHaveBeenCalledWith(DISCARD_ALL_SQL, 2001))
    await waitFor(() => expect(notifyOk).toHaveBeenCalledWith('Deleted from Trash', expect.stringMatching(/3 copies are gone for good.* 1 stayed: only someone who could have removed them/)))
  })

  it('offers neither at read access', async () => {
    const collect = vi.fn(async (): Promise<Collected> => list)
    renderWithProviders(<TrashPanel collect={collect} level="read" narrow={false} onBack={vi.fn()} />)
    expect(await screen.findByText('3 emptied tables')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Empty Trash' })).toBeNull()
    expect(screen.queryByRole('button', { name: /from Trash now/ })).toBeNull()
  })
})
