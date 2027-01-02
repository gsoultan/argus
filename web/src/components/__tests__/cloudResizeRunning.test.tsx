import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import { ResizeChange } from '~/components/cloud/InstanceActions'
import { cloudItemsQuery, cloudLaunchOptionsQuery, type CloudItem } from '~/lib/cloud'
import { meQuery } from '~/lib/queries'
import { selfApprovalQuery } from '~/lib/selfApproval'
import { theme } from '~/theme'

/**
 * Following a size suggestion on a running server used to dead-end: the
 * dialog said to stop it first, greyed the size and the button, and said
 * "Someone else approves this" above words saying nobody else could. It now
 * offers to stop, resize and start it as one change, says so before anyone
 * asks, and words the approval for who really approves it.
 */

const running = {
  accountId: 'ca1', accountName: 'mulford-aws', provider: 'aws', environment: 'production',
  resource: { kind: 'instance', id: 'i-1', name: 'hermod.mulford.id', region: 'ap-southeast-3', state: 'running', size: 't4g.small', publicIp: '16.78.1.2' },
} as unknown as CloudItem

function show(it: CloudItem, opts: { alone?: boolean; addresses?: CloudItem[] } = {}) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  client.setQueryData(meQuery().queryKey, { role: 'owner', email: 'dev@mulford.id' } as never)
  client.setQueryData(selfApprovalQuery().queryKey, { requests: Boolean(opts.alone), runs: false, phrase: 'I approve my own request' } as never)
  client.setQueryData(cloudLaunchOptionsQuery(it.accountId, it.resource.region).queryKey, { sizes: ['t4g.micro', 't4g.small'] } as never)
  client.setQueryData(cloudItemsQuery('address').queryKey, opts.addresses ?? [])
  return render(
    <MantineProvider theme={theme} defaultColorScheme="light" forceColorScheme="light">
      <QueryClientProvider client={client}><ResizeChange it={it} env="production" initial="t4g.micro" onClose={() => {}} /></QueryClientProvider>
    </MantineProvider>,
  )
}

describe('Changing the size of a running instance', () => {
  it('offers to stop, change and start it, saying the downtime first', () => {
    show(running)
    expect(screen.getByTestId('resize-restart')).toHaveTextContent(/Argus stops hermod\.mulford\.id, changes it, and starts it again/)
    expect(screen.getByText(/down while that happens, usually a few minutes/)).toBeInTheDocument()
    expect(screen.getByText(/puts t4g\.small back and starts that/)).toBeInTheDocument()
    expect(screen.queryByText(/Stop it first, then come back here/)).toBeNull()
    expect(screen.getAllByLabelText('New size')[0]).not.toBeDisabled()
  })

  it('says its public address changes unless it is an Elastic IP', () => {
    show(running)
    expect(screen.getByText(/changes, since it is not an Elastic IP/)).toBeInTheDocument()
  })

  it('says an Elastic IP stays', () => {
    const eip = { accountId: 'ca1', resource: { kind: 'address', id: 'eipalloc-1', name: 'hermod', region: 'ap-southeast-3', publicIp: '16.78.1.2' } } as unknown as CloudItem
    show(running, { addresses: [eip] })
    expect(screen.getByText(/Its public address 16\.78\.1\.2 stays: it is an Elastic IP/)).toBeInTheDocument()
  })

  it('does not say someone else approves what only you can approve', () => {
    show(running, { alone: true })
    expect(screen.getByText('You approve this yourself')).toBeInTheDocument()
    expect(screen.queryByText('Someone else approves this')).toBeNull()
    expect(screen.getByText(/Nobody else in this organization can approve it/)).toBeInTheDocument()
  })

  it('says someone else approves it when someone else can', () => {
    show(running)
    expect(screen.getByText('Someone else approves this')).toBeInTheDocument()
  })

  it('names the approval in the button, not a dead end', () => {
    show(running)
    // The reason is still needed on Production; the button is not held back by the state.
    expect(screen.getByRole('button', { name: 'Ask for approval' })).toBeDisabled()
  })

  it('waits for an instance that is stopping', () => {
    show({ ...running, resource: { ...running.resource, state: 'stopping' } })
    expect(screen.getByText(/can be changed once it is running or stopped/)).toBeInTheDocument()
    expect(screen.queryByTestId('resize-restart')).toBeNull()
  })

  it('changes a stopped one as it is, with no stop', () => {
    show({ ...running, resource: { ...running.resource, state: 'stopped' } })
    expect(screen.queryByTestId('resize-restart')).toBeNull()
  })
})
