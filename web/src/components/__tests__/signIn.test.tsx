import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MantineProvider } from '@mantine/core'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { SignIn } from '~/components/SignIn'
import type { Identity } from '~/lib/live'
import { theme } from '~/theme'

/**
 * The sign-in form asks for an address and a password, and nothing else.
 * It used to ask for an organization's short name once a second
 * organization existed; the control plane now finds it from the address.
 */

const api = vi.hoisted(() => ({ passwordLogin: vi.fn(), whoami: vi.fn(), verifyMFA: vi.fn() }))
vi.mock('~/lib/live', async (orig) => ({
  ...(await orig<typeof import('~/lib/live')>()),
  ...api,
}))

const identity: Identity = { authenticated: false, passwordEnabled: true, accountsExist: true, multiOrg: true }

function renderIt(onSignedIn = vi.fn()) {
  render(<MantineProvider theme={theme}><SignIn identity={identity} onSignedIn={onSignedIn} /></MantineProvider>)
  return onSignedIn
}

function submit() {
  fireEvent.change(screen.getByLabelText('Email'), { target: { value: 'ana@northwind.id' } })
  fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'correct horse' } })
  fireEvent.click(screen.getByRole('button', { name: 'Sign in' }))
}

afterEach(() => vi.clearAllMocks())

describe('SignIn', () => {
  it('does not ask for an organization, however many there are', () => {
    renderIt()
    expect(screen.queryByLabelText('Organization')).toBeNull()
    expect(screen.getByLabelText('Email')).toBeTruthy()
  })

  it('signs in with only the address and the password', async () => {
    api.passwordLogin.mockResolvedValue({ authenticated: true })
    api.whoami.mockResolvedValue({ authenticated: true, org: { id: 'x', slug: 'acme', name: 'Acme', default: false } })
    const done = renderIt()
    submit()
    await waitFor(() => expect(done).toHaveBeenCalled())
    expect(api.passwordLogin).toHaveBeenCalledWith('ana@northwind.id', 'correct horse')
  })

  it('opens Global when the control plane signed a super administrator in there', async () => {
    api.passwordLogin.mockResolvedValue({ authenticated: true })
    api.whoami.mockResolvedValue({ authenticated: true, org: { id: 'g', slug: 'global', name: 'Global', default: false, global: true } })
    const replace = vi.fn()
    vi.stubGlobal('location', { ...window.location, replace })
    const done = renderIt()
    submit()
    await waitFor(() => expect(replace).toHaveBeenCalledWith('/global'))
    expect(done).not.toHaveBeenCalled()
    vi.unstubAllGlobals()
  })
})
