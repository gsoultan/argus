import { test, expect, type Page } from '@playwright/test'

/**
 * Settings › Updates and a server's Updates tab with automatic major
 * upgrades, against e2e/authstub.mjs with the update calls answered here: a
 * rule that upgrades releases on its own, the paused state after one failed,
 * and what the server's tab says its rule will do.
 */
test.use({ baseURL: 'http://localhost:5511', serviceWorkers: 'block' })

const SHOTS = process.env.ARGUS_SHOTS
const DAY = 24 * 3600_000

async function signIn(page: Page) {
  await page.goto('/')
  await page.getByLabel(/^email$/i).fill('dev@northwind.id')
  await page.getByLabel(/^password$/i).fill('stub-password')
  await page.getByRole('button', { name: /^sign in$/i }).click()
  await expect(page.getByText('Dev Admin')).toBeVisible()
}

const rules = () => [
  { id: 'p', position: 0, tag: 'production', mode: 'security', windowDays: [0, 3], windowStartMinute: 120, windowMinutes: 120,
    reboot: 'if_needed', needsApproval: true, release: 'manual', releaseWindowDays: [0], releaseWindowStartMinute: 120,
    releaseWindowMinutes: 240, releaseDelayDays: 30 },
  { id: 'd', position: 1, tag: '', mode: 'security', windowDays: [6], windowStartMinute: 60, windowMinutes: 180,
    reboot: 'if_needed', needsApproval: false, release: 'auto', releaseWindowDays: [0], releaseWindowStartMinute: 60,
    releaseWindowMinutes: 300, releaseDelayDays: 30 },
]

async function stubPolicy(page: Page, paused: boolean) {
  let policy: Record<string, unknown> = { rules: rules(), holds: ['postgresql*'], timeZone: 'Asia/Jakarta' }
  if (paused) {
    policy.releasePause = { runId: 'r9', hostname: 'db-02', release: '26.04', state: 'failed',
      at: new Date(Date.now() - 3 * 3600_000).toISOString() }
  }
  await page.route('**/api/v1/settings/package-updates/release-resume', async (r) => {
    policy = { ...policy, releasePause: undefined }
    await r.fulfill({ json: { resumed: true } })
  })
  await page.route('**/api/v1/settings/package-updates', async (r) => {
    if (r.request().method() === 'PUT') policy = { ...r.request().postDataJSON(), releasePause: policy.releasePause }
    await r.fulfill({ json: policy })
  })
}

test('a rule upgrades major releases on its own, in a window and after a wait of its own', async ({ page }) => {
  await stubPolicy(page, false)
  await signIn(page)
  await page.goto('/settings?section=updates')
  await expect(page.getByText('Wait after it is offered (days)')).toBeVisible()
  // Every window runs on the organization's one zone, and each Starts says which.
  await expect(page.locator('input').and(page.getByLabel('Windows run on'))).toHaveValue('Asia/Jakarta')
  await expect(page.getByText('Starts (Asia/Jakarta)').first()).toBeVisible()
  if (SHOTS) {
    await page.screenshot({ path: `${SHOTS}/settings-updates.png`, fullPage: true })
  }
  // Turning it on for the production tag shows its own window.
  const majors = page.locator('input').and(page.getByLabel('Major upgrades', { exact: true }))
  await majors.nth(1).click()
  await page.getByRole('option', { name: 'Automatically' }).click()
  await expect(page.getByText('Wait after it is offered (days)')).toHaveCount(2)
  await expect(page.getByText('Unsaved changes to how servers are updated.')).toBeVisible()
  if (SHOTS) {
    await page.setViewportSize({ width: 390, height: 844 })
    await page.screenshot({ path: `${SHOTS}/settings-updates-phone.png`, fullPage: true })
  }
})

test('one failed automatic major upgrade pauses the rest until resumed', async ({ page }) => {
  await stubPolicy(page, true)
  await signIn(page)
  await page.goto('/settings?section=updates')
  await expect(page.getByTestId('release-paused')).toContainText('The automatic upgrade of db-02 to 26.04 failed')
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/settings-paused.png` })
  await page.getByRole('button', { name: 'Resume automatic major upgrades' }).click()
  await expect(page.getByTestId('release-paused')).toBeHidden()
})

test("a server's Updates tab says when its rule upgrades it", async ({ page }) => {
  const now = Date.now()
  const window = new Date(now + 12 * DAY)
  window.setUTCHours(18, 0, 0, 0) // 01:00 the next day in Jakarta
  while (window.getUTCDay() !== 6) window.setUTCDate(window.getUTCDate() + 1)
  await page.route('**/api/v1/assets/a-closed-healthy/packages', (r) => r.fulfill({ json: {
    hostname: 'closed-healthy', enrolled: true, reported: true, supported: true, canReboot: true, canUpgradeRelease: true,
    checking: false, checkAsked: false, heardAt: new Date(now - 10_000).toISOString(),
    report: {
      checked_at: new Date(now - 40 * 60_000).toISOString(), manager: 'apt', supported: true, utc_offset_minutes: 420,
      updates: [],
      release: { distro: 'ubuntu', current: 'Ubuntu 24.04.3 LTS', version: '24.04', next: '26.04',
        next_name: 'Ubuntu 26.04.1 LTS', tool: 'do-release-upgrade' },
    },
    rule: rules()[1], holds: ['postgresql*'], timeZone: 'Asia/Jakarta', clockOffsetMinutes: 420, nextWindow: new Date(now + 2 * DAY).toISOString(), runs: [],
    autoRelease: {
      release: 'Ubuntu 26.04.1 LTS', offeredAt: new Date(now - 18 * DAY).toISOString(),
      from: new Date(now + 12 * DAY).toISOString(), nextWindow: window.toISOString(), delayDays: 30,
    },
  } }))
  await signIn(page)
  await page.goto('/assets/a-closed-healthy?tab=updates')
  await expect(page.getByTestId('auto-release')).toContainText('Then its rule upgrades it to Ubuntu 26.04.1 LTS')
  await expect(page.getByTestId('auto-release')).toContainText('01:00, Asia/Jakarta time')
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/server-updates.png`, fullPage: true })
})
