import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { UpdatesTab, heldBy, windowText } from '~/components/server/UpdatesTab'
import { PackageUpdateSettings } from '~/components/PackageUpdateSettings'
import { PackageFleetCard } from '~/components/PackageFleet'
import type { PackageFleetRow, PackagePolicy, PackageRun, PackagesView } from '~/lib/live'
import { cdcCalls } from '~/lib/cdcApi'
import { theme } from '~/theme'
import type { Asset, CDCServer, CDCSlot, Database } from '~/types/domain'

/**
 * Operating system updates on a server's page and in Settings: what is
 * waiting, what is held back, what a press installs, and who may press.
 */

const live = vi.hoisted(() => ({
  assetPackages: vi.fn(),
  checkPackages: vi.fn(),
  startPackageRun: vi.fn(),
  decidePackageRun: vi.fn(),
  packageRun: vi.fn(),
  packagePolicy: vi.fn(),
  savePackagePolicy: vi.fn(),
  packageFleet: vi.fn(),
  startPackageRuns: vi.fn(),
  resumeReleaseUpgrades: vi.fn(),
}))

const dbs = vi.hoisted(() => ({ databasesOnAsset: vi.fn() }))

vi.mock('~/lib/live', async (orig) => ({
  ...(await orig<typeof import('~/lib/live')>()),
  isConfigured: () => true,
  ...dbs,
}))

vi.mock('~/lib/packageApi', async (orig) => ({
  ...(await orig<typeof import('~/lib/packageApi')>()),
  ...live,
}))

const soft = vi.hoisted(() => ({ previewSoftware: vi.fn() }))

vi.mock('~/lib/softwareApi', async (orig) => ({
  ...(await orig<typeof import('~/lib/softwareApi')>()),
  ...soft,
}))

vi.mock('~/components/links', () => ({
  AnchorLink: ({ children }: { children: React.ReactNode }) => <a href="/assets">{children}</a>,
  ButtonLink: ({ children, params, search }: { children: React.ReactNode; params: { dbId: string }; search: Record<string, string> }) => (
    <a href={`/databases/${params.dbId}?${new URLSearchParams(search)}`}>{children}</a>
  ),
}))

const asset = { id: 'a1', hostname: 'web-01', protocol: 'ssh' } as Asset

const rule = {
  position: 0, tag: '', mode: 'notify' as const, windowDays: [0], windowStartMinute: 120, windowMinutes: 120,
  reboot: 'never' as const, needsApproval: false,
}

const view = (over: Partial<PackagesView> = {}): PackagesView => ({
  hostname: 'web-01', enrolled: true, reported: true, supported: true, canReboot: true, canUpgradeRelease: true,
  checking: false, checkAsked: false,
  report: {
    checked_at: new Date().toISOString(), manager: 'apt', supported: true, utc_offset_minutes: 0,
    updates: [
      { name: 'openssl', installed: '3.0.13-0ubuntu3.4', available: '3.0.13-0ubuntu3.5', security: true, origin: 'noble-security' },
      { name: 'vim', installed: '2:9.1.0016-1ubuntu7.5', available: '2:9.1.0016-1ubuntu7.6', origin: 'noble-updates' },
      { name: 'postgresql-16', installed: '16.4', available: '16.6', security: true },
      { name: 'linux-image-6.8.0-50-generic', available: '6.8.0-50.51', new: true, reboot: true },
    ],
  },
  rule, holds: ['postgresql*'], nextWindow: null, runs: [], ...over,
})

const runOf = (over: Partial<PackageRun>): PackageRun => ({
  id: 'r1', hostname: 'web-01', assetHostname: 'web-01', mode: 'all', packages: [], holds: [], reboot: 'never',
  trigger: 'manual', state: 'queued', requestedBy: 'ada@example.com', requestedAt: new Date().toISOString(),
  decidedBy: null, decidedAt: null, sentAt: null, startedAt: null, finishedAt: null, updatedAt: new Date().toISOString(),
  step: '', message: '', planned: 0, upgraded: [], restarted: [], rebootRequired: false, rebooted: false,
  batchId: null, batchPosition: null, ...over,
})

function renderWith(node: React.ReactNode, email = 'grace@example.com', alone = false) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  qc.setQueryData(['me'], { email, role: 'admin' })
  qc.setQueryData(['approvals', 'self'], { requests: false, runs: alone, phrase: 'approve my own request' })
  render(
    <QueryClientProvider client={qc}>
      <MantineProvider theme={theme}>{node}</MantineProvider>
    </QueryClientProvider>,
  )
}

afterEach(() => vi.clearAllMocks())

describe('helpers', () => {
  it('matches holds as the agent does, by full name and by name before the architecture', () => {
    expect(heldBy('postgresql-16', ['postgresql*'])).toBe('postgresql*')
    expect(heldBy('curl.x86_64', ['curl'])).toBe('curl')
    expect(heldBy('openssl', ['postgresql*'])).toBeUndefined()
    expect(heldBy('a+b', ['a+b'])).toBe('a+b')
  })
  it('says a window in words', () => {
    expect(windowText({ windowDays: [0, 3], windowStartMinute: 120, windowMinutes: 120 })).toBe('Sun, Wed 02:00–04:00')
    expect(windowText({ windowDays: [0, 1, 2, 3, 4, 5, 6], windowStartMinute: 1380, windowMinutes: 180 })).toBe('Daily 23:00–02:00')
  })
})

