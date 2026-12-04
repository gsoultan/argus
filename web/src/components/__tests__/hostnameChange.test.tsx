import { fireEvent, screen, waitFor } from '@testing-library/react'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { SettingsTab } from '~/components/server/SettingsTab'
import { assets } from '~/lib/seed'
import { renderWithProviders } from '~/test/render'
import type { HostnameAnswer } from '~/lib/hostnameApi'

/**
 * Changing a Linux server's own hostname from its Settings tab. The change is
 * only offered where the control plane would make it, and the button that
 * makes it stays off until the agent has said what it would change for the
 * name typed: a plan for web-02 must not be spent on web-03.
 */

const plan = vi.fn<(id: string, name: string) => Promise<HostnameAnswer>>()
const change = vi.fn()

vi.mock('~/lib/hostnameApi', async (orig) => ({
  ...(await orig<typeof import('~/lib/hostnameApi')>()),
  planHostname: (id: string, name: string) => plan(id, name),
  changeHostname: (...a: unknown[]) => change(...a),
}))

const linux = { ...assets.find((a) => a.protocol !== 'rdp' && a.kind !== 'android')!, tunnelConnected: true, controlHost: false }
const windows = assets.find((a) => a.protocol === 'rdp' && a.kind !== 'android')!

const answer = (name: string): HostnameAnswer => ({
  state: 'ok',
  agentName: 'web-01',
  argusName: `${name}.corp.example`,
  aliasCleared: 'web-01',
  server: {
    ok: true, before: 'web-01', tool: 'hostnamectl', cloudInit: '/etc/cloud/cloud.cfg.d/99-argus-hostname.cfg',
    hosts: [{ before: '127.0.1.1 web-01', after: `127.0.1.1\t${name}` }],
    commands: ['edit /etc/hosts as shown', `hostnamectl set-hostname --static --transient ${name}`],
  },
})

beforeEach(() => {
  plan.mockReset()
  change.mockReset()
})

describe('hostname on the server', () => {
  it('is offered on a Linux server to someone who may edit it', () => {
    renderWithProviders(<SettingsTab asset={linux} canEdit onEdit={() => {}} />)
    expect(screen.getByRole('button', { name: /change hostname/i })).toBeEnabled()
  })

  it('is not offered on Windows, on argus-control’s own server, or to someone who may not edit', () => {
    const { unmount } = renderWithProviders(<SettingsTab asset={windows} canEdit onEdit={() => {}} />)
    expect(screen.queryByText('Hostname on the server')).toBeNull()
    unmount()
    const r2 = renderWithProviders(<SettingsTab asset={{ ...linux, controlHost: true }} canEdit onEdit={() => {}} />)
    expect(screen.queryByText('Hostname on the server')).toBeNull()
    r2.unmount()
    renderWithProviders(<SettingsTab asset={linux} canEdit={false} onEdit={() => {}} />)
    expect(screen.queryByText('Hostname on the server')).toBeNull()
  })

  it('waits for the agent when it is not connected', () => {
    renderWithProviders(<SettingsTab asset={{ ...linux, tunnelConnected: false }} canEdit onEdit={() => {}} />)
    expect(screen.getByRole('button', { name: /change hostname/i })).toBeDisabled()
    expect(screen.getByText(/agent is not connected/i)).toBeInTheDocument()
  })

  it('changes nothing until the plan matches the name typed', async () => {
    plan.mockImplementation(async (_id, name) => answer(name))
    change.mockResolvedValue({ ...answer('web-02'), server: { ok: true, before: 'web-01', after: 'web-02' } })
    renderWithProviders(<SettingsTab asset={linux} canEdit onEdit={() => {}} />)
    fireEvent.click(screen.getByRole('button', { name: /change hostname/i }))

    const input = await screen.findByLabelText(/new hostname/i)
    const go = () => screen.getByTestId('hostname-change')
    fireEvent.change(input, { target: { value: 'Web 02' } })
    expect(screen.getByText(/lower case/i)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /^check$/i })).toBeDisabled()

    fireEvent.change(input, { target: { value: 'web-02' } })
    expect(go()).toBeDisabled()
    fireEvent.click(screen.getByRole('button', { name: /^check$/i }))
    expect(await screen.findByTestId('hostname-plan')).toHaveTextContent('web-01')
    expect(screen.getByTestId('hostname-hosts')).toHaveTextContent('127.0.1.1 web-01')
    expect(screen.getByText(/only repeats the old name/)).toBeInTheDocument()
    expect(go()).toBeEnabled()

    // Typing another name puts the plan aside.
    fireEvent.change(input, { target: { value: 'web-03' } })
    expect(go()).toBeDisabled()
    fireEvent.change(input, { target: { value: 'web-02' } })
    fireEvent.click(go())
    await waitFor(() => expect(change).toHaveBeenCalledWith(linux.id, { name: 'web-02', expect: 'web-01', keepArgusName: false }))
  })

  it('keeps the dialog open and says why when the agent refuses', async () => {
    plan.mockImplementation(async (_id, name) => answer(name))
    change.mockResolvedValue({ ...answer('web-02'), state: 'failed', error: 'the server is called db-07 now' })
    renderWithProviders(<SettingsTab asset={linux} canEdit onEdit={() => {}} />)
    fireEvent.click(screen.getByRole('button', { name: /change hostname/i }))
    fireEvent.change(await screen.findByLabelText(/new hostname/i), { target: { value: 'web-02' } })
    fireEvent.click(screen.getByRole('button', { name: /^check$/i }))
    await screen.findByTestId('hostname-plan')
    fireEvent.click(screen.getByTestId('hostname-change'))
    expect(await screen.findByText(/called db-07 now/)).toBeInTheDocument()
    expect(screen.getByText('Nothing was changed')).toBeInTheDocument()
  })
})
