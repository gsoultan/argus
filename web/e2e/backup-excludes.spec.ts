import { test, expect, type Page, type WebSocketRoute } from '@playwright/test'

/**
 * Excluding tables from a Postgres backup, and naming a backup started by
 * hand, against e2e/authstub.mjs with the backup calls answered here: Back
 * up now with two tables excluded (kept, without rows) and its own file
 * name from the suggestions; the schedule excluding a table; and the list
 * marking a backup with rows excluded.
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

test('Back up now excludes tables, keeping them without rows, under a file name of its own', async ({ page }) => {
  const started: object[] = []
  await routes(page, started)
  await signIn(page)
  await page.goto(`/databases/${DB}?panel=backups`)
  await expect(page.getByText('Rows excluded: 2 tables')).toBeVisible()
  await shoot(page, 'list')

  await page.getByRole('button', { name: 'Back up now' }).click()
  const dialog = page.getByRole('dialog')
  await dialog.getByText('Exclude tables').click()
  const pick = dialog.getByRole('combobox', { name: 'Tables to exclude' })
  for (const t of ['public.audit_log', 'public.sessions']) {
    await pick.click()
    await page.getByRole('option', { name: t }).click()
  }
  await dialog.getByRole('button', { name: '{db}_manual_{YYYYMMDD}_{HHmmss}' }).click()
  await expect(dialog.getByLabel('File name preview')).toContainText(/freya_db_manual_\d{8}_\d{6}\.argusdump/)
  if (SHOTS) {
    await page.setViewportSize({ width: 1400, height: 1500 })
    await shoot(page, 'backup-now')
    await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'dark'))
    await shoot(page, 'backup-now-dark')
    await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'light'))
  }
  await dialog.getByRole('button', { name: 'Back up now, 2 tables without rows' }).click()
  await expect.poll(() => started.length).toBe(1)
  expect(started[0]).toMatchObject({
    selection: { excludeData: [{ schema: 'public', name: 'audit_log' }, { schema: 'public', name: 'sessions' }] },
    namePattern: '{db}_manual_{YYYYMMDD}_{HHmmss}',
  })
})

test('Back up now on a phone', async ({ page }) => {
  await routes(page, [])
  await signIn(page)
  await page.setViewportSize({ width: 390, height: 844 })
  await page.goto(`/databases/${DB}?panel=backups`)
  await page.getByRole('button', { name: 'Back up now' }).click()
  const dialog = page.getByRole('dialog')
  await dialog.getByText('Exclude tables').click()
  await dialog.getByRole('combobox', { name: 'Tables to exclude' }).click()
  await page.getByRole('option', { name: 'public.audit_log' }).click()
  await page.keyboard.press('Escape')
  await expect(dialog.getByText('Back up now, 1 table without rows')).toBeVisible()
  await shoot(page, 'backup-now-phone')
})

// "Exclude tables" was greyed out in the schedule while test restores were
// on. Now it is offered beside them; only "Only what I pick" waits for tests
// to be turned off.
test('The schedule excludes tables with test restores on', async ({ page }) => {
  await routes(page, [])
  const saved: object[] = []
  const weekly = { ...schedule, testEvery: 'weekly', testNextAt: ago(-3 * 86_400_000), verifyAll: true }
  await page.route(`**/api/v1/databases/${DB}/backups`, (r) => r.fulfill({ json: { ...view, schedule: weekly, clock: { zone: 'Asia/Jakarta', offsetS: 25200 } } }))
  await page.route(`**/api/v1/databases/${DB}/backup-schedule`, (r) => {
    saved.push(r.request().postDataJSON())
    return r.fulfill({ json: { ...weekly, ...r.request().postDataJSON() } })
  })
  await signIn(page)
  await page.setViewportSize({ width: 1400, height: 1000 })
  await page.goto(`/databases/${DB}/settings?tab=backups`)
  await expect(page.getByText(/Turn them off to back up only what you pick/)).toBeVisible()
  await page.getByText('Exclude tables', { exact: true }).click()
  const pick = page.getByRole('combobox', { name: 'Tables to exclude' })
  for (const t of ['public.audit_log', 'public.sessions']) {
    await pick.click()
    await page.getByRole('option', { name: t }).click()
  }
  await page.keyboard.press('Escape')
  await expect(page.getByText(/left out of the checks too/)).toBeVisible()
  await expect(page.getByText(/time zone, Asia\/Jakarta, UTC\+7/)).toBeVisible()
  if (SHOTS) {
    const card = (title: string) => page.locator('.argus-section').filter({ has: page.getByRole('heading', { name: title, exact: true }) })
    await card('Schedule').screenshot({ path: `${SHOTS}/schedule-zone.png` })
    await card('What').screenshot({ path: `${SHOTS}/schedule-what.png` })
    await card('Test restores').screenshot({ path: `${SHOTS}/schedule-tests.png` })
    await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'dark'))
    await card('What').screenshot({ path: `${SHOTS}/schedule-what-dark.png` })
    await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'light'))
    await page.setViewportSize({ width: 390, height: 844 })
    await card('What').screenshot({ path: `${SHOTS}/schedule-what-phone.png` })
    await page.setViewportSize({ width: 1400, height: 1000 })
  }
  await page.getByRole('button', { name: 'Save' }).click()
  await expect.poll(() => saved.length).toBe(1)
  expect(saved[0]).toMatchObject({
    testEvery: 'weekly',
    selection: { excludeData: [{ schema: 'public', name: 'audit_log' }, { schema: 'public', name: 'sessions' }] },
  })
})