describe('UpdatesTab', () => {
  it('shows what is waiting, with held and pulled-in packages left unticked', async () => {
    live.assetPackages.mockResolvedValue(view())
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText('openssl')).toBeTruthy()
    expect(screen.getByText('Held · postgresql*')).toBeTruthy()
    expect((screen.getByLabelText('Install openssl') as HTMLInputElement).checked).toBe(true)
    expect((screen.getByLabelText('Install postgresql-16') as HTMLInputElement).checked).toBe(false)
    expect((screen.getByLabelText('Install linux-image-6.8.0-50-generic') as HTMLInputElement).checked).toBe(false)
    expect(screen.getByRole('button', { name: 'Update 2 packages' })).toBeTruthy()
    expect(screen.getByText('Will be needed')).toBeTruthy()
  })

  // The look that failed on 2026-12-12: the installer's country mirror
  // stopped answering, and only a hand edit of sources.list fixed it.
  it('offers to point apt at the main archive when the country mirror is down', async () => {
    const v = view()
    v.report!.error = 'apt could not reach the mirror id.archive.ubuntu.com (Could not connect to id.archive.ubuntu.com:80), ' +
      'so what is waiting is not known. archive.ubuntu.com answers; Argus can point apt at it instead'
    v.report!.apt_sources = {
      fingerprint: 'e'.repeat(64),
      mirror: { host: 'id.archive.ubuntu.com', to: 'archive.ubuntu.com', why: 'Could not connect to id.archive.ubuntu.com:80',
        files: ['sources.list'] },
    }
    live.assetPackages.mockResolvedValue(v)
    live.startPackageRun.mockResolvedValue(runOf({ mode: 'apt_sources_fix' as PackageRun['mode'] }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText('The mirror id.archive.ubuntu.com is not answering')).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Use archive.ubuntu.com…' }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText(/If apt still cannot read archive.ubuntu.com, the files are put back/)).toBeTruthy()
    fireEvent.click(within(dialog).getByRole('button', { name: 'Use archive.ubuntu.com instead of id.archive.ubuntu.com' }))
    await waitFor(() => expect(live.startPackageRun).toHaveBeenCalledWith('a1',
      { mode: 'apt_sources_fix', reboot: 'never', expect: 'e'.repeat(64) }))
  })

  it('names a source apt could not reach, still lists the rest, and offers to turn it off', async () => {
    const v = view()
    v.report!.apt_sources = {
      fingerprint: 'f'.repeat(64),
      unreachable: [{
        url: 'https://download.keydb.dev/keydb-ppa/./InRelease', host: 'download.keydb.dev',
        why: 'Could not connect to download.keydb.dev:443 (18.221.162.228), connection timed out.',
        file: 'sources.list.d/keydb.list', movable: true,
      }],
    }
    live.assetPackages.mockResolvedValue(v)
    live.startPackageRun.mockResolvedValue(runOf({ mode: 'apt_sources_fix' as PackageRun['mode'] }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText('apt could not reach download.keydb.dev')).toBeTruthy()
    expect(screen.getByText('openssl')).toBeTruthy()
    expect(screen.queryByText(/The last look failed/)).toBeNull()
    // Its own full stop is not doubled by the sentence around it.
    expect(screen.queryByText(/timed out\.\./)).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: 'Turn off download.keydb.dev…' }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText(/Turns off download.keydb.dev/)).toBeTruthy()
    fireEvent.click(within(dialog).getByRole('button', { name: 'Turn off download.keydb.dev' }))
    await waitFor(() => expect(live.startPackageRun).toHaveBeenCalledWith('a1',
      { mode: 'apt_sources_fix', reboot: 'never', expect: 'f'.repeat(64) }))
  })

  // The look that failed on a server upgraded to 26.04: its Redis entry
  // named noble at https://redis.io, the website. Argus said to point it at
  // resolute without asking; Redis's repository is packages.redis.io/deb.
  it('says where a refused third-party source is served and offers to point it there', async () => {
    const v = view()
    v.report!.apt_sources = {
      fingerprint: 'e'.repeat(64),
      refused: [{
        uri: 'https://redis.io', host: 'redis.io', suites: ['noble'], release: 'resolute',
        file: 'sources.list.d/redis.list', address: 'https://packages.redis.io/deb', want: 'resolute',
        asked: true, action: 'point',
      }],
    }
    live.assetPackages.mockResolvedValue(v)
    live.startPackageRun.mockResolvedValue(runOf({ mode: 'apt_sources_fix' as PackageRun['mode'] }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText('apt skipped redis.io')).toBeTruthy()
    expect(screen.getByText(/which serves resolute, the release this server runs/)).toBeTruthy()
    expect(screen.getByText('openssl')).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Point redis.io at resolute…' }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText(/put back/)).toBeTruthy()
    fireEvent.click(within(dialog).getByRole('button', { name: 'Point redis.io at resolute' }))
    await waitFor(() => expect(live.startPackageRun).toHaveBeenCalledWith('a1',
      { mode: 'apt_sources_fix', reboot: 'never', expect: 'e'.repeat(64) }))
  })

  // The look that failed on 2026-12-07: Docker's entry trusted a key apt
  // did not have, and the whole look failed over it, so the list shown was
  // the one from before. Now it is a warning, the rest is listed, and the
  // fix installs Docker's key.
  it('names a source apt could not check, still lists the rest, and offers to install its key', async () => {
    const v = view()
    v.report!.apt_sources = {
      fingerprint: 'd'.repeat(64),
      unsigned: [{
        uri: 'https://download.docker.com/linux/ubuntu', host: 'download.docker.com', suite: 'noble', problem: 'missing',
        keys: ['7EA0A9C3F273FCD8'], why: 'The following signatures couldn\'t be verified because the public key is not available: NO_PUBKEY 7EA0A9C3F273FCD8',
        file: 'sources.list.d/docker.list', signed_by: '/etc/apt/keyrings/docker.gpg',
        key_url: 'https://download.docker.com/linux/ubuntu/gpg', key_file: '/etc/apt/keyrings/argus-download.docker.com.asc',
        action: 'key',
      }],
    }
    live.assetPackages.mockResolvedValue(v)
    live.startPackageRun.mockResolvedValue(runOf({ mode: 'apt_sources_fix' as PackageRun['mode'] }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText('apt skipped download.docker.com: its signature could not be checked')).toBeTruthy()
    expect(screen.getByText(/apt does not have the key it is signed with/)).toBeTruthy()
    expect(screen.getByText('openssl')).toBeTruthy()
    expect(screen.queryByText(/The last look failed/)).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: "Install download.docker.com's key…" }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText(/The key is refused unless it holds/)).toBeTruthy()
    fireEvent.click(within(dialog).getByRole('button', { name: "Install download.docker.com's signing key" }))
    await waitFor(() => expect(live.startPackageRun).toHaveBeenCalledWith('a1',
      { mode: 'apt_sources_fix', reboot: 'never', expect: 'd'.repeat(64) }))
  })

  it('offers only to turn off an unchecked source whose key Argus does not know', async () => {
    const v = view()
    v.report!.apt_sources = {
      fingerprint: 'c'.repeat(64),
      unsigned: [{
        uri: 'https://apt.example.com/repo', host: 'apt.example.com', suite: 'noble', problem: 'expired',
        keys: ['8D81803C0EBFCD88'], file: 'sources.list.d/vendor.list', action: 'off',
      }],
    }
    live.assetPackages.mockResolvedValue(v)
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText(/has expired in apt's copy/)).toBeTruthy()
    expect(screen.getByText(/can only turn the source off/)).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Turn off apt.example.com…' })).toBeTruthy()
  })

  it('says why a refused source is left to a person', async () => {
    const v = view()
    v.report!.apt_sources = {
      fingerprint: 'e'.repeat(64),
      refused: [{
        uri: 'https://apt.example.com/repo', host: 'apt.example.com', suites: ['noble'], release: 'resolute',
        file: 'sources.list', asked: true,
        why_not: 'it is in /etc/apt/sources.list, beside the system\'s own sources; turn it off there by hand',
      }],
    }
    live.assetPackages.mockResolvedValue(v)
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText(/Not offered here: it is in \/etc\/apt\/sources.list/)).toBeTruthy()
    expect(screen.queryByRole('button', { name: /Point|Turn off|Fix/ })).toBeNull()
  })

  it('does not call a server up to date when the last look failed', async () => {
    const v = view()
    v.report!.updates = []
    v.report!.error = 'apt could not refresh its lists.'
    live.assetPackages.mockResolvedValue(v)
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText('Nothing was waiting at the last look that worked.')).toBeTruthy()
    expect(screen.queryByText(/up to date/)).toBeNull()
    expect(screen.getByText(/The last look failed: apt could not refresh its lists\. This list/)).toBeTruthy()
  })

  it('says which hung apt the last look stopped to free its lock', async () => {
    const v = view()
    v.report!.apt_stopped = 'Argus stopped process 531576 (apt-get -qq -y update), running for 31 days, which had held apt\'s lock.'
    live.assetPackages.mockResolvedValue(v)
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText(/apt was stuck, so before looking Argus stopped process 531576 \(apt-get -qq -y update\), running for 31 days/)).toBeTruthy()
  })

  it('installs security updates only, rebooting if asked', async () => {
    live.assetPackages.mockResolvedValue(view())
    live.startPackageRun.mockResolvedValue(runOf({}))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    fireEvent.click(await screen.findByRole('button', { name: 'Security only' }))
    const dialog = await screen.findByRole('dialog')
    // postgresql-16 is a security update, but held: one goes.
    expect(within(dialog).getByText(/Install 1 security update on web-01/)).toBeTruthy()
    fireEvent.click(within(dialog).getByLabelText('Reboot at the end of the run'))
    fireEvent.click(within(dialog).getByRole('button', { name: 'Install 1 security update' }))
    await waitFor(() => expect(live.startPackageRun).toHaveBeenCalledWith('a1', { mode: 'security', reboot: 'if_needed' }))
  })

  it('installs everything waiting as "all", and a hand-picked held package by name', async () => {
    live.assetPackages.mockResolvedValue(view())
    live.startPackageRun.mockResolvedValue(runOf({}))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    fireEvent.click(await screen.findByRole('button', { name: 'Update 2 packages' }))
    fireEvent.click(within(await screen.findByRole('dialog')).getByRole('button', { name: /Install all 2/ }))
    await waitFor(() => expect(live.startPackageRun).toHaveBeenCalledWith('a1', { mode: 'all', reboot: 'never' }))

    live.startPackageRun.mockClear()
    fireEvent.click(screen.getByLabelText('Install vim'))
    fireEvent.click(screen.getByLabelText('Install postgresql-16'))
    fireEvent.click(screen.getByRole('button', { name: 'Update 2 packages' }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText(/Picked by hand although held: postgresql-16/)).toBeTruthy()
    fireEvent.click(within(dialog).getByRole('button', { name: 'Install 2 packages' }))
    await waitFor(() => expect(live.startPackageRun).toHaveBeenCalledWith('a1',
      { mode: 'selected', reboot: 'never', packages: ['openssl', 'postgresql-16'] }))
  })

  it('offers nothing to install to someone who may not', async () => {
    live.assetPackages.mockResolvedValue(view())
    renderWith(<UpdatesTab asset={asset} canEdit={false} />)
    expect(await screen.findByText('openssl')).toBeTruthy()
    expect(screen.queryByRole('button', { name: /Update/ })).toBeNull()
    expect(screen.queryByRole('button', { name: 'Check now' })).toBeNull()
    expect(screen.queryByLabelText('Install openssl')).toBeNull()
  })

  it('says why updates are not available', async () => {
    live.assetPackages.mockResolvedValue(view({ reported: false, report: null }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText(/too old to report operating system updates/)).toBeTruthy()
    expect(screen.queryByRole('button', { name: /Update/ })).toBeNull()
  })

  it('repeats what the agent says when it cannot update the server', async () => {
    live.assetPackages.mockResolvedValue(view({ supported: false, reason: 'the agent does not run as root', report: null }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText(/not available on this server: the agent does not run as root/)).toBeTruthy()
  })

  it('is for Linux servers', async () => {
    renderWith(<UpdatesTab asset={{ ...asset, protocol: 'rdp' } as Asset} canEdit />)
    expect(await screen.findByText(/for Linux servers/)).toBeTruthy()
    expect(live.assetPackages).not.toHaveBeenCalled()
  })

  it('shows a run going, and does not start another meanwhile', async () => {
    live.assetPackages.mockResolvedValue(view({
      runs: [runOf({ state: 'running', step: 'install', planned: 2, message: 'installing 2 packages', sentAt: new Date().toISOString() })],
    }))
    live.packageRun.mockResolvedValue(runOf({ state: 'running', log: 'Unpacking openssl (3.0.13-0ubuntu3.5) ...' }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText('Install 2 packages')).toBeTruthy()
    expect(await screen.findByText(/Unpacking openssl/)).toBeTruthy()
    expect((screen.getByRole('button', { name: 'Update 2 packages' }) as HTMLButtonElement).disabled).toBe(true)
    // A run the server has started cannot be taken back.
    expect(screen.queryByRole('button', { name: 'Cancel run' })).toBeNull()
  })

  it('lets another admin approve a run, but not the one who asked', async () => {
    live.assetPackages.mockResolvedValue(view({ runs: [runOf({ state: 'awaiting_approval' })] }))
    live.decidePackageRun.mockResolvedValue(runOf({ state: 'queued' }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    fireEvent.click(await screen.findByRole('button', { name: 'Approve' }))
    await waitFor(() => expect(live.decidePackageRun).toHaveBeenCalledWith('r1', 'approve', undefined))
  })

  it('does not offer approval to the one who asked', async () => {
    live.assetPackages.mockResolvedValue(view({ runs: [runOf({ state: 'awaiting_approval' })] }))
    renderWith(<UpdatesTab asset={asset} canEdit />, 'ada@example.com')
    expect(await screen.findByText('Waiting for approval')).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Approve' })).toBeNull()
    expect(screen.queryByRole('button', { name: 'Approve my own' })).toBeNull()
    expect(screen.getByRole('button', { name: 'Cancel run' })).toBeTruthy()
  })

  it('lets the only admin approve their own run, once they type the phrase', async () => {
    live.assetPackages.mockResolvedValue(view({ runs: [runOf({ state: 'awaiting_approval' })] }))
    live.decidePackageRun.mockResolvedValue(runOf({ state: 'queued' }))
    renderWith(<UpdatesTab asset={asset} canEdit />, 'ada@example.com', true)
    expect(screen.queryByRole('button', { name: 'Approve' })).toBeNull()
    fireEvent.click(await screen.findByRole('button', { name: 'Approve my own' }))
    const approve = await screen.findByRole('button', { name: 'Approve' })
    expect((approve as HTMLButtonElement).disabled).toBe(true)
    fireEvent.change(screen.getByLabelText(/to confirm/), { target: { value: 'approve my own request' } })
    expect((approve as HTMLButtonElement).disabled).toBe(false)
    fireEvent.click(approve)
    await waitFor(() => expect(live.decidePackageRun).toHaveBeenCalledWith('r1', 'approve', 'approve my own request'))
  })
})

describe('Reboot', () => {
  const needs = (over: Partial<PackagesView> = {}) => {
    const v = view(over)
    return { ...v, report: { ...v.report!, reboot_required: true } }
  }

  it('says not to reboot, with no reboot button, while dpkg has packages half configured', async () => {
    const v = needs()
    live.assetPackages.mockResolvedValue({ ...v, report: { ...v.report!, unfinished: ['grub-pc'] } })
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText('Do not reboot this server yet')).toBeTruthy()
    expect(screen.getByText('Not yet')).toBeTruthy()
    expect(screen.getByText('sudo dpkg-reconfigure grub-pc')).toBeTruthy()
    expect(screen.queryByText('This server needs a reboot')).toBeNull()
    expect(screen.queryByRole('button', { name: 'Reboot now…' })).toBeNull()
  })

  it('finishes half-configured packages from the warning, without rebooting', async () => {
    const v = needs()
    live.assetPackages.mockResolvedValue({ ...v, report: { ...v.report!, unfinished: ['grub-gfxpayload-lists', 'grub-pc'] } })
    live.startPackageRun.mockResolvedValue(runOf({ mode: 'all', reboot: 'never' }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    fireEvent.click(await screen.findByRole('button', { name: 'Finish configuring…' }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText(/only that disk/)).toBeTruthy()
    fireEvent.click(within(dialog).getByRole('button', { name: 'Finish configuring' }))
    await waitFor(() => expect(live.startPackageRun).toHaveBeenCalledWith('a1', { mode: 'all', reboot: 'never' }))
  })

  it('offers no finishing button to someone who cannot change the server', async () => {
    const v = needs()
    live.assetPackages.mockResolvedValue({ ...v, report: { ...v.report!, unfinished: ['grub-pc'] } })
    renderWith(<UpdatesTab asset={asset} canEdit={false} />)
    expect(await screen.findByText('Do not reboot this server yet')).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Finish configuring…' })).toBeNull()
  })

  it('says a reboot is needed where it shows, and reboots after asking', async () => {
    live.assetPackages.mockResolvedValue(needs())
    live.startPackageRun.mockResolvedValue(runOf({ mode: 'reboot', reboot: 'if_needed' }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText('This server needs a reboot')).toBeTruthy()
    expect(screen.getByText('Needed now')).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Reboot now…' }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText('Reboot web-01?')).toBeTruthy()
    expect(within(dialog).getByText(/Nothing is installed/)).toBeTruthy()
    fireEvent.click(within(dialog).getByRole('button', { name: 'Reboot' }))
    await waitFor(() => expect(live.startPackageRun).toHaveBeenCalledWith('a1', { mode: 'reboot', reboot: 'if_needed' }))
  })

  // A long hostname in the confirm button pushed it onto a row of its own,
  // stretched across the dialog. The name belongs in the title; the button
  // says only what it does.
  it('names the server by its alias in the title, hostname under it, and keeps the button short', async () => {
    const long = 'ip-10-0-2-8.ap-southeast-3.compute.internal'
    live.assetPackages.mockResolvedValue(needs({ hostname: long }))
    renderWith(<UpdatesTab asset={{ ...asset, hostname: long, alias: 'billing-api' } as Asset} canEdit />)
    fireEvent.click(await screen.findByRole('button', { name: 'Reboot now…' }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText('Reboot billing-api?')).toBeTruthy()
    expect(within(dialog).getByText(long)).toBeTruthy()
    expect(within(dialog).queryByRole('button', { name: new RegExp(long) })).toBeNull()
    expect(within(dialog).getByRole('button', { name: 'Reboot' })).toBeTruthy()
  })

  it('does nothing when the reboot is cancelled', async () => {
    live.assetPackages.mockResolvedValue(needs())
    renderWith(<UpdatesTab asset={asset} canEdit />)
    fireEvent.click(await screen.findByRole('button', { name: 'Reboot now…' }))
    fireEvent.click(within(await screen.findByRole('dialog')).getByRole('button', { name: 'Cancel' }))
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    expect(live.startPackageRun).not.toHaveBeenCalled()
  })

  it('says when the reboot waits for a second admin', async () => {
    live.assetPackages.mockResolvedValue(needs({ rule: { ...rule, needsApproval: true } }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    fireEvent.click(await screen.findByRole('button', { name: 'Reboot now…' }))
    expect(within(await screen.findByRole('dialog')).getByText(/waits until another admin approves it/)).toBeTruthy()
  })

  it('shows no banner when no reboot is needed', async () => {
    live.assetPackages.mockResolvedValue(view())
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText('openssl')).toBeTruthy()
    expect(screen.queryByText('This server needs a reboot')).toBeNull()
    expect(screen.queryByRole('button', { name: 'Reboot now…' })).toBeNull()
  })

  it('tells someone who may not reboot who can, with no button', async () => {
    live.assetPackages.mockResolvedValue(needs())
    renderWith(<UpdatesTab asset={asset} canEdit={false} />)
    expect(await screen.findByText(/An admin or owner can reboot it from here/)).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Reboot now…' })).toBeNull()
  })

  it('asks to update an agent too old to reboot', async () => {
    live.assetPackages.mockResolvedValue(needs({ canReboot: false }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText(/too old to reboot from the console/)).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Reboot now…' })).toBeNull()
  })

  it('waits for a run going before it offers a reboot', async () => {
    live.assetPackages.mockResolvedValue(needs({ runs: [runOf({ state: 'queued' })] }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText(/once the run going now has ended/)).toBeTruthy()
    expect((screen.getByRole('button', { name: 'Reboot now…' }) as HTMLButtonElement).disabled).toBe(true)
  })

  it('follows a reboot going in place of the banner', async () => {
    live.assetPackages.mockResolvedValue(needs({
      runs: [runOf({ mode: 'reboot', reboot: 'if_needed', state: 'rebooting', step: 'reboot',
        message: 'rebooting, as asked from the console', sentAt: new Date().toISOString() })],
    }))
    live.packageRun.mockResolvedValue(runOf({ mode: 'reboot', state: 'rebooting' }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText('rebooting, as asked from the console')).toBeTruthy()
    expect(screen.getAllByText('Rebooting').length).toBeGreaterThan(0)
    expect(screen.queryByText('This server needs a reboot')).toBeNull()
    expect(screen.queryByText('Refresh package lists')).toBeNull()
  })
})

describe('Release upgrade', () => {
  const jammy = { distro: 'ubuntu', current: 'Ubuntu 22.04.5 LTS', version: '22.04', next: '24.04',
    next_name: 'Ubuntu 24.04.1 LTS', tool: 'do-release-upgrade' }
  const ready = (release: object, over: Partial<PackagesView> = {}) => view({
    report: { checked_at: new Date().toISOString(), manager: 'apt', supported: true, utc_offset_minutes: 0, updates: [],
      release: { ...jammy, ...release } },
    ...over,
  })

  it('offers the next release and upgrades only after the server name is typed', async () => {
    live.assetPackages.mockResolvedValue(ready({}))
    live.startPackageRun.mockResolvedValue(runOf({ mode: 'release_upgrade', release: '24.04' }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText('New release available')).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Upgrade to Ubuntu 24.04.1 LTS…' }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText(/Holds do not apply/)).toBeTruthy()
    const go = within(dialog).getByRole('button', { name: 'Upgrade to Ubuntu 24.04.1 LTS' }) as HTMLButtonElement
    expect(go.disabled).toBe(true)
    fireEvent.change(within(dialog).getByLabelText('Type the server name to confirm'), { target: { value: 'web-01' } })
    expect(go.disabled).toBe(false)
    fireEvent.click(go)
    await waitFor(() => expect(live.startPackageRun).toHaveBeenCalledWith('a1',
      { mode: 'release_upgrade', release: '24.04', reboot: 'if_needed' }))
  })

  it('says when its rule upgrades it on its own', async () => {
    const day = 24 * 3600_000
    live.assetPackages.mockResolvedValue(ready({}, { autoRelease: {
      release: 'Ubuntu 24.04.1 LTS', offeredAt: new Date(Date.now() - 2 * day).toISOString(),
      from: new Date(Date.now() + 12 * day).toISOString(), nextWindow: new Date(Date.now() + 13 * day).toISOString(), delayDays: 14,
    } }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    const note = await screen.findByTestId('auto-release')
    expect(note.textContent).toMatch(/Upgrades automatically: \w{3} \d+ \w{3} \d\d:\d\d, server time/)
    expect(note.textContent).toMatch(/Offered 2d ago; its rule waits 14 days\. Then its rule upgrades it to Ubuntu 24\.04\.1 LTS/)
    expect(note.textContent).toMatch(/give it a tag whose rule upgrades by hand/)
  })

  it("shows window times on the organization's zone when it has one", async () => {
    live.assetPackages.mockResolvedValue(ready({}, { timeZone: 'Asia/Jakarta', clockOffsetMinutes: 420, autoRelease: {
      release: 'Ubuntu 24.04.1 LTS', offeredAt: null, from: null,
      nextWindow: '2026-12-19T18:00:00Z', delayDays: 0,
    } }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    const note = await screen.findByTestId('auto-release')
    // 18:00 UTC is 01:00 the next day in Jakarta, whatever the server's own clock says.
    expect(note.textContent).toMatch(/Upgrades automatically: Sun 20 Dec 01:00, Asia\/Jakarta time/)
  })

  it('says automatic upgrades are paused, and why', async () => {
    live.assetPackages.mockResolvedValue(ready({}, { autoRelease: {
      release: 'Ubuntu 24.04.1 LTS', offeredAt: null, from: null, nextWindow: null, delayDays: 30,
      paused: { runId: 'r9', hostname: 'db-02', release: '24.04', state: 'interrupted', at: new Date().toISOString() },
    } }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect((await screen.findByTestId('auto-release')).textContent).toMatch(/paused: the one on db-02 was interrupted/)
  })

  it('says what stands in the way, with no way to start', async () => {
    live.assetPackages.mockResolvedValue(ready({
      blockers: ['reboot it first: an update already installed waits for a reboot',
        'argus-control runs on this server, and upgrading it from the console would take the console down part way through; upgrade it by hand, as docs/os-upgrades.md describes'],
    }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText('Not ready yet')).toBeTruthy()
    expect(screen.getByText(/Reboot it first/)).toBeTruthy()
    expect(screen.getByText(/docs\/os-upgrades.md/)).toBeTruthy()
    expect((screen.getByRole('button', { name: 'Upgrade to Ubuntu 24.04.1 LTS…' }) as HTMLButtonElement).disabled).toBe(true)
  })

  it('prepares RabbitMQ from its blocker, only after the server name is typed', async () => {
    live.assetPackages.mockResolvedValue(ready({ version: '24.04', next: '26.04', next_name: 'Ubuntu 26.04.1 LTS',
      prepare_rabbitmq: true,
      blockers: ["RabbitMQ 3.12.1 is installed, and Ubuntu's upgrader stops unless it is 3.13 with all its feature flags enabled"] }))
    live.startPackageRun.mockResolvedValue(runOf({ mode: 'prepare_rabbitmq' }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText(/RabbitMQ 3.12.1 is installed/)).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Prepare RabbitMQ…' }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText(/cannot be turned off again/)).toBeTruthy()
    expect(within(dialog).getByText(/not part of a cluster/)).toBeTruthy()
    const go = within(dialog).getByRole('button', { name: 'Prepare RabbitMQ' }) as HTMLButtonElement
    expect(go.disabled).toBe(true)
    fireEvent.change(within(dialog).getByLabelText('Type the server name to confirm'), { target: { value: 'web-01' } })
    fireEvent.click(go)
    await waitFor(() => expect(live.startPackageRun).toHaveBeenCalledWith('a1', { mode: 'prepare_rabbitmq', reboot: 'never' }))
  })

  it('offers no RabbitMQ button where the agent cannot prepare it', async () => {
    live.assetPackages.mockResolvedValue(ready({ blockers: ['RabbitMQ 3.9.27 is installed, and Ubuntu\'s upgrader will not move it to 24.04 by itself'] }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText(/RabbitMQ 3.9.27 is installed/)).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Prepare RabbitMQ…' })).toBeNull()
  })

  it('installs what is waiting for the current release from the blocker itself', async () => {
    live.assetPackages.mockResolvedValue(view({
      report: { checked_at: new Date().toISOString(), manager: 'apt', supported: true, utc_offset_minutes: 0,
        updates: [{ name: 'libssl3t64', installed: '3.0.13-0ubuntu3.5', available: '3.0.13-0ubuntu3.6', origin: 'Ubuntu:24.04/noble-updates' }],
        release: { ...jammy, blockers: ['install the 1 update waiting for the current release first'] } },
    }))
    live.startPackageRun.mockResolvedValue(runOf({ mode: 'all' }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    fireEvent.click(await screen.findByRole('button', { name: 'Install it now' }))
    const dialog = await screen.findByRole('dialog')
    fireEvent.click(within(dialog).getByRole('button', { name: /^Install/ }))
    await waitFor(() => expect(live.startPackageRun).toHaveBeenCalledWith('a1',
      expect.objectContaining({ mode: 'all' })))
  })

  it('lists what no source offers and removes only what nothing uses, through a preview', async () => {
    live.assetPackages.mockResolvedValue(ready({ stranded: { count: 3, protected: 3,
      unused: ['postgresql-17', 'postgresql-18-mobilitydb'],
      kept: [{ name: 'postgresql-18', why: 'PostgreSQL 18 runs here' }] } }))
    soft.previewSoftware.mockResolvedValue({
      id: 'pv1', assetId: 'a1', action: 'remove', items: [{ name: 'postgresql-17' }, { name: 'postgresql-18-mobilitydb' }],
      purge: false, startServices: false, needsApproval: false, createdBy: 'grace@example.com',
      createdAt: new Date().toISOString(), expiresAt: new Date().toISOString(),
      result: { action: 'remove', purge_allowed: false, hash: 'h', changes: [
        { kind: 'remove', name: 'postgresql-17', from: '17.12' },
        { kind: 'remove', name: 'postgresql-18-mobilitydb', from: '1.3.1' }] },
    })
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText('3 installed packages no apt source offers')).toBeTruthy()
    expect(screen.getByText(/will not remove PostgreSQL packages/)).toBeTruthy()
    expect(screen.getByText(/PostgreSQL 18 runs here/)).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: /Remove the 2 unused packages/ }))
    await waitFor(() => expect(soft.previewSoftware).toHaveBeenCalledWith('a1', {
      action: 'remove', items: [{ name: 'postgresql-17' }, { name: 'postgresql-18-mobilitydb' }] }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByRole('button', { name: 'Remove' })).toBeTruthy()
  })

  it('asks to update an agent too old to upgrade, with no button', async () => {
    live.assetPackages.mockResolvedValue(ready({}, { canUpgradeRelease: false }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText(/too old to upgrade the operating system/)).toBeTruthy()
    expect(screen.queryByRole('button', { name: /Upgrade to/ })).toBeNull()
  })

  it('says why a supported server is not offered one, and nothing for one Argus does not upgrade', async () => {
    live.assetPackages.mockResolvedValue(ready({ next: undefined, next_name: undefined,
      reason: 'do-release-upgrade is not installed; install ubuntu-release-upgrader-core' }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText(/install ubuntu-release-upgrader-core/)).toBeTruthy()
  })

  it('follows a release upgrade going in place of the offer', async () => {
    live.assetPackages.mockResolvedValue(ready({}, {
      runs: [runOf({ mode: 'release_upgrade', release: '24.04', state: 'running', step: 'upgrade',
        message: 'upgrading to Ubuntu 24.04.1 LTS; this takes a while, and the server reboots at the end',
        sentAt: new Date().toISOString() })],
    }))
    live.packageRun.mockResolvedValue(runOf({ mode: 'release_upgrade', state: 'running', log: '' }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText('Release upgrade')).toBeTruthy()
    expect(screen.getByText(/upgrading to Ubuntu 24.04.1 LTS; this takes a while/)).toBeTruthy()
    expect(screen.queryByText('New release available')).toBeNull()
  })
})

describe('PostgreSQL', () => {
  // The server of 2026-11-24: PostgreSQL 17 runs, an update brought psql 19,
  // apt.postgresql.org offers 19, and the release upgrade left pgdg files.
  const pgView = (pg: Partial<NonNullable<PackagesView['report']>> = {}, over: Partial<PackagesView> = {}) => {
    const v = view(over)
    v.report = { ...v.report!, updates: [], postgres: {
      clusters: [{ version: '17', name: 'main', port: 5432, online: true }],
      newer_client: { client: '19', server: '17', server_psql: '/usr/lib/postgresql/17/bin/psql' },
      upgrade: { from: '17', cluster: 'main', port: 5432, to: '19', packages: ['postgresql-19', 'postgresql-19-postgis-3'],
        size_bytes: 3 * 2 ** 30, free_bytes: 40 * 2 ** 30, method: 'dump' },
    }, apt_sources: {
      fingerprint: 'f'.repeat(64),
      leftovers: [{ name: 'pgdg.list.migrate', noticed: true, movable: true }, { name: 'pgdg.list.distUpgrade', movable: true }],
    }, ...pg }
    return v
  }

  it('says a newer psql than the server is harmless', async () => {
    live.assetPackages.mockResolvedValue(pgView())
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText('psql 19 next to PostgreSQL 17 is fine')).toBeTruthy()
    expect(screen.getByText('/usr/lib/postgresql/17/bin/psql')).toBeTruthy()
  })

  it('upgrades the cluster only after the server name is typed, naming what was shown', async () => {
    live.assetPackages.mockResolvedValue(pgView())
    live.startPackageRun.mockResolvedValue(runOf({ mode: 'postgres_upgrade', target: '17/main:19' }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    fireEvent.click(await screen.findByRole('button', { name: 'Upgrade to PostgreSQL 19…' }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText(/kept, stopped, on another port/)).toBeTruthy()
    expect(within(dialog).getByText(/pg_dumpall/)).toBeTruthy()
    const go = within(dialog).getByRole('button', { name: 'Upgrade to 19' }) as HTMLButtonElement
    expect(go.disabled).toBe(true)
    fireEvent.change(within(dialog).getByLabelText('Type the server name to confirm'), { target: { value: 'web-01' } })
    fireEvent.click(go)
    await waitFor(() => expect(live.startPackageRun).toHaveBeenCalledWith('a1',
      { mode: 'postgres_upgrade', reboot: 'never', expect: '17/main:19' }))
  })

  it('says what stands in the way of the upgrade, with the button off', async () => {
    const v = pgView()
    v.report!.postgres!.upgrade!.blockers = ['this cluster sends its changes to 1 standby server(s)']
    live.assetPackages.mockResolvedValue(v)
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText(/This cluster sends its changes/)).toBeTruthy()
    expect((screen.getByRole('button', { name: 'Upgrade to PostgreSQL 19…' }) as HTMLButtonElement).disabled).toBe(true)
  })

  // The panel of 2026-12-04 listed twelve postgresql-18-* packages with no
  // 19 build, a near-identical sentence each, every one telling a person to
  // run apt remove by hand. Unused ones are now one line and one button,
  // and the one that installs a program is the only thing in the way.
  it('puts unused extension packages on one line, with one removal through a preview', async () => {
    const v = pgView()
    const unused = ['postgresql-18-age', 'postgresql-18-auto-failover', 'postgresql-18-rum']
    Object.assign(v.report!.postgres!.upgrade!, { from: '18', unused,
      blockers: ['postgresql-18-auto-failover installs /usr/lib/postgresql/18/bin/pg_autoctl, which Argus cannot tell is unused, ' +
        'and apt has no postgresql-19-auto-failover for PostgreSQL 19. If nothing needs it, remove it'] })
    live.assetPackages.mockResolvedValue(v)
    soft.previewSoftware.mockResolvedValue({
      id: 'pv2', assetId: 'a1', action: 'remove', items: unused.map((name) => ({ name })),
      purge: false, startServices: false, needsApproval: false, createdBy: 'grace@example.com',
      createdAt: new Date().toISOString(), expiresAt: new Date().toISOString(),
      result: { action: 'remove', purge_allowed: false, hash: 'h', changes: unused.map((name) => ({ kind: 'remove', name, from: '1' })) },
    })
    renderWith(<UpdatesTab asset={asset} canEdit />)
    const line = await screen.findByTestId('pg-unused-packages')
    expect(within(line).getByText(/3 extension packages have no PostgreSQL 19 build/)).toBeTruthy()
    expect(within(line).getByText('auto-failover')).toBeTruthy()
    expect(within(line).getByText(/also clears what is in the way below/)).toBeTruthy()
    expect(screen.queryByText(/sudo apt remove/)).toBeNull()
    expect((screen.getByRole('button', { name: 'Upgrade to PostgreSQL 19…' }) as HTMLButtonElement).disabled).toBe(true)
    fireEvent.click(within(line).getByRole('button', { name: /Remove these 3/ }))
    await waitFor(() => expect(soft.previewSoftware).toHaveBeenCalledWith('a1', { action: 'remove', items: unused.map((name) => ({ name })) }))
    expect(within(await screen.findByRole('dialog')).getByRole('button', { name: 'Remove' })).toBeTruthy()
  })

  it('names logical subscribers as such, without turning the button off', async () => {
    const v = pgView()
    Object.assign(v.report!.postgres!.upgrade!, { method: 'upgrade', logical_slots: ['athena_sub', 'autocount_sub'] })
    live.assetPackages.mockResolvedValue(v)
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText(/through 2 logical slots/)).toBeTruthy()
    expect(screen.getByText('athena_sub')).toBeTruthy()
    // It used to say "Neither is a standby" whatever the count, 8 slots included.
    expect(screen.queryByText(/Neither/)).toBeNull()
    expect(screen.getByText(/Logical replication is not a standby/)).toBeTruthy()
    expect((screen.getByRole('button', { name: 'Upgrade to PostgreSQL 19…' }) as HTMLButtonElement).disabled).toBe(false)
  })

  const pgDB = { id: 'db1', assetId: 'a1', engine: 'postgres', port: 5432, dbname: 'app' } as Database
  const cdcSlot = (over: Partial<CDCSlot>): CDCSlot => ({
    name: 's', type: 'logical', active: false, retainedBytes: 0, lagBytes: -1, firstSeen: '2026-11-01T00:00:00Z', growthBph: 0, ...over,
  })

  // The card used to send a person to psql with pg_drop_replication_slot for
  // each slot in the way. Each now shows who read it and when, from Change
  // capture, and opens that slot there, where it is dropped with approval.
  it('puts each slot in the way beside its reader, and opens it in Change capture', async () => {
    const v = pgView()
    Object.assign(v.report!.postgres!.upgrade!, { method: 'upgrade', logical_slots: ['admission_slot', 'event_slot', 'old_slot'],
      waiting_slots: [{ name: 'admission_slot' }, { name: 'old_slot', lost: true }] })
    live.assetPackages.mockResolvedValue(v)
    dbs.databasesOnAsset.mockResolvedValue({ databases: [pgDB], access: { db1: { level: 'read' } } })
    vi.spyOn(cdcCalls, 'read').mockResolvedValue({
      assetId: 'a1', port: 5432, hostname: 'web-01', database: 'app', canSettings: false, watchedAt: new Date().toISOString(),
      settings: { idleMin: 30, keepGb: 10, fullH: 24, guard: false, guardFullH: 2, guardIdleH: 24 },
      maxSlots: 10, keepLimitBytes: -1, standbys: 0, inRecovery: false, walFreeBytes: 0, walDiskBytes: 0, unkeyed: [],
      slots: [cdcSlot({ name: 'admission_slot', readerApp: 'debezium', readerHost: 'etl-02', lastReadAt: new Date(Date.now() - 3 * 864e5).toISOString(),
        idleSince: new Date(Date.now() - 3 * 864e5).toISOString() })],
    } as unknown as CDCServer)
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText(/2 slots are in the way/)).toBeTruthy()
    const rows = await screen.findAllByTestId('pg-waiting-slot')
    expect(rows).toHaveLength(2)
    await waitFor(() => expect(within(rows[0]!).getByText(/Debezium at etl-02 · last read/)).toBeTruthy())
    expect(within(rows[0]!).getByText(/No reader · 3 days/)).toBeTruthy()
    expect(within(rows[1]!).getByText('Lost · can’t resume')).toBeTruthy()
    expect(within(rows[0]!).getByRole('link', { name: /Reconnect or drop/ }).getAttribute('href'))
      .toBe('/databases/db1?panel=cdc&slot=admission_slot')
    expect(screen.queryByText(/pg_drop_replication_slot/)).toBeNull()
    expect((screen.getByRole('button', { name: 'Upgrade to PostgreSQL 19…' }) as HTMLButtonElement).disabled).toBe(true)
  })

  it('offers the drop statement to copy when no Argus database reads the cluster', async () => {
    const v = pgView()
    Object.assign(v.report!.postgres!.upgrade!, { method: 'upgrade', logical_slots: ['admission_slot'], waiting_slots: [{ name: 'admission_slot' }] })
    live.assetPackages.mockResolvedValue(v)
    dbs.databasesOnAsset.mockResolvedValue({ databases: [], access: {} })
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText(/One slot is in the way/)).toBeTruthy()
    expect(await screen.findByText(/Add a database on port 5432 to Argus/)).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Copy drop SQL' })).toBeTruthy()
  })

  it('removes the old cluster an upgrade left, only when asked', async () => {
    live.assetPackages.mockResolvedValue(pgView({ postgres: {
      clusters: [{ version: '17', name: 'main', port: 5433, online: false }, { version: '19', name: 'main', port: 5432, online: true }],
      old_cluster: { version: '17', cluster: 'main', port: 5433, current: '19', packages: ['postgresql-17'],
        backups: ['/var/backups/postgresql/argus-17-main-20261124-150000.sql'] },
    }, apt_sources: undefined }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText('PostgreSQL 17 main is kept, stopped, on port 5433')).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Remove PostgreSQL 17 main…' }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText('/var/backups/postgresql/argus-17-main-20261124-150000.sql')).toBeTruthy()
    fireEvent.change(within(dialog).getByLabelText('Type the server name to confirm'), { target: { value: 'web-01' } })
    fireEvent.click(within(dialog).getByRole('button', { name: 'Remove 17 main' }))
    await waitFor(() => expect(live.startPackageRun).toHaveBeenCalledWith('a1',
      { mode: 'postgres_drop_old', reboot: 'never', expect: '17/main' }))
  })

  it("fixes apt's sources with the fingerprint it showed", async () => {
    live.assetPackages.mockResolvedValue(pgView({ postgres: undefined, apt_sources: {
      fingerprint: 'f'.repeat(64),
      leftovers: [{ name: 'pgdg.list.migrate', noticed: true, movable: true }],
      pgdg: { file: 'sources.list.d/pgdg.sources', disabled: true, suites: ['noble-pgdg'], want: 'resolute-pgdg' },
    } }))
    live.startPackageRun.mockResolvedValue(runOf({ mode: 'apt_sources_fix' }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText(/invalid filename extension/)).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: "Fix apt's sources…" }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByText(/put back as it was/)).toBeTruthy()
    fireEvent.click(within(dialog).getByRole('button', { name: "Fix apt's sources" }))
    await waitFor(() => expect(live.startPackageRun).toHaveBeenCalledWith('a1',
      { mode: 'apt_sources_fix', reboot: 'never', expect: 'f'.repeat(64) }))
  })

  it('offers no PostgreSQL buttons to someone who may not', async () => {
    live.assetPackages.mockResolvedValue(pgView())
    renderWith(<UpdatesTab asset={asset} canEdit={false} />)
    expect(await screen.findByText('PostgreSQL 17 main can move to 19')).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Upgrade to PostgreSQL 19…' })).toBeNull()
    expect(screen.queryByRole('button', { name: "Fix apt's sources…" })).toBeNull()
  })
})

describe('PackageFleetCard', () => {
  const row = (over: Partial<PackageFleetRow>): PackageFleetRow => ({
    assetId: 'a1', hostname: 'web-01', tags: [], os: 'Ubuntu 24.04', reported: true, supported: true, manager: 'apt',
    checkedAt: new Date().toISOString(), updates: 0, security: 0, rebootRequired: true, canReboot: true, mode: 'notify',
    run: null, ...over,
  })

  it('reboots the servers waiting for one, one at a time, installing nothing', async () => {
    live.packageFleet.mockResolvedValue([row({}), row({ assetId: 'a2', hostname: 'web-02' })])
    live.startPackageRuns.mockResolvedValue([])
    renderWith(<PackageFleetCard canEdit />)
    fireEvent.click(await screen.findByText('Reboot needed 2'))
    fireEvent.click(screen.getByLabelText('Update web-02'))
    fireEvent.click(screen.getByLabelText('Update web-01'))
    fireEvent.click(screen.getByRole('button', { name: 'Reboot 2 servers…' }))
    const dialog = await screen.findByRole('dialog')
    expect((within(dialog).getByLabelText('Reboot only; install nothing') as HTMLInputElement).checked).toBe(true)
    expect(within(dialog).queryByText('If an update needs a reboot')).toBeNull()
    fireEvent.click(within(dialog).getByRole('button', { name: 'Reboot 2 servers' }))
    await waitFor(() => expect(live.startPackageRuns.mock.calls[0]?.[0]).toEqual(
      { assetIds: ['a2', 'a1'], mode: 'reboot', reboot: 'if_needed' }))
  })

  it('does not offer a reboot-only run when an agent is too old for one', async () => {
    live.packageFleet.mockResolvedValue([row({}), row({ assetId: 'a2', hostname: 'old-01', canReboot: false })])
    renderWith(<PackageFleetCard canEdit />)
    fireEvent.click(await screen.findByText('Reboot needed 2'))
    fireEvent.click(screen.getByLabelText('Update web-01'))
    fireEvent.click(screen.getByLabelText('Update old-01'))
    fireEvent.click(screen.getByRole('button', { name: 'Reboot 2 servers…' }))
    const dialog = await screen.findByRole('dialog')
    const only = within(dialog).getByLabelText('Reboot only; install nothing') as HTMLInputElement
    expect(only.disabled).toBe(true)
    expect(only.checked).toBe(false)
    expect(within(dialog).getByText(/Not for old-01/)).toBeTruthy()
  })
})

describe('PackageUpdateSettings', () => {
  const policy = (): PackagePolicy => ({
    rules: [
      { id: 'p', position: 0, tag: 'production', mode: 'security', windowDays: [0], windowStartMinute: 120, windowMinutes: 120, reboot: 'if_needed', needsApproval: true },
      { id: 'd', position: 1, tag: '', mode: 'notify', windowDays: [0], windowStartMinute: 120, windowMinutes: 120, reboot: 'never', needsApproval: false },
    ],
    holds: ['postgresql*'],
  })

  it('saves a changed rule with the rule for every other server last', async () => {
    live.packagePolicy.mockResolvedValue(policy())
    live.savePackagePolicy.mockImplementation(async (p: PackagePolicy) => p)
    renderWith(<PackageUpdateSettings canEdit />)
    const tags = await screen.findByLabelText('Servers tagged')
    fireEvent.change(tags, { target: { value: 'prod' } })
    fireEvent.click(await screen.findByRole('button', { name: 'Save' }))
    await waitFor(() => expect(live.savePackagePolicy).toHaveBeenCalled())
    const sent = live.savePackagePolicy.mock.calls[0]![0] as PackagePolicy
    expect(sent.rules.map((r) => r.tag)).toEqual(['prod', ''])
    expect(sent.rules.map((r) => r.position)).toEqual([0, 1])
    expect(sent.holds).toEqual(['postgresql*'])
  })

  it('is read-only for an auditor', async () => {
    live.packagePolicy.mockResolvedValue(policy())
    renderWith(<PackageUpdateSettings canEdit={false} />)
    expect(((await screen.findByLabelText('Servers tagged')) as HTMLInputElement).disabled).toBe(true)
    expect(screen.queryByRole('button', { name: 'Add rule' })).toBeNull()
  })
  it('turns on automatic major upgrades with a release window and a wait of its own', async () => {
    live.packagePolicy.mockResolvedValue(policy())
    live.savePackagePolicy.mockImplementation(async (p: PackagePolicy) => p)
    renderWith(<PackageUpdateSettings canEdit />)
    // The rule for every other server is drawn first.
    const majors = (await screen.findAllByLabelText('Major upgrades')).filter((el) => el.tagName === 'INPUT')
    // Rules from before major upgrades read as by hand, with nothing more to set.
    expect((majors[0] as HTMLInputElement).value).toBe('By hand')
    expect(screen.queryByLabelText('Wait after it is offered (days)')).toBeNull()
    fireEvent.click(majors[0]!)
    fireEvent.click((await screen.findAllByRole('option', { name: 'Automatically', hidden: true }))[0]!)
    const wait = await screen.findByLabelText('Wait after it is offered (days)')
    expect((wait as HTMLInputElement).value).toBe('30')
    fireEvent.change(wait, { target: { value: '14' } })
    expect(screen.getByText(/one that fails pauses the rest/)).toBeTruthy()
    fireEvent.click(await screen.findByRole('button', { name: 'Save' }))
    await waitFor(() => expect(live.savePackagePolicy).toHaveBeenCalled())
    const sent = live.savePackagePolicy.mock.calls[0]![0] as PackagePolicy
    expect(sent.rules[1]).toMatchObject({ tag: '', release: 'auto', releaseDelayDays: 14, releaseWindowDays: [0],
      releaseWindowStartMinute: 120, releaseWindowMinutes: 240 })
    expect(sent.rules[0]!.release ?? 'manual').toBe('manual')
  })

  it('keeps major upgrades by hand on a rule that does not look for updates', async () => {
    const p = policy()
    p.rules[1]!.mode = 'off'
    live.packagePolicy.mockResolvedValue(p)
    renderWith(<PackageUpdateSettings canEdit />)
    const majors = (await screen.findAllByLabelText('Major upgrades')).filter((el) => el.tagName === 'INPUT')
    expect((majors[0] as HTMLInputElement).disabled).toBe(true)
    expect(screen.getByText(/Argus has to look for updates to see a new release/)).toBeTruthy()
  })

  it('runs every window on one time zone picked for the organization', async () => {
    live.packagePolicy.mockResolvedValue(policy())
    live.savePackagePolicy.mockImplementation(async (p: PackagePolicy) => p)
    renderWith(<PackageUpdateSettings canEdit />)
    const clock = (await screen.findAllByLabelText('Windows run on')).find((el) => el.tagName === 'INPUT') as HTMLInputElement
    // Each server's own clock until one is picked, and every Starts says so.
    expect(clock.value).toBe("Each server's own clock")
    expect(screen.getAllByText('Starts (server time)').length).toBeGreaterThan(0)
    fireEvent.click(clock)
    fireEvent.click((await screen.findAllByRole('option', { name: 'UTC', hidden: true }))[0]!)
    expect(await screen.findAllByText('Starts (UTC)')).not.toHaveLength(0)
    expect(screen.queryByText('Starts (server time)')).toBeNull()
    fireEvent.click(await screen.findByRole('button', { name: 'Save' }))
    await waitFor(() => expect(live.savePackagePolicy).toHaveBeenCalled())
    expect((live.savePackagePolicy.mock.calls[0]![0] as PackagePolicy).timeZone).toBe('UTC')
  })

  it('says which upgrade paused the others, and resumes them', async () => {
    live.packagePolicy.mockResolvedValue({ ...policy(), releasePause: {
      runId: 'r9', hostname: 'db-02', release: '26.04', state: 'failed', at: new Date().toISOString() } })
    live.resumeReleaseUpgrades.mockResolvedValue({ resumed: true })
    renderWith(<PackageUpdateSettings canEdit />)
    expect(await screen.findByText('Automatic major upgrades are paused')).toBeTruthy()
    expect(screen.getByText(/upgrade of db-02 to 26.04 failed/)).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Resume automatic major upgrades' }))
    await waitFor(() => expect(live.resumeReleaseUpgrades).toHaveBeenCalled())
  })
})

describe('how a run ended', () => {
  afterEach(() => window.localStorage.clear())
  const ago = (ms: number) => new Date(Date.now() - ms).toISOString()

  // The release upgrade that failed on 2026-11-15: nothing had changed,
  // and the screen must say so rather than "part way between releases".
  it('says a failed upgrade changed nothing, why, and what to do, at the top of the tab', async () => {
    const failed = runOf({
      id: 'up1', mode: 'release_upgrade', release: '24.04', state: 'failed', startedAt: ago(180_000), finishedAt: ago(60_000),
      message: 'do-release-upgrade failed (exit 1) before changing any package, so nothing was changed',
      outcome: {
        changed: 'no', why: 'E:Could not calculate the upgrade',
        next: ['Remove it with `sudo apt remove postgresql-16-postgis-3`.', 'Press Check for updates, so Argus sees the change.'],
      },
    })
    live.assetPackages.mockResolvedValue(view({ runs: [failed] }))
    live.packageRun.mockResolvedValue({ ...failed, log: 'Reading cache' })
    renderWith(<UpdatesTab asset={asset} canEdit />)
    const card = await screen.findByRole('region', { name: 'How the last run ended' })
    expect(within(card).getByText('The upgrade to 24.04 did not start')).toBeTruthy()
    expect(within(card).getByTestId('run-changed').textContent).toBe('No, nothing on the server changed')
    expect(within(card).getByText('E:Could not calculate the upgrade')).toBeTruthy()
    expect(within(card).getByRole('button', { name: 'Copy sudo apt remove postgresql-16-postgis-3' })).toBeTruthy()
    expect(within(card).queryByText(/part way/)).toBeNull()

    fireEvent.click(within(card).getByRole('button', { name: 'Dismiss' }))
    await waitFor(() => expect(screen.queryByRole('region', { name: 'How the last run ended' })).toBeNull())
    expect(window.localStorage.getItem('argus.run.dismissed.up1')).toBe('1')
  })

  it('says a run from an older agent may have changed things, from its message', async () => {
    const failed = runOf({ id: 'old1', mode: 'all', state: 'interrupted', finishedAt: ago(60_000), message: 'the server restarted during the run' })
    live.assetPackages.mockResolvedValue(view({ runs: [failed] }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    const card = await screen.findByRole('region', { name: 'How the last run ended' })
    expect(within(card).getByText('The update run was interrupted')).toBeTruthy()
    expect(within(card).getByTestId('run-changed').textContent).toBe('Not sure: the agent could not tell')
    expect(within(card).getByText('the server restarted during the run')).toBeTruthy()
  })

  it('leaves an old success out', async () => {
    const done = runOf({ id: 'd1', state: 'done', finishedAt: ago(2 * 3_600_000), upgraded: [{ name: 'openssl', to: '3' }] })
    live.assetPackages.mockResolvedValue(view({ runs: [done] }))
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect(await screen.findByText('Recent runs')).toBeTruthy()
    expect(screen.queryByRole('region', { name: 'How the last run ended' })).toBeNull()
  })

  it('says how long a run has gone, each step, and when the server was last heard from', async () => {
    const running = runOf({
      id: 'go1', state: 'running', step: 'install', startedAt: ago(125_000), sentAt: ago(130_000),
      steps: [{ step: 'refresh', at: ago(125_000) }, { step: 'install', at: ago(65_000) }],
    })
    live.assetPackages.mockResolvedValue(view({ runs: [running], heardAt: ago(3_000) }))
    live.packageRun.mockResolvedValue(running)
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect((await screen.findByTestId('run-elapsed')).textContent).toMatch(/^2:0\d$/)
    expect(screen.getByText('1:00')).toBeTruthy()
    expect(screen.getByTestId('last-heard').textContent).toMatch(/Server last heard from \d s ago/)
  })

  it('turns amber and explains a quiet server while it reboots', async () => {
    const rebooting = runOf({ id: 'rb1', mode: 'reboot', state: 'rebooting', step: 'reboot', startedAt: ago(120_000), sentAt: ago(125_000) })
    live.assetPackages.mockResolvedValue(view({ runs: [rebooting], heardAt: ago(100_000) }))
    live.packageRun.mockResolvedValue(rebooting)
    renderWith(<UpdatesTab asset={asset} canEdit />)
    expect((await screen.findByTestId('last-heard')).textContent).toMatch(/Server silent for 1 min 4\d s while it restarts/)
  })
})
