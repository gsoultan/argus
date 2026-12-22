import { test, expect, type Page, type WebSocketRoute } from '@playwright/test'

/**
 * Postgres out of connections, in the database workspace: the session that
 * the agent opened without a connection of its own (SQLSTATE 53300) lands on
 * Connections, which lists who holds the slots, ends the ones picked, and
 * offers to keep slots for Argus; and a session refused for want of a slot
 * says so, instead of sending the person to pg_hba.conf. The control plane
 * and the agent are answered here, the session over a routed WebSocket.
 */
test.use({ baseURL: 'http://localhost:5511', serviceWorkers: 'block' })

const SHOTS = process.env.ARGUS_SHOTS
const DB = '7f0c4f5e-5d2c-4e57-9b1a-0d5c3c1f0a11'

async function signIn(page: Page) {
  await page.goto('/')
  await page.getByLabel(/^email$/i).fill('dev@northwind.id')
  await page.getByLabel(/^password$/i).fill('stub-password')
  await page.getByRole('button', { name: /^sign in$/i }).click()
  await expect(page.getByText('Dev Admin')).toBeVisible()
}

const database = {
  id: DB, assetId: 'a-closed-healthy', hostname: 'ip-10-0-2-227', engine: 'postgres', host: '127.0.0.1', port: 5432,
  poolerHost: '', poolerPort: 0, dbname: 'freya_db', adminUser: 'postgres', label: 'production', policy: {},
  createdBy: 'dev@northwind.id', createdAt: '2026-11-01T00:00:00Z', tunnelConnected: true,
}

function backends() {
  const out = []
  let pid = 20_000
  for (let i = 0; i < 61; i++) out.push({ key: `${++pid}@17349000${i}`, pid, role: 'freya_api', app: 'freya-api', database: 'freya_db', client: '10.0.3.14', state: 'idle', stateS: 3600 + i * 120, ageS: 86_400 })
  for (let i = 0; i < 6; i++) out.push({ key: `${++pid}@17349100${i}`, pid, role: 'freya_api', app: 'freya-api', database: 'freya_db', client: '10.0.3.14', state: 'idle in transaction', stateS: 900 + i * 60, ageS: 7200 })
  for (let i = 0; i < 24; i++) out.push({ key: `${++pid}@17349200${i}`, pid, role: 'freya_worker', app: 'sidekiq', database: 'freya_db', client: '10.0.3.22', state: i < 8 ? 'active' : 'idle', stateS: i * 7, ageS: 3600 })
  for (let i = 0; i < 6; i++) out.push({ key: `${++pid}@17349300${i}`, pid, role: 'metabase', app: 'Metabase v0.50', database: 'freya_db', client: '10.0.5.3', state: 'idle', stateS: 240 + i, ageS: 9000 })
  out.push({ key: `${++pid}@173494000`, pid, role: 'postgres', app: 'psql', database: 'postgres', client: 'socket', state: 'idle', stateS: 30, ageS: 30, superuser: true })
  return out
}

function conns(bs = backends(), extra = {}) {
  return { versionNum: 160004, max: 100, superuserReserved: 3, reserved: 0, inUse: bs.length, argusReserved: false, reservedNext: 0,
    backends: bs, service: 'postgresql@16-main.service', pid: 812, ...extra }
}

