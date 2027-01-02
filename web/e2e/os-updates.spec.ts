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

// The look that failed on 2026-12-07 over Docker's key: now a warning that
// names the repository and the key apt asked for, with the server's own
// updates still listed, and a fix that installs Docker's key.
test("a third party's source apt could not check is named, and its key can be installed", async ({ page }) => {
  const now = Date.now()
  let asked: unknown = null
  await page.route('**/api/v1/assets/a-closed-healthy/packages/runs', async (r) => {
    asked = r.request().postDataJSON()
    await r.fulfill({ status: 202, json: { id: 'r1', hostname: 'closed-healthy', assetHostname: 'closed-healthy',
      mode: 'apt_sources_fix', packages: [], holds: [], reboot: 'never', trigger: 'manual', state: 'queued',
      requestedBy: 'dev@northwind.id', requestedAt: new Date().toISOString(), updatedAt: new Date().toISOString(),
      step: '', message: '', planned: 0, upgraded: [], restarted: [], rebootRequired: false, rebooted: false } })
  })
  await page.route('**/api/v1/assets/a-closed-healthy/packages', (r) => r.fulfill({ json: {
    hostname: 'closed-healthy', enrolled: true, reported: true, supported: true, canReboot: true, canUpgradeRelease: true,
    checking: false, checkAsked: false, heardAt: new Date(now - 10_000).toISOString(),
    report: {
      checked_at: new Date(now - 4 * 60_000).toISOString(), manager: 'apt', supported: true, utc_offset_minutes: 420,
      updates: [
        { name: 'openssl', installed: '3.0.13-0ubuntu3.5', available: '3.0.13-0ubuntu3.6', security: true, origin: 'noble-security' },
        { name: 'libssl3t64', installed: '3.0.13-0ubuntu3.5', available: '3.0.13-0ubuntu3.6', security: true, origin: 'noble-security' },
        { name: 'vim', installed: '2:9.1.0016-1ubuntu7.8', available: '2:9.1.0016-1ubuntu7.9', origin: 'noble-updates' },
      ],
      apt_sources: {
        fingerprint: 'd'.repeat(64),
        unsigned: [{
          uri: 'https://download.docker.com/linux/ubuntu', host: 'download.docker.com', suite: 'noble', problem: 'missing',
          keys: ['7EA0A9C3F273FCD8'],
          why: "The following signatures couldn't be verified because the public key is not available: NO_PUBKEY 7EA0A9C3F273FCD8",
          file: 'sources.list.d/docker.list', signed_by: '/etc/apt/keyrings/docker.gpg',
          key_url: 'https://download.docker.com/linux/ubuntu/gpg', key_file: '/etc/apt/keyrings/argus-download.docker.com.asc',
          action: 'key',
        }],
      },
    },
    rule: rules()[1], holds: [], timeZone: 'Asia/Jakarta', clockOffsetMinutes: 420, nextWindow: null, runs: [],
  } }))
  await signIn(page)
  await page.goto('/assets/a-closed-healthy?tab=updates')
  await expect(page.getByText('apt skipped download.docker.com: its signature could not be checked')).toBeVisible()
  await expect(page.getByText('openssl', { exact: true })).toBeVisible()
  await expect(page.getByText(/The last look failed/)).toHaveCount(0)
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/unsigned.png`, fullPage: true })
  await page.getByRole('button', { name: "Install download.docker.com's key…" }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog).toContainText('The key is refused unless it holds 7EA0A9C3F273FCD8')
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/unsigned-confirm.png` })
  await dialog.getByRole('button', { name: "Install download.docker.com's signing key" }).click()
  await expect.poll(() => asked).toEqual({ mode: 'apt_sources_fix', reboot: 'never', expect: 'd'.repeat(64) })
  if (SHOTS) {
    await page.keyboard.press('Escape')
    await page.emulateMedia({ colorScheme: 'dark' })
    await page.setViewportSize({ width: 390, height: 844 })
    await page.reload()
    await expect(page.getByText(/apt skipped download.docker.com/)).toBeVisible()
    await page.screenshot({ path: `${SHOTS}/unsigned-phone.png`, fullPage: true })
  }
})

