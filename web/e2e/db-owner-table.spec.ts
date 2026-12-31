import { test, expect, type Page, type WebSocketRoute } from '@playwright/test'

/**
 * A DBA makes a table and changes a table's owner from the schema tree,
 * without typing SQL: New table is a button in plain sight, and Change
 * owner… is in the table's menu. The control plane is answered here, the
 * session over a routed WebSocket.
 */
test.use({ baseURL: 'http://localhost:5511', serviceWorkers: 'block' })

const SHOTS = process.env.ARGUS_SHOTS
const DB = '7f0c4f5e-5d2c-4e57-9b1a-0d5c3c1f0a12'

async function signIn(page: Page) {
  await page.goto('/')
  await page.getByLabel(/^email$/i).fill('dev@northwind.id')
  await page.getByLabel(/^password$/i).fill('stub-password')
  await page.getByRole('button', { name: /^sign in$/i }).click()
  await expect(page.getByText('Dev Admin')).toBeVisible()
}

const database = {
  id: DB, assetId: 'a-closed-healthy', hostname: 'ip-10-0-2-227', engine: 'postgres', host: '127.0.0.1', port: 5432,
  poolerHost: '', poolerPort: 0, dbname: 'shop_db', adminUser: 'postgres', label: 'production', policy: {},
  createdBy: 'dev@northwind.id', createdAt: '2026-11-01T00:00:00Z', tunnelConnected: true,
}

/** Rows as the agent sends them: the request id, then each cell's length and bytes. */
function batch(id: number, rows: string[][]): Buffer {
  const out: number[] = [(id >>> 24) & 255, (id >>> 16) & 255, (id >>> 8) & 255, id & 255]
  for (const c of rows.flat()) {
    const b = Buffer.from(c)
    let v = b.length * 2 + 1
    while (v >= 0x80) { out.push((v & 0x7f) | 0x80); v = Math.floor(v / 128) }
    out.push(v, ...b)
  }
  return Buffer.from(out)
}

function session(ws: WebSocketRoute) {
  const ans = (a: object) => ws.send(JSON.stringify({ type: 'ans', ans: a }))
  ws.send(JSON.stringify({ type: 'ready' }))
  ans({ id: 0, type: 'ready', role: 'gembit_shirazi', level: 'dba', version: '16.4', session: 's1', via: 'direct',
    levels: { read: 'argus_read_shop_db', write: 'argus_write_shop_db', owner: 'argus_owner_shop_db', dba: 'argus_dba_shop_db' } })
  ws.onMessage((raw) => {
    const { req } = JSON.parse(String(raw)) as { req: { id: number; op: string; kind?: string; schema?: string; sql?: string } }
    if (req.op === 'schema') {
      const objects = req.kind === 'schemas'
        ? [{ name: 'public', kind: 'schema', detail: 'pg_database_owner', count: 3 }, { name: 'shop', kind: 'schema', detail: 'shop_app', count: 12 }]
        : req.kind === 'objects'
          ? [{ name: 'customers', kind: 'table', owner: 'shop_app', count: 48_210 }, { name: 'orders', kind: 'table', owner: 'shop_app', count: 912_400 },
              { name: 'refunds', kind: 'table', owner: 'argus_dba_shop_db', count: 310 }]
          : []
      ans({ id: req.id, type: 'schema', objects })
      return
    }
    const rows = req.sql?.includes('pg_database_owner') ? [['public', 'shop_app', 'true'], ['shop', 'shop_app', 'true']]
      : req.sql?.includes('rolcanlogin') ? [['billing_app', 'true'], ['shop_app', 'true'], ['reporting', 'false']] : null
    if (!rows) { ans({ id: req.id, type: 'error', error: 'not answered in this test' }); return }
    ans({ id: req.id, type: 'cols', cols: rows[0]!.map((_, i) => ({ name: `c${i}`, type: 'text' })) })
    ws.send(batch(req.id, rows))
    ans({ id: req.id, type: 'done', tag: `SELECT ${rows.length}` })
  })
}

