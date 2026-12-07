import { test, expect, type Page } from '@playwright/test'

/**
 * How argus-dbproxy performs, on a server's Database proxy tab, against
 * e2e/authstub.mjs with the proxy and its history answered here: what it
 * carries (transactions and queries a second, connections, the wait for one)
 * beside what it uses (processor, memory, descriptors).
 */
test.use({ baseURL: 'http://localhost:5511', serviceWorkers: 'block' })

const SHOTS = process.env.ARGUS_SHOTS
const MB = 1024 ** 2

async function signIn(page: Page) {
  await page.goto('/')
  await page.getByLabel(/^email$/i).fill('dev@northwind.id')
  await page.getByLabel(/^password$/i).fill('stub-password')
  await page.getByRole('button', { name: /^sign in$/i }).click()
  await expect(page.getByText('Dev Admin')).toBeVisible()
}

const stat = { total: 9, idle: 3, inUse: 6, waiting: 0, acquires: 1_204_331, waitedMs: 4_210, timeouts: 0, pinned: 1, maxPinned: 5, pinsRefused: 0 }
const proxies = {
  state: 'ok',
  result: {
    ok: true, supported: true, proxies: [{
      port: 6432, maxClients: 2000, clientTls: true, running: true, clients: 186, startedAt: new Date(Date.now() - 9 * 86400_000).toISOString(),
      routes: [{
        ...stat, name: 'shop', host: '10.0.0.5', port: 5432, database: 'shop', role: 'shop_app', sslmode: 'require', maxConns: 20,
        pinning: {}, replicas: ['10.0.0.6:5432'], readName: 'shop_ro', readMaxConns: 20, read: { ...stat, inUse: 3, idle: 5, total: 8 },
        servers: [{ address: '10.0.0.5:5432', role: 'primary' }, { address: '10.0.0.6:5432', role: 'standby' }],
      }],
    }],
  },
}

/** A working day through the proxy, with a quiet stretch where it was restarted. */
function history(range: string) {
  const spans: Record<string, [number, number]> = { '6h': [6 * 3600, 300], '24h': [86400, 300], '7d': [7 * 86400, 1800], '30d': [30 * 86400, 7200] }
  const [span, step] = spans[range]!
  const to = Date.now()
  const from = to - span * 1000
  const n = Math.floor(span / step)
  let seed = 11
  const rnd = () => ((seed = (seed * 16807) % 2147483647) / 2147483647)
  const points = []
  for (let i = 0; i < n; i++) {
    if (i > n * 0.55 && i < n * 0.57) continue
    const t = from + (i + 1) * step * 1000
    const day = Math.max(0, Math.sin(((t / 3_600_000) % 24) / 24 * 2 * Math.PI - 1.4))
    const tps = Math.round((240 + 1100 * day + rnd() * 90) * 10) / 10
    const clients = Math.round(80 + 130 * day + rnd() * 15)
    const inUse = Math.min(40, Math.round(4 + 26 * day + rnd() * 4))
    points.push({
      at: new Date(Math.floor(t / (step * 1000)) * step * 1000).toISOString(), samples: step / 60, running: step / 60,
      cpu: Math.round((0.6 + 3.1 * day + rnd() * 0.3) * 10) / 10, cpuMax: Math.round((1.2 + 5 * day + rnd()) * 10) / 10,
      memory: Math.round((26 + 9 * day + rnd()) * MB), fds: clients + inUse + 18, fdLimit: 2296,
      clients, servers: Math.min(40, inUse + 5), inUse, waiting: day > 0.92 ? Math.round(rnd() * 3) : 0, maxConns: 40,
      tps, tpsMax: Math.round(tps * 1.35), qps: Math.round(tps * 3.4 * 10) / 10, qpsMax: Math.round(tps * 3.4 * 1.35),
      waitMs: Math.round((0.04 + (day > 0.92 ? 1.6 * rnd() : 0)) * 100) / 100, waitMax: Math.round((0.3 + 4 * day * rnd()) * 100) / 100,
    })
  }
  return {
    range, stepSeconds: step, from: new Date(from).toISOString(), to: new Date(to).toISOString(), reported: true, points,
    latestAt: new Date(to - 35_000).toISOString(),
    latest: {
      port: 6432, kind: 'proxy', running: true, clients: 186, servers: 17, in_use: 9, waiting: 0, max_conns: 40,
      cpu: 2.4, memory: 33 * MB, fds: 221, fd_limit: 2296, threads: 11, tps: 1012.4, qps: 3441.6, wait_ms: 0.07,
    },
  }
}

test('the Database proxy tab shows what the proxy carries beside what it uses', async ({ page }) => {
  const asked: string[] = []
  await page.route('**/api/v1/assets/*/dbproxy', (r) => r.fulfill({ json: proxies }))
  await page.route('**/api/v1/assets/*/poolers/**', (r) => {
    const u = new URL(r.request().url())
    asked.push(`${u.pathname.split('/').pop()} ${u.searchParams.get('range')}`)
    return r.fulfill({ json: history(u.searchParams.get('range') ?? '24h') })
  })
  await signIn(page)
  await page.goto('/assets/a-closed-healthy?tab=dbproxy')
  const box = page.getByTestId('pooler-metrics-6432')
  await expect(box.getByText('How the proxy on port 6432 performs')).toBeVisible()
  await expect(box.getByTestId('now-Transactions')).toContainText('1.0k/s')
  await expect(box.getByTestId('now-Transactions')).toContainText('3.4k/s queries')
  await expect(box.getByTestId('now-Memory')).toContainText('33 MB')
  await expect(box.getByTestId('now-Descriptors')).toContainText('of 2296 allowed')
  await expect(box.getByTestId('pooler-chart-rate')).toContainText('last 24 h: ')
  await expect(box.getByTestId('pooler-chart-cpu')).toBeVisible()
  await expect(box.getByTestId('pooler-chart-conns')).toBeVisible()
  await expect(box.getByTestId('pooler-chart-clients')).toBeVisible()
  expect(asked).toContain('6432 24h')

  await box.getByText('7 days').click()
  await expect(box.getByTestId('pooler-chart-rate')).toContainText('last 7 days')
  expect(asked).toContain('6432 7d')
  await box.getByText('24 h').click()

  if (SHOTS) {
    await page.setViewportSize({ width: 1440, height: 1500 })
    await page.getByRole('heading', { name: 'Proxy on port 6432', exact: true }).scrollIntoViewIfNeeded()
    await page.screenshot({ path: `${SHOTS}/proxy-performance.png` })
    await box.screenshot({ path: `${SHOTS}/proxy-performance-charts.png` })
    await page.emulateMedia({ colorScheme: 'dark' })
    await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'dark'))
    await box.screenshot({ path: `${SHOTS}/proxy-performance-dark.png` })
    await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'light'))
    await page.setViewportSize({ width: 390, height: 844 })
    await box.screenshot({ path: `${SHOTS}/proxy-performance-phone.png` })
  }
})

test('someone outside the fleet roles is told why there are no charts', async ({ page }) => {
  await page.route('**/api/v1/assets/*/dbproxy', (r) => r.fulfill({ json: proxies }))
  await page.route('**/api/v1/assets/*/poolers/**', (r) =>
    r.fulfill({ status: 403, json: { error: "seeing a pooler's metrics requires the admin, owner or auditor role" } }))
  await signIn(page)
  await page.goto('/assets/a-closed-healthy?tab=dbproxy')
  await expect(page.getByTestId('pooler-metrics-6432')).toContainText('only the admin, owner and auditor roles see them')
})
