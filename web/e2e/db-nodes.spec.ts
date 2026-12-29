import { test, expect, type Page, type WebSocketRoute } from '@playwright/test'

/**
 * Adding a node to a Postgres, from the database's Replication panel: the
 * Standby & failover tab asks what the node is for, a standby can apply
 * changes late, and a delayed standby is paused from Recover data to get back
 * what a mistake on the primary changed. The control plane is answered here.
 */
test.use({ baseURL: 'http://localhost:5511', serviceWorkers: 'block' })

const SHOTS = process.env.ARGUS_SHOTS
const DB = '7f0c4f5e-5d2c-4e57-9b1a-0d5c3c1f0a22'
const mins = (n: number) => new Date(Date.now() - n * 60_000).toISOString()

async function signIn(page: Page) {
  await page.goto('/')
  await page.getByLabel(/^email$/i).fill('dev@northwind.id')
  await page.getByLabel(/^password$/i).fill('stub-password')
  await page.getByRole('button', { name: /^sign in$/i }).click()
  await expect(page.getByText('Dev Admin')).toBeVisible()
}

const database = {
  id: DB, assetId: 'a-orders-01', hostname: 'orders-db-01', engine: 'postgres', host: '/var/run/postgresql', port: 5432,
  poolerHost: '', poolerPort: 0, dbname: 'orders', adminUser: 'postgres', label: 'production', policy: {},
  createdBy: 'dev@northwind.id', createdAt: '2026-11-01T00:00:00Z', tunnelConnected: true,
}

const server = (id: string, hostname: string, address: string, extra = {}) => ({
  id, hostname, address, port: 22, os: 'linux', tags: [], groupId: 'g', kind: 'server', tunnelConnected: true,
  addresses: [{ address, family: 'ipv4' }], ...extra,
})

const node = (over: { id: string } & Record<string, unknown>) => ({
  databaseId: DB, dbname: 'orders', primaryHostname: 'orders-db-01', primaryAddress: '10.0.1.10', requestedBy: 'dev@northwind.id',
  state: 'done', stage: 'done', error: '', createdAt: mins(60 * 26), startedAt: mins(60 * 26), finishedAt: mins(60 * 25),
  streaming: true, watchedAt: mins(1), endpointInstance: '', endpointNote: '', ...over,
})

const NODES = [
  node({ id: 'n1', assetId: 'a-orders-02', hostname: 'orders-db-02', name: 'orders_db_02', replicaAddress: '10.0.2.15', replicaDatabaseId: 'd2',
    purpose: 'failover', applyDelayS: 0, lagS: 0, reason: 'keep orders writable if orders-db-01 goes down',
    detail: 'Postgres 16, streaming from orders-db-01; made a cluster of orders-db-01 and it' }),
  node({ id: 'n2', assetId: 'a-orders-03', hostname: 'orders-db-03', name: 'orders_db_03', replicaAddress: '10.0.3.15', replicaDatabaseId: 'd3',
    purpose: 'standby', applyDelayS: 3600, lagS: 3604, reason: 'a safety copy an hour behind, for mistakes',
    detail: 'Postgres 16, streaming from orders-db-01; applies changes 1 h late' }),
  node({ id: 'n3', assetId: 'a-reports-01', hostname: 'reports-db-01', name: 'reports_db_01', replicaAddress: '10.0.4.15', replicaDatabaseId: 'd4',
    purpose: 'standby', applyDelayS: 0, lagS: 0, reason: 'reports read the whole table every hour',
    detail: 'Postgres 16, streaming from orders-db-01' }),
]

function session() {
  return (ws: WebSocketRoute) => {
    const ans = (a: object) => ws.send(JSON.stringify({ type: 'ans', ans: a }))
    ws.send(JSON.stringify({ type: 'ready' }))
    ans({ type: 'ready', role: 'gembit_shirazi', level: 'dba', version: '16.4', session: 's1', via: 'direct',
      levels: { read: 'argus_read_orders', write: 'argus_write_orders', owner: 'argus_owner_orders', dba: 'argus_dba_orders' } })
    ws.onMessage((raw) => {
      // Publications, subscriptions and the rest are not what this is about.
      const { req } = JSON.parse(String(raw)) as { req: { id: number } }
      ans({ id: req.id, type: 'error', error: 'not answered in this test' })
    })
  }
}

