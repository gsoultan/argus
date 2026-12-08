import { test, expect, type Page } from '@playwright/test'

/**
 * An application's own logs, outside /var/log, on a server's Logs tab: a log
 * it still writes to is offered to be emptied in place, never deleted, and
 * its old copies by age. Against e2e/authstub.mjs with the log calls
 * answered here.
 */
test.use({ baseURL: 'http://localhost:5511', serviceWorkers: 'block' })

const SHOTS = process.env.ARGUS_SHOTS
const GB = 1024 ** 3
const MB = 1024 ** 2
const DAY = 24 * 3600_000
const ago = (ms: number) => new Date(Date.now() - ms).toISOString()

async function signIn(page: Page) {
  await page.goto('/')
  await page.getByLabel(/^email$/i).fill('dev@northwind.id')
  await page.getByLabel(/^password$/i).fill('stub-password')
  await page.getByRole('button', { name: /^sign in$/i }).click()
  await expect(page.getByText('Dev Admin')).toBeVisible()
}

const rule = {
  id: 'r', position: 0, tag: '', mode: 'off', diskPercent: 85, windowStartMinute: 180, windowMinutes: 120,
  rotatedKeepDays: 14, journalKeepDays: 28, journalMaxMb: 2048, activeOverMb: 0, activeKeepMb: 0, needsApproval: false,
}

function logs() {
  const at = (d: number) => ago(d * DAY)
  return {
    hostname: 'closed-healthy', enrolled: true, reported: true, supported: true, reason: '', scanning: false, scanAsked: false,
    confirm: 'closed-healthy', rule, runs: [],
    report: {
      scanned_at: ago(4 * 60_000), os: 'linux', supported: true, active_over: GB, utc_offset_minutes: 420,
      disks: [{ mount: '/', fs: 'ext4', total: 80 * GB, used: 71 * GB, avail: 9 * GB }],
      items: [
        { key: 'journal', kind: 'journal', title: 'Journal', detail: 'systemd journal', root: '/var/log/journal', mount: '/', bytes: 1.2 * GB, count: 1 },
        { key: 'rotated', kind: 'rotated', title: 'Rotated logs', root: '/var/log', mount: '/', bytes: 640 * MB, count: 88, oldest: at(60), newest: at(1) },
        { key: 'path:/srv/*/logs/*', kind: 'files', title: '/srv/*/logs/*', detail: "from the rule's Also clean", root: '/srv/*/logs', mount: '/',
          bytes: 2.1 * GB, count: 31, oldest: at(90), newest: at(2) },
        { key: 'active:/srv/billing/logs/customers.log', kind: 'active', title: '/srv/billing/logs/customers.log',
          detail: "still being written; from the rule's Also clean", root: '/srv/billing/logs/customers.log', mount: '/',
          bytes: 6.4 * GB, count: 1, oldest: ago(60_000), newest: ago(60_000) },
        { key: 'active:/srv/billing/logs/sys.log', kind: 'active', title: '/srv/billing/logs/sys.log',
          detail: "still being written; from the rule's Also clean", root: '/srv/billing/logs/sys.log', mount: '/',
          bytes: 2.3 * GB, count: 1, oldest: ago(120_000), newest: ago(120_000) },
      ],
      open: [], protected: [{ title: 'Login records', detail: 'auth.log or secure, wtmp, btmp, lastlog, sudo', bytes: 212 * MB }],
    },
    previews: [
      { key: 'journal', does: 'Keep 4 weeks, at most 2 GB', frees: 0, files: 0, automatic: true },
      { key: 'rotated', does: 'Delete older than 2 weeks', frees: 520 * MB, files: 61, automatic: true },
      { key: 'path:/srv/*/logs/*', does: 'Delete older than 2 weeks', frees: 1.8 * GB, files: 24, automatic: true },
      { key: 'active:/srv/billing/logs/customers.log', does: 'Empty it', frees: 6.4 * GB, files: 0, automatic: false },
      { key: 'active:/srv/billing/logs/sys.log', does: 'Empty it', frees: 2.3 * GB, files: 0, automatic: false },
    ],
  }
}

test('an application log still being written is offered to be emptied, not deleted', async ({ page }) => {
  await page.route('**/api/v1/assets/*/logs', (r) => r.fulfill({ json: logs() }))
  let asked: { items: string[] } | null = null
  await page.route('**/api/v1/assets/*/logs/runs', async (r) => {
    asked = r.request().postDataJSON()
    return r.fulfill({ status: 202, json: { id: 'run-1' } })
  })
  await signIn(page)
  await page.setViewportSize({ width: 1440, height: 1000 })
  await page.goto('/assets/a-closed-healthy?tab=logs')
  await expect(page.getByText('/srv/billing/logs/customers.log')).toBeVisible()
  await page.getByRole('checkbox', { name: 'Clean /srv/billing/logs/customers.log' }).check()
  await page.getByRole('checkbox', { name: 'Clean /srv/billing/logs/sys.log' }).check()
  await expect(page.getByText('Empty it').first()).toBeVisible()
  if (SHOTS) {
    await page.screenshot({ path: `${SHOTS}/logs.png`, fullPage: true })
    await page.emulateMedia({ colorScheme: 'dark' })
    await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'dark'))
    await page.screenshot({ path: `${SHOTS}/logs-dark.png`, fullPage: true })
    await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'light'))
    await page.setViewportSize({ width: 390, height: 844 })
    await page.screenshot({ path: `${SHOTS}/logs-phone.png`, fullPage: true })
    await page.setViewportSize({ width: 1440, height: 1000 })
  }
  await page.getByRole('button', { name: /^Clean / }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog).toBeVisible()
  await expect(dialog.getByText(/emptied in place, never deleted/)).toBeVisible()
  await dialog.getByRole('textbox').last().fill('closed-healthy')
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/logs-confirm.png` })
  await dialog.getByRole('button', { name: /clean|ask/i }).last().click()
  await expect.poll(() => asked?.items.length).toBeGreaterThan(1)
  expect(asked!.items).toContain('active:/srv/billing/logs/customers.log')
})

test('Settings says an application log still being written is emptied, not deleted', async ({ page }) => {
  await page.route('**/api/v1/settings/log-cleanup', (r) =>
    r.fulfill({ json: { rules: [rule], paths: ['/srv/*/logs/*'], protect: [] } }))
  await signIn(page)
  await page.setViewportSize({ width: 1440, height: 1000 })
  await page.goto('/settings?section=logs')
  await expect(page.getByText(/emptied in place and never deleted/)).toBeVisible()
  if (SHOTS) {
    await page.getByText('Also clean', { exact: true }).first().scrollIntoViewIfNeeded()
    await page.screenshot({ path: `${SHOTS}/settings.png` })
  }
})