async function routes(page: Page, asked: { sql: string; check: boolean }[]) {
  await page.route(`**/api/v1/databases/${DB}`, (r) => r.fulfill({ json: { database, access: { level: 'dba' } } }))
  await page.route(`**/api/v1/databases/${DB}/ticket`, (r) => r.fulfill({ json: { ticket: 't', level: 'dba', role: 'gembit_shirazi' } }))
  await page.route(`**/api/v1/databases/${DB}/cdc**`, (r) => r.fulfill({ status: 404, json: { error: 'not watched' } }))
  await page.route(`**/api/v1/databases/${DB}/maintenance/runs`, (r) => {
    const b = r.request().postDataJSON() as { check?: boolean; options: { sql: string } }
    asked.push({ sql: b.options.sql, check: Boolean(b.check) })
    const statement = b.options.sql.replace(/;$/, '')
    const to = /OWNER TO (\S+)$/.exec(statement)?.[1]
    const target = to ? { object: 'relation', schema: 'public', table: 'refunds' } : { object: 'schema', schema: 'shop' }
    return b.check
      ? r.fulfill({ json: { statement, target, weight: 'locks', waits: true, handsTo: to } })
      : r.fulfill({ status: 202, json: { id: 'r1', databaseId: DB, kind: 'pg.as_owner', target, statement, weight: 'locks', state: 'waiting', requestedBy: 'dev@northwind.id', cleanedUp: [], createdAt: '', updatedAt: '' } })
  })
}

test('a DBA makes a table and hands one over from the tree', async ({ page }) => {
  const asked: { sql: string; check: boolean }[] = []
  await page.setViewportSize({ width: 1440, height: 900 })
  await routes(page, asked)
  await page.routeWebSocket('**/api/v1/postgres**', session)
  await signIn(page)
  await page.goto(`/databases/${DB}`)

  // In plain sight, not on hover.
  await expect(page.getByRole('button', { name: 'New schema', exact: true })).toBeVisible()
  await page.getByRole('button', { name: 'New table', exact: true }).click()
  const designer = page.getByRole('dialog', { name: 'New table in public' })
  await designer.getByLabel('Schema', { exact: true }).click()
  await page.getByRole('option', { name: 'shop', exact: true }).click()
  await page.getByLabel('Table name').fill('invoices')
  const dialog = page.getByRole('dialog', { name: 'New table in shop' })
  await expect(dialog.getByRole('button', { name: 'Open in a new tab' })).toBeEnabled()
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/new-table.png` })
  await dialog.getByRole('radio', { name: /The schema’s owner/ }).check()
  await dialog.getByRole('button', { name: 'Ask Argus to make it…' }).click()
  await page.getByRole('button', { name: 'Send for approval' }).click()
  await expect(page.getByText('Sent to approvers')).toBeVisible()
  expect(asked.map((a) => a.check)).toEqual([true, false])
  expect(asked[1]!.sql).toMatch(/^CREATE TABLE shop\.invoices \(/)

  await page.getByText('refunds', { exact: true }).hover()
  await page.getByRole('button', { name: 'Generate for refunds' }).click()
  await expect(page.getByRole('menuitem', { name: 'Indexes, new index…' })).toBeVisible()
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/table-menu.png`, animations: 'disabled' })
  await page.getByRole('menuitem', { name: 'Change owner…' }).click()
  await page.getByRole('combobox', { name: 'New owner' }).click()
  await page.getByRole('option', { name: 'shop_app (signs in)' }).click()
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/change-owner.png` })
  await page.getByRole('button', { name: 'Continue' }).click()
  await expect(page.getByTestId('as-owner-handover')).toContainText('hands public.refunds to shop_app')
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/change-owner-approval.png` })
  await page.getByRole('button', { name: 'Send for approval' }).click()
  await expect.poll(() => asked.at(-1)).toEqual({ sql: 'ALTER TABLE public.refunds OWNER TO shop_app;', check: false })
})