async function routes(page: Page, asks: unknown[]) {
  let paused = false
  await page.route(`**/api/v1/databases/${DB}`, (r) => r.fulfill({ json: { database, access: { level: 'dba' } } }))
  await page.route(`**/api/v1/databases/${DB}/ticket`, (r) => r.fulfill({ json: { ticket: 't', level: 'dba', role: 'gembit_shirazi' } }))
  await page.route(`**/api/v1/databases/${DB}/cdc**`, (r) => r.fulfill({ status: 404, json: { error: 'not watched' } }))
  await page.route(`**/api/v1/databases/${DB}/read-endpoint`, (r) => r.fulfill({ json: { endpoint: null, choices: [] } }))
  await page.route(`**/api/v1/databases/${DB}/cluster`, (r) => r.fulfill({ json: { cluster: { id: 'c1', members: [
    { role: 'primary', hostname: 'orders-db-01', name: 'orders_db_01', databaseId: DB },
    { role: 'replica', hostname: 'orders-db-02', name: 'orders_db_02', databaseId: 'd2' },
  ] } } }))
  await page.route(`**/api/v1/databases/${DB}/replicas`, async (r) => {
    if (r.request().method() === 'POST') {
      asks.push(r.request().postDataJSON())
      return r.fulfill({ status: 202, json: node({ id: 'n4', state: 'pending', stage: 'approval' }) })
    }
    const rows = NODES.map((n) => (n.id === 'n2' && paused ? { ...n, pausedAt: mins(0), pausedBy: 'dev@northwind.id', lagS: 3700 } : n))
    return r.fulfill({ json: rows })
  })
  const replay = () => ({ replica: NODES[1], replay: { inRecovery: true, paused, applyDelayS: 3600, replayedAt: mins(61),
    receivedLsn: '3/1A2B3C40', replayedLsn: '3/0F00A118' } })
  await page.route(`**/api/v1/databases/${DB}/replicas/n2/replay`, (r) => r.fulfill({ json: replay() }))
  await page.route(`**/api/v1/databases/${DB}/replicas/n2/pause`, (r) => { paused = true; return r.fulfill({ json: replay() }) })
  await page.route(`**/api/v1/databases/${DB}/replicas/n2/resume`, (r) => { paused = false; return r.fulfill({ json: replay() }) })
  await page.route((u) => u.pathname === '/api/v1/assets', (r) => r.fulfill({ json: [
    server('a-orders-01', 'orders-db-01', '10.0.1.10'), server('a-orders-02', 'orders-db-02', '10.0.2.15'),
    server('a-orders-03', 'orders-db-03', '10.0.3.15'), server('a-reports-01', 'reports-db-01', '10.0.4.15'),
    server('a-orders-04', 'orders-db-04', '10.0.5.15'), server('a-web-01', 'web-01', '10.0.6.10', { tunnelConnected: false }),
  ] }))
}

async function openNodes(page: Page) {
  await page.goto(`/databases/${DB}`)
  await page.getByRole('button', { name: /^Replication/ }).first().click()
  await page.getByText('Standby & failover', { exact: true }).click()
  await expect(page.getByTestId('streaming-replica')).toHaveCount(3)
}

test('add a node for standby or failover, and get rows back from a delayed standby', async ({ page }) => {
  const asks: unknown[] = []
  await page.setViewportSize({ width: 1440, height: 1000 })
  await routes(page, asks)
  await page.routeWebSocket('**/api/v1/postgres**', session())
  await signIn(page)
  await openNodes(page)
  const rows = page.getByTestId('streaming-replica')
  await expect(rows.nth(0).getByTestId('replica-purpose')).toHaveText('Failover')
  await expect(rows.nth(1).getByTestId('replica-purpose')).toHaveText('Standby · 1 h late')
  await expect(rows.nth(1)).toContainText('Streaming, 1 h 0 min behind on purpose')
  await expect(rows.nth(2).getByTestId('replica-purpose')).toHaveText('Standby')
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/nodes.png` })

  // Add a node: a standby an hour late.
  await page.getByRole('button', { name: 'Add a node' }).click()
  const dialog = page.getByRole('dialog', { name: 'Add a node to orders' })
  await dialog.getByRole('combobox', { name: 'Server for the new node' }).click()
  await page.getByRole('option', { name: /orders-db-04/ }).click()
  await dialog.getByRole('combobox', { name: 'Apply changes late' }).click()
  await page.getByRole('option', { name: '1 hour' }).click()
  await dialog.getByRole('textbox', { name: 'Why (approvers see this)' }).fill('A safety copy an hour behind, in case a table is dropped by mistake')
  await expect(dialog).toContainText('reach this copy only 1 h later')
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/add-standby.png`, fullPage: true })

  // The same dialog for failover: no delay, and the cluster it joins.
  await dialog.getByTestId('purpose-failover').click()
  await expect(dialog).toContainText('Joins the cluster of orders-db-01 and orders-db-02')
  await expect(dialog.getByTestId('standby-delay')).toHaveCount(0)
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/add-failover.png`, fullPage: true })
  await dialog.getByRole('button', { name: 'Ask to add the node' }).click()
  await expect.poll(() => asks.at(-1)).toMatchObject({ assetId: 'a-orders-04', name: 'orders_db_04', purpose: 'failover', applyDelayS: 0 })

  // Recover data: pause the delayed standby.
  await page.locator('.mantine-Notification-root').getByRole('button').first().click()
  await rows.nth(1).getByRole('button', { name: 'Recover data' }).click()
  const rec = page.getByRole('dialog', { name: 'Recover data from orders-db-03' })
  await expect(rec.getByTestId('standby-now')).toContainText('It shows orders-db-01 as it was at')
  await expect(rec).toContainText('A mistake made on orders-db-01 now reaches it in about 1 h.')
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/recover.png` })
  await rec.getByRole('button', { name: 'Pause now' }).click()
  await expect(rec.getByRole('button', { name: 'Resume' })).toBeVisible()
  await expect(rec.getByTestId('standby-now')).toContainText('Paused')
  if (SHOTS) {
    await page.locator('.mantine-Notification-root').getByRole('button').first().click()
    await page.screenshot({ path: `${SHOTS}/recover-paused.png` })
    await page.emulateMedia({ colorScheme: 'dark' })
    await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'dark'))
    await page.screenshot({ path: `${SHOTS}/recover-paused-dark.png` })
    await rec.getByRole('button', { name: 'Close' }).click()
    await page.screenshot({ path: `${SHOTS}/nodes-paused-dark.png` })
    await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'light'))
    await page.setViewportSize({ width: 390, height: 844 })
    await rows.nth(1).scrollIntoViewIfNeeded()
    await page.screenshot({ path: `${SHOTS}/nodes-phone.png` })
  }
})
