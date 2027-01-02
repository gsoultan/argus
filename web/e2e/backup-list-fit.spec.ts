import { test, expect, type Page, type WebSocketRoute } from '@playwright/test'

/**
 * The backups list fits its panel. A long file name on one line and a row of
 * four actions used to make the table wider than the panel, and the panel's
 * own scroll area then slid sideways: the tiles and cards above were cut off
 * on the left and the table ran off the right, with a scrollbar under it all.
 */
test.use({ baseURL: 'http://localhost:5511', serviceWorkers: 'block' })

const SHOTS = process.env.ARGUS_SHOTS
const DB = '7f0c4f5e-5d2c-4e57-9b1a-0d5c3c1f0a11'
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

const database = {
  id: DB, assetId: 'a-closed-healthy', hostname: 'ip-10-0-2-227', engine: 'postgres', host: '127.0.0.1', port: 5432,
  poolerHost: '', poolerPort: 0, dbname: 'freya_db', adminUser: 'postgres', label: 'production', policy: {},
  createdBy: 'dev@northwind.id', createdAt: '2026-11-01T00:00:00Z', tunnelConnected: true,
}

const schedule = {
  databaseId: DB, enabled: true, every: 'daily', atHour: 2, atMinute: 0, weekday: 0, destination: 'control', targetId: 't-nas',
  keepLast: 14, keepDays: 0, nextRunAt: ago(-6 * 3600_000), misses: 0, updatedBy: 'dev@northwind.id', updatedAt: ago(86_400_000), exists: true,
  testEvery: 'off', testHour: 4, testMinute: 0, testWeekday: 0, testChecks: [], namePattern: '{db}_{type}_{YYYYMMDD}_{HHmmss}',
}

const backup = (id: string, over: object = {}) => ({
  id, databaseId: DB, startedBy: 'dev@northwind.id', reason: '', state: 'done', stage: '', detail: '', error: '', destination: 'both',
  onServer: true, onControl: true, bytes: 3_400_000_000, sha256: '', keyId: 'k', serverVersion: '16.4', dumpVersion: '16.4', verified: true,
  pinned: false, startedAt: ago(30 * 3600_000), finishedAt: ago(30 * 3600_000 - 300_000), reportedAt: ago(30 * 3600_000 - 300_000),
  kind: 'full', format: 'logical', targetId: 't-nas', fileName: 'freya_db_full_20261229_020000.argusdump', ...over,
})

const targets = [{ id: 't-nas', name: 'Office NAS', kind: 'smb', provider: 'smb', where: '\\\\nas.local\\backups\\argus' }]

const view = {
  backups: [
    backup('b2', { startedAt: ago(4 * 3600_000), finishedAt: ago(4 * 3600_000 - 120_000), bytes: 610_000_000,
      selection: { excludeData: [{ schema: 'public', name: 'audit_log' }, { schema: 'public', name: 'sessions' }] },
      note: 'Left out foreign keys to tables or rows not in this backup: login_events_session_id_fkey on public.login_events.',
      fileName: 'freya_db_manual_20261230_074012.argusdump' }),
    backup('b1'),
  ],
  running: null, schedule, restores: [], level: 'dba', storage: false, targets, staleAfterS: 120, tests: [], testing: null, lastGood: null,
}

const objects = {
  schemas: ['billing', 'public'],
  tables: [
    { schema: 'billing', name: 'invoices' }, { schema: 'billing', name: 'payments' },
    { schema: 'public', name: 'audit_log' }, { schema: 'public', name: 'customers' }, { schema: 'public', name: 'login_events' },
    { schema: 'public', name: 'orders' }, { schema: 'public', name: 'sessions' }, { schema: 'public', name: 'webhook_deliveries' },
  ],
  functions: [],
}

const catalog = {
  catalog: { dumpVersion: '16.4', restoreVersion: '16.4', serverVersion: '16.4', freeBytes: 400_000_000_000, dir: '/var/lib/argus/backups',
    compression: 'zstd', serverMajor: 16, physical: false, summarizeWal: true },
  keyId: 'k',
}

