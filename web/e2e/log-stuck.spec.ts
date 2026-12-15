import { test, expect, type Page } from '@playwright/test'

/**
 * A server's Logs tab when the server does not answer: a scan and a cleanup
 * asked for and never started (the agent turned down every order once its
 * disk filled). Each shows its steps, where it stopped and why, instead of
 * "Scanning…" and "Starting" for days. Against e2e/authstub.mjs with the log
 * calls answered here.
 */
test.use({ baseURL: 'http://localhost:5511', serviceWorkers: 'block' })

const SHOTS = process.env.ARGUS_SHOTS
const GB = 1024 ** 3
const MB = 1024 ** 2
const ago = (ms: number) => new Date(Date.now() - ms).toISOString()
const WHY = 'cannot record the signed reply, so it was not acted on: no space left on device'

async function signIn(page: Page) {
  await page.goto('/')
  await page.getByLabel(/^email$/i).fill('dev@northwind.id')
  await page.getByLabel(/^password$/i).fill('stub-password')
  await page.getByRole('button', { name: /^sign in$/i }).click()
  await expect(page.getByText('Dev Admin')).toBeVisible()
}

const rule = {
  position: 0, tag: '', mode: 'disk', diskPercent: 85, windowStartMinute: 180, windowMinutes: 120, rotatedKeepDays: 7,
  journalKeepDays: 28, journalMaxMb: 256, activeOverMb: 1024, activeKeepMb: 100, needsApproval: false,
}

const run = (over: Record<string, unknown>) => ({
  id: 'run-1', hostname: 'closed-healthy', assetHostname: 'closed-healthy', trigger: 'automatic', state: 'queued',
  items: ['journal', 'rotated'], summary: 'Journal, Rotated logs (2 files)', plannedBytes: 4.7 * GB,
  reason: "/ was 100% full, past the rule's 85%", requestedBy: 'automatic', requestedAt: ago(6 * 60_000),
  decidedBy: null, decidedAt: null, sentAt: ago(6 * 60_000 - 20_000), startedAt: null, finishedAt: null,
  updatedAt: ago(60_000), step: '', message: '', freed: 0, removedCount: 0, removedMore: 0, skipped: [], ...over,
})

function logs(over: Record<string, unknown> = {}) {
  return {
    hostname: 'closed-healthy', enrolled: true, reported: true, supported: true, reason: '', scanning: false,
    scanAsked: false, confirm: 'closed-healthy', rule, runs: [],
    report: {
      scanned_at: ago(5 * 3600_000), os: 'linux', supported: true, active_over: GB, utc_offset_minutes: 420,
      disks: [{ mount: '/', fs: 'xfs', total: 43.4 * GB, used: 43.4 * GB, avail: 0 }],
      items: [
        { key: 'journal', kind: 'journal', title: 'Journal', detail: 'systemd journal', root: '/var/log/journal', bytes: 287 * MB, count: 39, oldest: ago(3 * 24 * 3600_000) },
        { key: 'rotated', kind: 'rotated', title: 'Rotated logs', root: '/var/log', bytes: 4.7 * GB, count: 3, oldest: ago(9 * 24 * 3600_000) },
        { key: 'active:/var/log/syslog', kind: 'active', title: 'syslog', detail: 'still being written', root: '/var/log/syslog', bytes: 4.6 * GB, count: 1, oldest: ago(60_000) },
      ],
      open: [], protected: [{ title: 'Login records', detail: 'auth.log or secure, wtmp, btmp, lastlog, sudo', bytes: 41 * MB }],
    },
    previews: [
      { key: 'journal', does: 'Keep 4 weeks, at most 256 MB', frees: 31 * MB, files: 39, automatic: true },
      { key: 'rotated', does: 'Delete older than 7 days', frees: 4.7 * GB, files: 3, automatic: true },
      { key: 'active:/var/log/syslog', does: 'Empty it, keep the last 100 MB', frees: 4.5 * GB, files: 0, automatic: false },
    ],
    ...over,
  }
}

async function show(page: Page, v: unknown) {
  await page.route('**/api/v1/assets/*/logs', (r) => r.fulfill({ json: v }))
  await signIn(page)
  await page.goto('/assets/a-closed-healthy?tab=logs')
}

async function shots(page: Page, name: string) {
  if (!SHOTS) return
  await page.screenshot({ path: `${SHOTS}/${name}.png`, fullPage: true })
}

test('a scan and a cleanup the server never started say so, and why', async ({ page }) => {
  let asked = 0
  await page.route('**/api/v1/assets/*/logs/scan', (r) => { asked++; return r.fulfill({ status: 202, json: { scanId: 's2' } }) })
  await show(page, logs({
    scanAsked: true, scanAskedAt: ago(20 * 60_000), scanLate: true, ordersRefused: WHY,
    runs: [run({})],
  }))
  await expect(page.getByText('This server is not acting on what Argus sends it')).toBeVisible()
  await expect(page.getByTestId('scan-steps-pickup')).toHaveAttribute('data-state', 'failed')
  await expect(page.getByTestId('cleanup-steps-start')).toHaveAttribute('data-state', 'failed')
  await expect(page.getByTestId('scan-steps-pickup').getByText(/No answer in 20 min/)).toBeVisible()
  await shots(page, 'stuck')
  await page.emulateMedia({ colorScheme: 'dark' })
  await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'dark'))
  await shots(page, 'stuck-dark')
  await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'light'))
  await page.setViewportSize({ width: 390, height: 844 })
  await shots(page, 'stuck-phone')
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.getByRole('button', { name: 'Scan again' }).click()
  await expect.poll(() => asked).toBe(1)
})

test('a cleanup going shows each thing it cleans in turn', async ({ page }) => {
  await show(page, logs({
    runs: [run({ state: 'running', startedAt: ago(40_000), sentAt: ago(50_000), requestedAt: ago(70_000), step: 'rotated', freed: 31 * MB })],
  }))
  await expect(page.getByTestId('cleanup-steps-item-journal')).toHaveAttribute('data-state', 'done')
  await expect(page.getByTestId('cleanup-steps-item-rotated')).toHaveAttribute('data-state', 'running')
  await shots(page, 'cleaning')
})

test('a scan going shows its steps', async ({ page }) => {
  await show(page, logs({ scanAsked: true, scanAskedAt: ago(45_000), scanning: true }))
  await expect(page.getByTestId('scan-steps-scan')).toHaveAttribute('data-state', 'running')
  await expect(page.getByRole('button', { name: 'Scanning…' })).toBeDisabled()
  await shots(page, 'scanning')
})
