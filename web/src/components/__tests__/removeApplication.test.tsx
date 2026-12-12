import { describe, expect, it, vi, beforeEach } from 'vitest'
import { fireEvent, screen, waitFor } from '@testing-library/react'
import { renderWithProviders } from '~/test/render'
import type { SoftwarePreview } from '~/lib/softwareApi'
import type { Asset } from '~/types/domain'

const api = vi.hoisted(() => ({
  previewSoftware: vi.fn(),
  startSoftwareRun: vi.fn(),
}))
vi.mock('~/lib/softwareApi', async (orig) => ({ ...(await orig<typeof import('~/lib/softwareApi')>()), ...api }))

const { ConfirmPreview } = await import('~/components/server/InstalledSoftware')

/**
 * Removing a database server from the console: the person chooses to keep or
 * delete its data, sees which databases in Argus use it, and nothing is asked
 * for until the server's name is typed (and, to delete data, the loss
 * acknowledged).
 */
const asset = { id: 'a1', hostname: 'db1.example.com', protocol: 'ssh' } as unknown as Asset

function preview(over: Partial<SoftwarePreview> = {}, result: Partial<SoftwarePreview['result']> = {}): SoftwarePreview {
  return {
    id: 'p1', assetId: 'a1', action: 'remove', items: [{ name: 'postgresql-16' }], purge: false, startServices: false,
    needsApproval: false, createdBy: 'me', createdAt: new Date().toISOString(), expiresAt: new Date().toISOString(),
    dependents: [{ id: 'd1', name: 'app', engine: 'postgres', port: 5432, why: 'PostgreSQL on port 5432', backups: 0 }],
    ...over,
    result: {
      action: 'remove', changes: [{ kind: 'remove', name: 'postgresql-16', from: '16.4', asked: true }], purge_allowed: false,
      keeps_data: true, data_dirs: [{ path: '/var/lib/postgresql/16', package: 'postgresql-16', size_kb: 2048 }], hash: 'h',
      ...result,
    },
  }
}

describe('ConfirmPreview for an application', () => {
  beforeEach(() => {
    api.previewSoftware.mockReset()
    api.startSoftwareRun.mockReset()
    api.startSoftwareRun.mockResolvedValue({ id: 'r1', state: 'queued' })
  })

  it('keeps the data by default and says where it stays', () => {
    renderWithProviders(<ConfirmPreview asset={asset} preview={preview()} apps={[]} onClose={() => {}} />)
    expect(screen.getByText('Keep its data')).toBeTruthy()
    expect(screen.getAllByText(/\/var\/lib\/postgresql\/16/).length).toBeGreaterThan(0)
    expect(screen.queryByLabelText(/Also delete its configuration/)).toBeNull()
  })

  it('previews again with deleteData when the person picks deleting', async () => {
    api.previewSoftware.mockResolvedValue(preview({ id: 'p2', deleteData: true, purge: true }, { delete_data: true, purge_allowed: true }))
    renderWithProviders(<ConfirmPreview asset={asset} preview={preview()} apps={[]} onClose={() => {}} />)
    fireEvent.click(screen.getByText('Delete its data too'))
    await waitFor(() => expect(api.previewSoftware).toHaveBeenCalledWith('a1', expect.objectContaining({ action: 'remove', deleteData: true })))
  })

  it('asks for the loss to be acknowledged before deleting data', async () => {
    renderWithProviders(<ConfirmPreview asset={asset} preview={preview({ deleteData: true, purge: true }, { delete_data: true })} apps={[]} onClose={() => {}} />)
    const go = () => screen.getByRole('button', { name: 'Remove and delete data' }) as HTMLButtonElement
    fireEvent.change(screen.getByLabelText('Type the server name to confirm'), { target: { value: 'db1' } })
    expect(go().disabled).toBe(true)
    fireEvent.click(screen.getByLabelText(/I understand the data is deleted for good/))
    expect(go().disabled).toBe(false)
    fireEvent.click(go())
    await waitFor(() => expect(api.startSoftwareRun).toHaveBeenCalledWith('a1', 'p1', ['d1']))
  })

  it('leaves entries with backups in Argus unless ticked', async () => {
    const pv = preview({ dependents: [{ id: 'd1', name: 'app', engine: 'postgres', port: 5432, why: 'PostgreSQL on port 5432', backups: 3 }] })
    renderWithProviders(<ConfirmPreview asset={asset} preview={pv} apps={[]} onClose={() => {}} />)
    expect(screen.getByText(/A database in Argus uses this/)).toBeTruthy()
    const retire = screen.getByLabelText(/Remove it from Argus when the removal finishes/) as HTMLInputElement
    expect(retire.checked).toBe(false)
    fireEvent.change(screen.getByLabelText('Type the server name to confirm'), { target: { value: 'db1' } })
    fireEvent.click(screen.getByRole('button', { name: 'Remove' }))
    await waitFor(() => expect(api.startSoftwareRun).toHaveBeenCalledWith('a1', 'p1'))
  })
})
