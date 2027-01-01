import { test, expect, type Page } from '@playwright/test'

/**
 * Following a size suggestion on a running server, against e2e/authstub.mjs
 * with the suggestion and the change served by the test. It used to say
 * "stop it first" with the size and the button off. Now it says the server
 * is stopped, resized and started as one change, what that costs in
 * downtime and in its public address, and, for someone nobody else can
 * approve for, lets them approve it in the same dialog.
 */
test.use({ baseURL: 'http://localhost:5511', serviceWorkers: 'block' })

const SHOTS = process.env.ARGUS_SHOTS

const DOWN = {
  kind: 'resize-down', assetId: 'a-closed-healthy', hostname: 'hermod.mulford.id', title: 'hermod.mulford.id has been idle for 14 days',
  detail: 'Its processor stayed under 10% and memory under 60% every hour. t4g.micro would do and saves about $6.13 a month. Resizing stops and starts it.',
  instance: {
    accountId: 'ca1', accountName: 'payments-prod', provider: 'aws', environment: 'production', firstSeen: '2026-01-01T00:00:00Z', seenAt: new Date().toISOString(),
    madeByArgus: false, resource: { kind: 'instance', id: 'i-0hermod', name: 'hermod.mulford.id', region: 'ap-southeast-3', state: 'running', size: 't4g.small', publicIp: '16.78.40.12' },
  },
  size: 't4g.micro', monthly: -6.13, load: { busyHours: 0, hours: 24, peakCpu: 4, peakMem: 41, days: 14 },
}

const SUMMARY = 'Stop hermod.mulford.id, change it from t4g.small to t4g.micro and start it again (it is down for a few minutes; its public address 16.78.40.12 changes)'
const change = (state: string) => ({
  id: 'cc-1', accountId: 'ca1', accountName: 'payments-prod', region: 'ap-southeast-3', action: 'resize', resourceId: 'i-0hermod', resourceName: 'hermod.mulford.id',
  environment: 'production', level: 'change', summary: SUMMARY, spec: { size: 't4g.micro', from: 't4g.small', restart: true }, reason: 'following recommendation',
  requestedBy: 'dev@northwind.id', requestedAt: new Date().toISOString(), state, result: state === 'applied' ? { detail: 'Stopped hermod.mulford.id, changed it to t4g.micro and started it again' } : {},
})

async function signIn(page: Page, alone: boolean) {
  await page.route('**/api/v1/assets/*/suggestion', (r) => r.fulfill({ json: { suggestion: DOWN } }))
  await page.route('**/api/v1/cloud/launch-options?*', (r) => r.fulfill({ json: {
    images: [], sizes: ['t4g.micro', 't4g.small', 't4g.medium'], subnets: [], firewalls: [], environment: 'production', needsApproval: true } }))
  await page.route('**/api/v1/approvals/self', (r) => r.fulfill({ json: { requests: alone, runs: false, phrase: 'I approve my own request' } }))
  await page.route('**/api/v1/cloud/resources?kind=address', (r) => r.fulfill({ json: { items: [] } }))
  await page.route('**/api/v1/cloud/changes', (r) => r.request().method() === 'POST'
    ? r.fulfill({ status: 202, json: change('awaiting_approval') })
    : r.fallback())
  await page.route('**/api/v1/cloud/changes/cc-1/approve', (r) => r.fulfill({ json: change('applied') }))
  await page.goto('/')
  await page.getByLabel(/^email$/i).fill('dev@northwind.id')
  await page.getByLabel(/^password$/i).fill('stub-password')
  await page.getByRole('button', { name: /^sign in$/i }).click()
  await expect(page.getByText('Dev Admin')).toBeVisible()
}

async function open(page: Page) {
  await page.goto('/assets/a-closed-healthy')
  await page.getByTestId('suggestion').getByRole('button', { name: /Resize to t4g\.micro/ }).click()
  const dialog = page.getByRole('dialog', { name: 'Change the size of hermod.mulford.id' })
  await expect(dialog).toBeVisible()
  return dialog
}

test('a running server is stopped, resized and started as one change', async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 1000 })
  await signIn(page, false)
  const dialog = await open(page)
  await expect(dialog.getByTestId('resize-restart')).toContainText('Argus stops hermod.mulford.id, changes it, and starts it again, as one change')
  await expect(dialog).toContainText('Its public address 16.78.40.12 changes, since it is not an Elastic IP')
  await expect(dialog).not.toContainText('Stop it first')
  await expect(dialog.getByText('Someone else approves this')).toBeVisible()
  await dialog.getByLabel('Why').fill('following recommendation')
  await expect(dialog.getByRole('button', { name: 'Ask for approval' })).toBeEnabled()
  if (SHOTS) await dialog.screenshot({ path: `${SHOTS}/resize-running.png` })
})

test('the only approver approves it in the same dialog', async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 1000 })
  await signIn(page, true)
  const dialog = await open(page)
  await expect(dialog.getByText('You approve this yourself')).toBeVisible()
  await expect(dialog.getByText('Someone else approves this')).toBeHidden()
  await dialog.getByLabel('Why').fill('following recommendation')
  if (SHOTS) await dialog.screenshot({ path: `${SHOTS}/resize-alone.png` })
  await dialog.getByRole('button', { name: 'Ask for approval' }).click()
  const asked = page.getByTestId('approve-asked')
  await expect(asked).toContainText(SUMMARY)
  if (SHOTS) await page.getByRole('dialog').first().screenshot({ path: `${SHOTS}/resize-asked.png` })
  await asked.getByRole('button', { name: 'Approve and run it' }).click()
  const confirm = page.getByRole('dialog', { name: 'Approve your own request' })
  await confirm.getByRole('textbox').fill('I approve my own request')
  await confirm.getByRole('button', { name: 'Approve' }).click()
  await expect(page.getByText('Resized and started again')).toBeVisible()
  await expect(page.getByTestId('approve-asked')).toBeHidden()
})

test('on a phone, in dark', async ({ page }) => {
  await page.emulateMedia({ colorScheme: 'dark' })
  await signIn(page, false)
  await page.evaluate(() => localStorage.setItem('mantine-color-scheme-value', 'dark'))
  await page.setViewportSize({ width: 390, height: 844 })
  const dialog = await open(page)
  await expect(dialog.getByTestId('resize-restart')).toBeVisible()
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/resize-phone-dark.png` })
})
