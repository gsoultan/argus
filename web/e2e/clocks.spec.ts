import { test, expect, type Page } from '@playwright/test'

/**
 * Server clocks, against e2e/authstub.mjs with the clock calls answered
 * here: the Servers page's Clocks card with the control plane's own server
 * hours ahead and a Production server waiting for approval, approving it,
 * one server's Clock card on its Overview, and the control plane's clock on
 * Global.
 */
test.use({ baseURL: 'http://localhost:5511', serviceWorkers: 'block' })

const SHOTS = process.env.ARGUS_SHOTS
const ago = (ms: number) => new Date(Date.now() - ms).toISOString()

async function signIn(page: Page) {
  await page.goto('/')
  await page.getByLabel(/^email$/i).fill('dev@northwind.id')
  await page.getByLabel(/^password$/i).fill('stub-password')
  await page.getByRole('button', { name: /^sign in$/i }).click()
  await expect(page.getByText('Dev Admin')).toBeVisible()
}

async function shoot(page: Page, name: string) {
  if (!SHOTS) return
  await page.screenshot({ path: `${SHOTS}/${name}.png`, fullPage: true })
}

const kept = { now: ago(0), ntp: true, synced: true, service: 'chronyd', source: '169.254.169.123', canSync: true }
const control = {
  reference: 'https://api.github.com', offsetMs: 20_280_000, checkedAt: ago(4 * 60_000), off: true,
  words: "This control plane's clock is 5h38m0s ahead of https://api.github.com.",
}

const clock = (over: object) => ({
  assetId: 'a-closed-healthy', hostname: 'closed-healthy', agent: 'closed-healthy', controlHost: false, production: false,
  beat: kept, offsetMs: 140, vsControl: false, at: ago(10_000), state: 'ok',
  words: 'Within 30s of the right time; kept by chronyd.', sync: null, ...over,
})

const dbSync = (approved: boolean) => ({
  id: 's1', hostname: 'db-01', assetHostname: 'db-01', state: approved ? 'queued' : 'awaiting_approval',
  auto: true, reason: 'Network time is off.', requestedBy: 'Argus', requestedAt: ago(3 * 60_000),
  decidedBy: approved ? 'dev@northwind.id' : undefined, message: '', commands: [],
})

function fleet(approved: boolean) {
  return {
    control,
    wrong: 2,
    servers: [
      clock({ assetId: 'a-imp-argus', hostname: 'imp-argus', agent: 'imp-argus', controlHost: true, state: 'off',
        offsetMs: 20_280_000, words: '5h38m0s ahead of the right time; kept by chronyd.',
        sync: { id: 's0', hostname: 'imp-argus', assetHostname: 'imp-argus', state: 'running', auto: true,
          reason: '5h38m0s ahead of the right time.', requestedBy: 'Argus', requestedAt: ago(40_000), sentAt: ago(30_000),
          message: 'starting', commands: [] } }),
      clock({ assetId: 'a-db-01', hostname: 'db-01', agent: 'db-01', production: true, state: 'unsynced',
        beat: { ...kept, ntp: false, synced: false, service: 'systemd-timesyncd', source: undefined },
        words: 'Within 30s of the right time; network time is off.',
        sync: dbSync(approved) }),
      clock({}),
      clock({ assetId: 'a-web-02', hostname: 'web-02', agent: 'web-02' }),
    ],
  }
}

test('the Clocks card shows the wrong clocks, and a Production sync is approved', async ({ page }) => {
  let approved = 0
  await page.route('**/api/v1/clocks**', (r) => {
    const asset = new URL(r.request().url()).searchParams.get('asset')
    const all = fleet(approved > 0)
    return r.fulfill({ json: asset ? { ...all, servers: all.servers.filter((s) => s.assetId === asset) } : all })
  })
  await page.route('**/api/v1/clock-syncs/*/approve', (r) => {
    approved++
    return r.fulfill({ json: dbSync(true) })
  })
  await signIn(page)
  await page.goto('/assets')
  const card = page.getByTestId('clock-fleet')
  await expect(card).toBeVisible()
  await expect(page.getByText("This control plane's clock is 5h38m0s ahead")).toBeVisible()
  await expect(card.getByText('5h38m0s ahead of the right time; kept by chronyd.')).toBeVisible()
  await expect(card.getByText(/Argus asked to put it right .* waits for an admin to approve/)).toBeVisible()
  await expect(card.getByText('2 other servers have the right time.')).toBeVisible()
  await card.scrollIntoViewIfNeeded()
  await shoot(page, 'clocks-card')
  if (SHOTS) {
    await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'dark'))
    await shoot(page, 'clocks-card-dark')
    await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'light'))
    await page.setViewportSize({ width: 390, height: 844 })
    await shoot(page, 'clocks-card-phone')
    await page.setViewportSize({ width: 1280, height: 900 })
  }
  await card.getByRole('button', { name: 'Approve' }).click()
  await expect.poll(() => approved).toBe(1)
  await expect(card.getByText(/goes to the server on its next heartbeat/)).toBeVisible()
})

test("a server's Overview shows its clock with Sync now", async ({ page }) => {
  let asked = 0
  await page.route('**/api/v1/clocks**', (r) => r.fulfill({ json: { control, wrong: 0, servers: [clock({})] } }))
  await page.route('**/api/v1/assets/*/clock/sync', (r) => {
    asked++
    return r.fulfill({ status: 202, json: { ...dbSync(false), id: 's9', state: 'queued', hostname: 'closed-healthy' } })
  })
  await signIn(page)
  await page.goto('/assets/a-closed-healthy')
  await expect(page.getByText('Within 30s of the right time; kept by chronyd.')).toBeVisible()
  await expect(page.getByText('Time from 169.254.169.123')).toBeVisible()
  await shoot(page, 'server-clock')
  await page.getByRole('button', { name: 'Sync now' }).click()
  await expect.poll(() => asked).toBe(1)
})