function session(ws: WebSocketRoute) {
  const ans = (a: object) => ws.send(JSON.stringify({ type: 'ans', ans: a }))
  ws.send(JSON.stringify({ type: 'ready' }))
  ans({ type: 'ready', role: 'gembit_shirazi', level: 'dba', version: '16.4', session: 's1', via: 'direct', full: false,
    levels: { read: 'argus_read_freya_db', write: 'argus_write_freya_db', owner: 'argus_owner_freya_db', dba: 'argus_dba_freya_db' } })
  ws.onMessage((raw) => {
    const { req } = JSON.parse(String(raw)) as { req: { id: number } }
    ans({ id: req.id, type: 'error', error: 'not answered in this test' })
  })
}

async function routes(page: Page, started: object[]) {
  await page.route(`**/api/v1/databases/${DB}`, (r) => r.fulfill({ json: { database, access: { level: 'dba' } } }))
  await page.route(`**/api/v1/databases/${DB}/ticket`, (r) => r.fulfill({ json: { ticket: 't', level: 'dba', role: 'gembit_shirazi' } }))
  await page.route(`**/api/v1/databases/${DB}/cdc**`, (r) => r.fulfill({ status: 404, json: { error: 'not watched' } }))
  await page.route(`**/api/v1/databases/${DB}/backups/catalog`, (r) => r.fulfill({ json: catalog }))
  await page.route(`**/api/v1/databases/${DB}/backups/objects`, (r) => r.fulfill({ json: objects }))
  await page.route(`**/api/v1/databases/${DB}/backups`, (r) => {
    if (r.request().method() === 'POST') {
      started.push(r.request().postDataJSON())
      return r.fulfill({ json: backup('b3', { state: 'running' }) })
    }
    return r.fulfill({ json: view })
  })
  await page.routeWebSocket('**/api/v1/postgres**', session)
}

const wide = {
  ...view,
  backups: [
    backup('b5', { startedAt: ago(2 * 3600_000), bytes: 608_000_000, sentFrom: 'server', targetId: 't-crm',
      selection: { excludeData: [{ schema: 'public', name: 'audit_log' }] },
      fileName: 'athena_db_part_20270101_172414_with_a_long_tail_nobody_will_wrap.argusdump' }),
    backup('b4', { startedAt: ago(3 * 3600_000), bytes: 600_600_000, destination: 'server', onControl: false, targetId: '', fileName: '' }),
    backup('b3', { state: 'failed', startedAt: ago(20 * 3600_000), bytes: 0, fileName: '', reason: 'before the migration',
      error: "Not enough room on the server's disk to keep a backup of this size." }),
  ],
  targets: [...view.targets, { id: 't-crm', name: 'Backup CRM Mulford', kind: 's3', provider: 'r2', where: 's3://crm-mulford/argus' }],
}

for (const [name, width] of [['wide', 1600], ['desktop', 1280], ['laptop', 1024], ['phone', 390]] as const) {
  test(`the backups list fits its panel: ${name}`, async ({ page }) => {
    await routes(page, [])
    await page.route(`**/api/v1/databases/${DB}/backups`, (r) => r.fulfill({ json: wide }))
    await signIn(page)
    await page.setViewportSize({ width, height: 900 })
    await page.goto(`/databases/${DB}?panel=backups`)
    const table = page.locator('table:has(tr.argus-backup)')
    await expect(table).toBeVisible()
    // The panel scrolls down, never sideways.
    const panel = await page.getByText('Last backup').evaluate((t) => {
      const v = t.closest('.mantine-ScrollArea-viewport')!
      return { scroll: v.scrollWidth, client: v.clientWidth }
    })
    expect(panel.scroll).toBeLessThanOrEqual(panel.client + 1)
    {
      // Nothing scrolls sideways at all, the list included: every action is on screen.
      const box = await table.boundingBox()
      const vbox = await page.getByText('Last backup').evaluate((t) => t.closest('.mantine-ScrollArea-viewport')!.getBoundingClientRect().right)
      expect(box!.x + box!.width).toBeLessThanOrEqual(vbox + 1)
      for (const action of ['Verify', 'Restore', 'Download']) {
        const button = page.getByRole('button', { name: action }).first()
        await button.scrollIntoViewIfNeeded()
        await expect(button).toBeInViewport({ ratio: 1 })
      }
    }
    await page.evaluate(() => window.scrollTo(0, 0))
    await shoot(page, `fit-${name}`)
    if (SHOTS && name === 'wide') {
      await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'dark'))
      await shoot(page, 'fit-wide-dark')
    }
  })
}
