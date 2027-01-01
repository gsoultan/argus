import { test, expect, type Page, type WebSocketRoute } from '@playwright/test'

/**
 * Moving a Postgres database between servers with its backups, against
 * e2e/authstub.mjs with the backup calls answered here: a restore onto
 * another server, a download ready for pg_restore, and an uploaded pg_dump
 * file, which asks at once where to restore it.
 */
test.use({ baseURL: 'http://localhost:5511', serviceWorkers: 'block' })

const SHOTS = process.env.ARGUS_SHOTS
const DB = '7f0c4f5e-5d2c-4e57-9b1a-0d5c3c1f0a11'
const OTHER = '3b1c4f5e-5d2c-4e57-9b1a-0d5c3c1f0a22'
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
  await page.waitForTimeout(500) // the open animation, so the picture shows the end state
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

const uploaded = backup('b4', { uploadedName: 'freya_old.dump', onServer: false, startedAt: ago(600_000), bytes: 912_000_000, fileName: undefined, verified: false,
  reason: 'Moving off the old host', note: 'Uploaded from freya_old.dump: pg_dump 16.4 of freya on Postgres 15.8.' })

const servers = [
  { databaseId: OTHER, hostname: 'db-staging', dbname: 'app', port: 5432, label: 'staging', tunnelConnected: true },
  { databaseId: 'x3', hostname: 'db-old', dbname: 'legacy', port: 5433, label: 'production', tunnelConnected: false },
]

const view = {
  backups: [
    uploaded,
    backup('b2', { startedAt: ago(4 * 3600_000), finishedAt: ago(4 * 3600_000 - 120_000), bytes: 610_000_000,
      selection: { excludeData: [{ schema: 'public', name: 'audit_log' }, { schema: 'public', name: 'sessions' }] },
      note: 'Left out foreign keys to tables or rows not in this backup: login_events_session_id_fkey on public.login_events.',
      fileName: 'freya_db_manual_20261230_074012.argusdump' }),
    backup('b1'),
  ],
  running: null, schedule, restores: [{
    id: 'r0', backupId: 'b1', databaseId: DB, mode: 'new', newName: 'freya_db', requestedBy: 'dev@northwind.id', reason: '', state: 'done', stage: '',
    detail: '', error: '', renamedTo: '', keptDropped: false, createdDatabaseId: OTHER, warnings: 0, createdAt: ago(3_000_000), startedAt: ago(3_000_000),
    finishedAt: ago(2_400_000), reportedAt: ago(2_400_000), backupStartedAt: ago(30 * 3600_000), backupBytes: 3_400_000_000, backupReason: '', backupBy: '',
    dbname: 'freya_db', hostname: 'ip-10-0-2-227', targetHostname: 'db-staging', targetDbname: 'app' }], level: 'dba', storage: false, targets, staleAfterS: 120, tests: [], testing: null, lastGood: null,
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
  await page.route(`**/api/v1/databases/${OTHER}/backups/catalog`, (r) => r.fulfill({ json: catalog }))
  await page.route(`**/api/v1/databases/${DB}/restore-targets`, (r) => r.fulfill({ json: servers }))
  await page.route(`**/api/v1/databases/${DB}/backups/upload**`, (r) => {
    started.push({ upload: r.request().url(), bytes: r.request().postDataBuffer()?.length })
    return r.fulfill({ status: 201, json: uploaded })
  })
  await page.route(`**/api/v1/databases/${DB}/backups/*/restore`, (r) => {
    started.push(r.request().postDataJSON())
    return r.fulfill({ status: 202, json: { id: 'r1', state: 'running' } })
  })
  await page.route(`**/api/v1/databases/${DB}/backups`, (r) => {
    if (r.request().method() === 'POST') {
      started.push(r.request().postDataJSON())
      return r.fulfill({ json: backup('b3', { state: 'running' }) })
    }
    return r.fulfill({ json: view })
  })
  await page.routeWebSocket('**/api/v1/postgres**', session)
}

async function dark(page: Page, name: string) {
  if (!SHOTS) return
  await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'dark'))
  await shoot(page, name)
  await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'light'))
}

