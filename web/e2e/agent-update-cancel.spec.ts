import { test, expect, type Page } from '@playwright/test'

/**
 * Taking an agent update back, on a server's Agent tab, against
 * e2e/authstub.mjs with the update calls answered here: Cancel while the
 * agent waits, no Cancel once it is installing (and why), and what the card
 * says between a cancel and the agent acting on it.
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

const request = { id: 'r1', version: '1.4.0', now: false, restart: false, requestedAt: ago(3 * 60_000), requestedBy: 'dev@northwind.id' }
const view = (over: object) => ({
  hostname: 'closed-healthy', enrolled: true, agentVersion: '1.3.2', agentLastSeenAt: ago(8_000), activeSessions: 1,
  latest: '1.4.0', consoleVersion: '1.4.0', controlHost: false, request: null,
  status: { supported: true, restartable: true }, ...over,
})

async function shoot(page: Page, name: string) {
  if (!SHOTS) return
  await page.screenshot({ path: `${SHOTS}/${name}.png`, fullPage: true })
}

test('an update still waiting is taken back, and the card says it is stopping', async ({ page }) => {
  let v: object = view({
    request,
    status: { supported: true, restartable: true, id: 'r1', from: '1.3.2', target: '1.4.0', state: 'waiting', sessions: 1,
      message: 'downloaded 1.4.0; waiting for 1 open session(s) to end', at: ago(20_000) },
  })
  let cancelled = 0
  await page.route('**/api/v1/assets/*/agent/update', (r) => {
    if (r.request().method() === 'DELETE') {
      cancelled++
      v = view({ status: { supported: true, restartable: true, id: 'r1', from: '1.3.2', target: '1.4.0', state: 'waiting', sessions: 1 } })
      return r.fulfill({ json: { status: 'cancelled' } })
    }
    return r.fulfill({ json: v })
  })
  await signIn(page)
  await page.goto('/assets/a-closed-healthy?tab=agent')
  await expect(page.getByText('Updating to 1.4.0')).toBeVisible()
  await shoot(page, 'waiting')
  await page.getByRole('button', { name: 'Cancel', exact: true }).click()
  await expect.poll(() => cancelled).toBe(1)
  await expect(page.getByText('Stopping the update')).toBeVisible()
  await shoot(page, 'stopping')
})

test('an update the agent is installing offers no cancel, and says why', async ({ page }) => {
  await page.route('**/api/v1/assets/*/agent/update', (r) => r.fulfill({ json: view({
    request,
    status: { supported: true, restartable: true, id: 'r1', from: '1.3.2', target: '1.4.0', state: 'restarting',
      message: 'installing 1.4.0', at: ago(5_000) },
  }) }))
  await signIn(page)
  await page.goto('/assets/a-closed-healthy?tab=agent')
  await expect(page.getByText(/This can no longer be cancelled: the agent is installing 1\.4\.0/)).toBeVisible()
  await expect(page.getByRole('button', { name: 'Cancel', exact: true })).toHaveCount(0)
  await shoot(page, 'installing')
  if (SHOTS) {
    await page.emulateMedia({ colorScheme: 'dark' })
    await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'dark'))
    await shoot(page, 'installing-dark')
    await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'light'))
    await page.setViewportSize({ width: 390, height: 844 })
    await shoot(page, 'installing-phone')
  }
})

test('a cancel the agent was too late for says the update is finishing', async ({ page }) => {
  await page.route('**/api/v1/assets/*/agent/update', (r) => r.fulfill({ json: view({
    status: { supported: true, restartable: true, id: 'r1', from: '1.3.2', target: '1.4.0', state: 'restarting',
      message: 'installing 1.4.0', at: ago(5_000) },
  }) }))
  await signIn(page)
  await page.goto('/assets/a-closed-healthy?tab=agent')
  await expect(page.getByText('The update is finishing')).toBeVisible()
  await shoot(page, 'finishing')
})

test('a full disk is said before anything is downloaded', async ({ page }) => {
  await page.route('**/api/v1/assets/*/agent/update', (r) => r.fulfill({ json: view({
    status: { supported: true, restartable: true, id: 'r1', from: '1.3.2', target: '1.4.0', state: 'failed', retry: true,
      message: 'the disk holding /var/lib/argus-agent/update has 2.1 MB free, and the update needs about 192.0 MB to download the new version and keep a way back; nothing was changed. Free some space on this server and update it again',
      at: ago(40_000) },
  }) }))
  await signIn(page)
  await page.goto('/assets/a-closed-healthy?tab=agent')
  await expect(page.getByText('Update not installed yet')).toBeVisible()
  await shoot(page, 'no-room')
})