/** The database session: ready, then answers to the connection operations only. */
function session(full: boolean, seen: string[]) {
  let now = backends()
  return (ws: WebSocketRoute) => {
    const ans = (a: object) => ws.send(JSON.stringify({ type: 'ans', ans: a }))
    ws.send(JSON.stringify({ type: 'ready' }))
    ans({ type: 'ready', role: 'gembit_shirazi', level: 'dba', version: '16.4', session: 's1', via: 'direct', full,
      levels: { read: 'argus_read_freya_db', write: 'argus_write_freya_db', owner: 'argus_owner_freya_db', dba: 'argus_dba_freya_db' } })
    ws.onMessage((raw) => {
      const { req } = JSON.parse(String(raw)) as { req: { id: number; op: string; admin?: { kind: string; preview?: boolean; restart?: boolean; conns?: { keys?: string[]; reserve?: number } } } }
      const k = req.admin?.kind
      if (req.op !== 'admin' || !k?.startsWith('connections')) {
        if (full) ans({ id: req.id, type: 'error', code: '53300', error: 'Postgres on this server has no connections left, so this session opened for Connections only' })
        else ans({ id: req.id, type: 'error', error: 'not answered in this test' })
        return
      }
      seen.push(`${k}${req.admin?.preview ? ' preview' : ''}`)
      if (k === 'connections.end' && !req.admin?.preview) {
        const gone = new Set(req.admin?.conns?.keys)
        now = now.filter((b) => !gone.has(b.key))
        ans({ id: req.id, type: 'admin', admin: { ...conns(now), ended: gone.size }, tag: 'END CONNECTIONS' })
        return
      }
      if (k === 'connections.reserve') {
        const n = req.admin?.conns?.reserve ?? 0
        const sql = `ALTER SYSTEM SET reserved_connections = '${n}';\nGRANT pg_use_reserved_connections TO argus_people;\nSELECT pg_reload_conf()${req.admin?.restart ? ';\nRESTART POSTGRES' : ''}`
        ans({ id: req.id, type: 'admin', admin: { ...conns(now), sql } })
        return
      }
      ans({ id: req.id, type: 'admin', admin: conns(now) })
    })
  }
}

async function routes(page: Page) {
  await page.route(`**/api/v1/databases/${DB}`, (r) => r.fulfill({ json: { database, access: { level: 'dba' } } }))
  await page.route(`**/api/v1/databases/${DB}/ticket`, (r) => r.fulfill({ json: { ticket: 't', level: 'dba', role: 'gembit_shirazi' } }))
  await page.route(`**/api/v1/databases/${DB}/cdc**`, (r) => r.fulfill({ status: 404, json: { error: 'not watched' } }))
}

test('a DBA on a full server lands on Connections and ends what holds the slots', async ({ page }) => {
  const seen: string[] = []
  await routes(page)
  await page.routeWebSocket('**/api/v1/postgres**', session(true, seen))
  await signIn(page)
  await page.goto(`/databases/${DB}`)
  await expect(page.getByText('Postgres is out of connections', { exact: true })).toBeVisible()
  await expect(page.getByText('97 of 97 connections taken')).toBeVisible()
  await expect(page.getByText('Keep a few slots for Argus')).toBeVisible()
  // The superuser's psql is listed and cannot be picked.
  await expect(page.getByRole('checkbox', { name: /End connection 20098/ })).toBeDisabled()

  await page.getByRole('button', { name: /Idle 10 min or more/ }).click()
  await expect(page.getByRole('button', { name: 'End 67 connections' })).toBeVisible()
  if (SHOTS) {
    await page.setViewportSize({ width: 1440, height: 1000 })
    await page.screenshot({ path: `${SHOTS}/full-session.png` })
  }
  await page.getByRole('button', { name: 'End 67 connections' }).click()
  await expect(page.getByText('31 of 97 connections taken')).toBeVisible()
  expect(seen).toContain('connections.end')

  await page.getByRole('button', { name: 'Keep slots' }).click()
  await page.getByLabel('Leave it for the next restart').check()
  await expect(page.getByText('GRANT pg_use_reserved_connections TO argus_people')).toBeVisible()
  if (SHOTS) {
    await page.screenshot({ path: `${SHOTS}/keep-slots.png` })
    await page.emulateMedia({ colorScheme: 'dark' })
    await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'dark'))
    await page.screenshot({ path: `${SHOTS}/keep-slots-dark.png` })
    await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'light'))
    await page.setViewportSize({ width: 390, height: 844 })
    await page.screenshot({ path: `${SHOTS}/full-session-phone.png`, fullPage: false })
  }
})

test('a session refused for want of a slot is not blamed on pg_hba.conf', async ({ page }) => {
  await routes(page)
  await page.routeWebSocket('**/api/v1/postgres**', (ws) => {
    ws.send(JSON.stringify({ type: 'error', data: 'the agent on ip-10-0-2-227 refused the session: Postgres on this server has no connections left for gembit_shirazi (SQLSTATE 53300): every slot it allows is taken, and the last few are kept for superusers.' }))
  })
  await signIn(page)
  await page.goto(`/databases/${DB}`)
  await expect(page.getByText(/This is not pg_hba.conf: the server has no connections left/)).toBeVisible()
  if (SHOTS) {
    await page.setViewportSize({ width: 1440, height: 700 })
    await page.screenshot({ path: `${SHOTS}/refused.png` })
  }
})
