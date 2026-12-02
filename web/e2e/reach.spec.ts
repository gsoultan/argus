import { test, expect, type Page } from '@playwright/test'
import { unreachable } from './reach'

/**
 * Nothing on a page is out of reach.
 *
 * A control below the bottom of a box that does not scroll is not hidden, it
 * is gone: a person can see half a text box and never type in it. That
 * happened in more than one place, for the same few reasons -- a card given a
 * fixed height that clipped its own content, a frame that subtracted a guess at
 * what sat above it, a table in a wrapper that cut it off sideways on a phone
 * -- and none of them shows up anywhere but a short or narrow window.
 *
 * Every route on a short laptop window and on a phone. `unreachable()` walks each control's
 * containing blocks and reports one that a box clips without scrolling.
 */

const ROUTES = [
  '/', '/sessions', '/assets', '/assets/add', '/assets/firewalls', '/assets/updates', '/approvals', '/audit', '/teams',
  '/teams?tab=people', '/settings', '/about', '/databases', '/brokers', '/cloud', '/cloud?tab=instances', '/cloud?tab=costs',
  '/cloud?tab=schedules', '/cloud?tab=access', '/cloud?tab=scaling', '/cloud/connect', '/cloud/launch', '/cloud/schedule',
  '/cloud/scale/new', '/websites', '/secrets', '/network-devices', '/networks', '/networks?tab=wireguard', '/vpn',
]

const SIZES = [
  { name: 'a short laptop window', viewport: { width: 1280, height: 600 }, isMobile: false },
  { name: 'a phone', viewport: { width: 390, height: 844 }, isMobile: true },
] as const

const explain = (page: Page, issues: Awaited<ReturnType<typeof unreachable>>) =>
  `${page.url()}: out of reach without scrolling --\n${issues.map((i) => `  ${i.what}, cut ${i.cut}px by ${i.by}`).join('\n')}`

for (const size of SIZES) {
  test.describe(`on ${size.name}`, () => {
    test.use({ viewport: size.viewport, isMobile: size.isMobile, hasTouch: size.isMobile, serviceWorkers: 'block' })

    test('every route keeps its controls within reach', async ({ page }) => {
      test.setTimeout(240_000)
      for (const path of ROUTES) {
        await page.goto(path)
        await page.waitForLoadState('networkidle')
        const issues = await unreachable(page)
        expect(issues, explain(page, issues)).toEqual([])
      }
    })
  })
}
