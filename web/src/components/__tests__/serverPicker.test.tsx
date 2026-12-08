import { fireEvent, render, screen, within } from '@testing-library/react'
import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { describe, expect, it } from 'vitest'
import { NewOnServer } from '~/components/NewOnServer'
import { serverPicker } from '~/components/serverPicker'
import { assetsQuery } from '~/lib/queries'
import { theme } from '~/theme'
import type { Asset } from '~/types/domain'

/**
 * Server pickers name a server by its alias, with the hostname under it, and
 * search either. Before, "New database" and every other picker listed raw
 * hostnames such as ip-10-0-2-113.ap-southeast-3.compute.internal even after
 * the server had been given an alias, so the alias was no help where it was
 * needed most: choosing one server out of five that look alike.
 */

const fleet = [
  { id: 'a', hostname: 'ip-10-0-2-113.ap-southeast-3.compute.internal', alias: 'Payroll DB', agentState: 'connected', kind: 'server', tags: [] },
  { id: 'b', hostname: 'ip-10-0-2-211.ap-southeast-3.compute.internal', alias: '  ', agentState: 'connected', kind: 'server', tags: [] },
  { id: 'c', hostname: 'ip-10-0-2-31.ap-southeast-3.compute.internal', alias: 'Kafka broker', agentState: 'stale', kind: 'server', tags: [] },
] as unknown as Asset[]

const search = (s: string) => {
  const { data, filter } = serverPicker(fleet)
  return filter({ options: data, search: s, limit: Infinity }).map((o) => ('value' in o ? o.value : ''))
}

describe('serverPicker', () => {
  it('labels by alias, falling back to the hostname when the alias is blank', () => {
    expect(serverPicker(fleet).data.map((o) => o.label)).toEqual([
      'Payroll DB', 'ip-10-0-2-211.ap-southeast-3.compute.internal', 'Kafka broker',
    ])
  })

  it('finds a server by its alias or by its hostname', () => {
    expect(search('payroll')).toEqual(['a'])
    expect(search('10-0-2-113')).toEqual(['a'])
    expect(search('10-0-2-31.')).toEqual(['c'])
    expect(search('')).toEqual(['a', 'b', 'c'])
  })
})

describe('New database: On which server', () => {
  it('lists servers by alias with the hostname beside it', async () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } })
    qc.setQueryData(assetsQuery({}).queryKey, fleet)
    render(
      <QueryClientProvider client={qc}><MantineProvider theme={theme}>
        <NewOnServer label="New database" kind="database" />
      </MantineProvider></QueryClientProvider>,
    )
    fireEvent.click(screen.getByRole('button', { name: 'New database' }))
    const dialog = await screen.findByRole('dialog')
    const pick = within(dialog).getAllByLabelText('On which server')[0]!
    fireEvent.focus(pick)
    fireEvent.click(pick)

    const payroll = await screen.findByRole('option', { name: /Payroll DB/, hidden: true })
    expect(payroll.textContent).toContain('ip-10-0-2-113.ap-southeast-3.compute.internal')
    expect(screen.getByRole('option', { name: /Kafka broker \(agent not heard from lately\)/, hidden: true })).toBeTruthy()

    fireEvent.change(pick, { target: { value: '2-113' } })
    expect(screen.getAllByRole('option', { hidden: true }).map((o) => o.textContent)).toEqual([
      'Payroll DBip-10-0-2-113.ap-southeast-3.compute.internal',
    ])
  })
})