// The upgrade of 2027-01-02: id.archive.ubuntu.com answered 403 Forbidden
// for one package of the new release and do-release-upgrade gave up before
// changing anything, telling the person to check their Internet connection.
// Now the result names the mirror, and the release card offers the switch
// to archive.ubuntu.com, asked and approved like any change to apt's sources.
test('a mirror that refused a file the upgrade needs is named, with the switch beside the upgrade', async ({ page }) => {
  const now = Date.now()
  const at = (ms: number) => new Date(now - ms).toISOString()
  let asked: unknown = null
  await page.route('**/api/v1/assets/a-closed-healthy/packages/runs', async (r) => {
    asked = r.request().postDataJSON()
    await r.fulfill({ status: 202, json: { id: 'r2', hostname: 'closed-healthy', assetHostname: 'closed-healthy',
      mode: 'apt_sources_fix', packages: [], holds: [], reboot: 'never', trigger: 'manual', state: 'queued',
      requestedBy: 'dev@northwind.id', requestedAt: at(0), updatedAt: at(0),
      step: '', message: '', planned: 0, upgraded: [], restarted: [], rebootRequired: false, rebooted: false } })
  })
  const why = 'the mirror id.archive.ubuntu.com answered 403 Forbidden for libgpgmepp7_2.0.0-2_amd64.deb'
  await page.route('**/api/v1/assets/a-closed-healthy/packages', (r) => r.fulfill({ json: {
    hostname: 'closed-healthy', enrolled: true, reported: true, supported: true, canReboot: true, canUpgradeRelease: true,
    checking: false, checkAsked: false, heardAt: at(10_000),
    report: {
      checked_at: at(60_000), manager: 'apt', supported: true, utc_offset_minutes: 420, updates: [],
      release: { distro: 'ubuntu', current: 'Ubuntu 24.04.3 LTS', version: '24.04', next: '26.04',
        next_name: 'Ubuntu 26.04 LTS', tool: 'do-release-upgrade' },
      apt_sources: {
        fingerprint: 'e'.repeat(64),
        mirror: { host: 'id.archive.ubuntu.com', to: 'archive.ubuntu.com', files: ['sources.list'],
          why: '403 Forbidden',
          file: 'libgpgmepp7_2.0.0-2_amd64.deb', refused_at: at(90_000) },
      },
    },
    rule: rules()[0], holds: [], timeZone: 'Asia/Jakarta', clockOffsetMinutes: 420, nextWindow: null,
    runs: [{ id: 'r1', hostname: 'closed-healthy', assetHostname: 'closed-healthy', mode: 'release_upgrade',
      release: '26.04', packages: [], holds: [], reboot: 'if_needed', trigger: 'manual', state: 'failed',
      requestedBy: 'dev@northwind.id', requestedAt: at(8 * 60_000), decidedBy: null, decidedAt: null,
      sentAt: at(8 * 60_000), startedAt: at(7 * 60_000), finishedAt: at(90_000), updatedAt: at(90_000),
      step: 'upgrade', planned: 0, upgraded: [], restarted: [], rebootRequired: false, rebooted: false,
      batchId: null, batchPosition: null,
      message: 'do-release-upgrade could not download libgpgmepp7_2.0.0-2_amd64.deb from the mirror id.archive.ubuntu.com, ' +
        "which answered 403 Forbidden, so it stopped before changing any package: nothing was changed and the server is still on Ubuntu 24.04.3 LTS. This is the mirror, not the server's Internet connection: the main archive archive.ubuntu.com has that file.",
      outcome: { changed: 'no', why, next: [
        'On the Updates tab, press Use archive.ubuntu.com… and approve it: Argus points apt at archive.ubuntu.com instead of id.archive.ubuntu.com, keeps a copy of each file it changes in /var/backups/argus-apt-sources, and puts them back if apt cannot read archive.ubuntu.com.',
        'Ask for the upgrade to Ubuntu 26.04 LTS again.'] } }],
  } }))
  await signIn(page)
  await page.goto('/assets/a-closed-healthy?tab=updates')
  const alert = page.getByTestId('mirror-alert')
  await expect(alert).toHaveCount(1)
  await expect(alert).toContainText('The mirror id.archive.ubuntu.com refused a file the upgrade needs')
  await expect(alert).toContainText('id.archive.ubuntu.com answered 403 Forbidden, while archive.ubuntu.com has it')
  await expect(alert).toContainText("That is the mirror, not this server's Internet connection")
  await expect(alert).toContainText('Then upgrade to Ubuntu 26.04 LTS again')
  await expect(page.getByText(why, { exact: false }).first()).toBeVisible()
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/mirror-refused.png`, fullPage: true })
  await alert.getByRole('button', { name: 'Use archive.ubuntu.com…' }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog).toContainText('Points every entry naming id.archive.ubuntu.com at archive.ubuntu.com')
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/mirror-refused-confirm.png` })
  await dialog.getByRole('button', { name: 'Use archive.ubuntu.com instead of id.archive.ubuntu.com' }).click()
  await expect.poll(() => asked).toEqual({ mode: 'apt_sources_fix', reboot: 'never', expect: 'e'.repeat(64) })
  if (SHOTS) {
    await page.keyboard.press('Escape')
    await page.emulateMedia({ colorScheme: 'dark' })
    await page.reload()
    await expect(page.getByTestId('mirror-alert')).toBeVisible()
    await page.screenshot({ path: `${SHOTS}/mirror-refused-dark.png`, fullPage: true })
    await page.setViewportSize({ width: 390, height: 844 })
    await page.reload()
    await expect(page.getByTestId('mirror-alert')).toBeVisible()
    await page.screenshot({ path: `${SHOTS}/mirror-refused-phone.png`, fullPage: true })
  }
})
