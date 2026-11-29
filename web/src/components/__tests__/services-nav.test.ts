import { describe, expect, it } from 'vitest'
import { groupsFor, pagesFor, serviceForPath } from '~/components/nav'
import type { ServiceName } from '~/lib/live'

/*
 * Services: a page of a service the organization does not have is not in the
 * sidebar or the command palette at all, and Assets is always there.
 */
describe('services in the menu', () => {
  const tos = (on?: ReadonlySet<ServiceName>) => groupsFor('admin', false, on).flatMap((g) => g.items.map((i) => i.to))

  it('shows every service while the answer is not in', () => {
    for (const to of ['/databases', '/brokers', '/secrets', '/cloud', '/websites', '/networks', '/vpn']) {
      expect(tos(undefined), to).toContain(to)
    }
  })

  it('shows Assets alone for an organization with no services', () => {
    const shown = tos(new Set())
    expect(shown).toContain('/assets')
    expect(shown).toContain('/network-devices')
    for (const to of ['/databases', '/brokers', '/secrets', '/cloud', '/websites', '/networks', '/vpn']) {
      expect(shown, to).not.toContain(to)
    }
    expect(groupsFor('admin', false, new Set()).map((g) => g.label)).not.toContain('Cloud')
  })

  it('shows exactly the services that are on', () => {
    const shown = tos(new Set<ServiceName>(['databases', 'cloud']))
    expect(shown).toContain('/databases')
    expect(shown).toContain('/cloud')
    expect(shown).not.toContain('/brokers')
    expect(pagesFor('admin', new Set<ServiceName>(['databases'])).map((p) => p.to)).not.toContain('/cloud')
  })

  it('knows which service a page belongs to', () => {
    expect(serviceForPath('/databases/abc')).toBe('databases')
    expect(serviceForPath('/vpn')).toBe('networks')
    expect(serviceForPath('/assets/x')).toBeUndefined()
    expect(serviceForPath('/')).toBeUndefined()
  })
})