test('a backup restores onto another server, and downloads ready for pg_restore', async ({ page }) => {
  const started: object[] = []
  await routes(page, started)
  await signIn(page)
  await page.goto(`/databases/${DB}?panel=backups`)
  await expect(page.getByText('Restored into freya_db on db-staging')).toBeVisible()
  await shoot(page, 'list')
  await dark(page, 'list-dark')

  await page.getByRole('button', { name: 'Download' }).last().click()
  await expect(page.getByRole('menuitem', { name: /For pg_restore or pgAdmin/ })).toHaveAttribute('href', /b1\/download\?plain=1$/)
  await shoot(page, 'download')
  await page.keyboard.press('Escape')

  await page.getByRole('button', { name: 'Restore', exact: true }).last().click()
  const dialog = page.getByRole('dialog')
  await dialog.getByRole('combobox', { name: 'Server' }).click()
  await page.getByRole('option', { name: 'db-staging · staging' }).click()
  await expect(dialog.getByText('pg_restore 16 on db-staging can read this backup')).toBeVisible()
  await expect(dialog.getByText('Replace freya_db')).toHaveCount(0)
  await shoot(page, 'restore')
  await dialog.getByRole('button', { name: 'Restore into a new database' }).click()
  await expect.poll(() => started).toEqual([expect.objectContaining({ mode: 'new', newName: 'freya_db', targetDatabaseId: OTHER })])
})

test('a backup kept only on its server downloads from there', async ({ page }) => {
  const asked: string[] = []
  await routes(page, [])
  await page.route(`**/api/v1/databases/${DB}/backups`, (r) => r.fulfill({ json: { ...view, restores: [], backups: [backup('b1', { onControl: false, targetId: undefined, destination: 'server' })] } }))
  await page.route(`**/api/v1/databases/${DB}/backups/b1/download**`, (r) => {
    const q = new URL(r.request().url()).search
    asked.push(q)
    return q === '?check=1' ? r.fulfill({ json: { ready: true } })
      : r.fulfill({ body: 'PGDMP', headers: { 'Content-Type': 'application/octet-stream', 'Content-Disposition': 'attachment; filename="freya_db.dump"' } })
  })
  await signIn(page)
  await page.goto(`/databases/${DB}?panel=backups`)
  await page.getByRole('button', { name: 'Download' }).click()
  await expect(page.getByText('Kept only on ip-10-0-2-227, so it is sent from there.')).toBeVisible()
  await shoot(page, 'download-from-server')
  await dark(page, 'download-from-server-dark')
  const coming = page.waitForEvent('download')
  await page.getByRole('menuitem', { name: /For pg_restore or pgAdmin/ }).click()
  expect((await coming).suggestedFilename()).toBe('freya_db.dump')
  expect(asked).toEqual(['?check=1', '?plain=1'])
})

test('a pg_dump file uploads on a phone, then asks where to restore it', async ({ page }) => {
  const started: object[] = []
  await routes(page, started)
  await signIn(page)
  await page.setViewportSize({ width: 390, height: 844 })
  await page.goto(`/databases/${DB}?panel=backups`)
  await page.getByRole('button', { name: 'Upload', exact: true }).click()
  const dialog = page.getByRole('dialog')
  const file = Buffer.alloc(4096)
  file.set([...'PGDMP'].map((c) => c.charCodeAt(0)))
  file.set([1, 15, 0, 4, 8, 1, 1], 5)
  await page.getByLabel('pg_dump file', { exact: true }).setInputFiles({ name: 'freya_old.dump', mimeType: 'application/octet-stream', buffer: file })
  await dialog.getByLabel('Note (optional)').fill('Moving off the old host')
  await shoot(page, 'upload-phone')
  await dialog.getByRole('button', { name: 'Upload' }).click()
  await expect(page.getByRole('dialog', { name: 'Restore freya_db' })).toBeVisible()
  await shoot(page, 'restore-phone')
  expect(started[0]).toMatchObject({ upload: expect.stringContaining('name=freya_old.dump&reason=Moving+off+the+old+host') })
})
