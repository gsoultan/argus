import { test, expect, type Page } from '@playwright/test'

/**
 * Removing an application from What runs here: PostgreSQL, PgBouncer and
 * Memcached each get Remove…, which previews the removal on the server and
 * asks whether to keep or delete the data, and which databases in Argus stop
 * working. Against e2e/authstub.mjs with the software calls answered here.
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

const local = (port: number) => ({ address: '127.0.0.1', port, localOnly: true })
const apps = {
  reported: true, checkedAt: ago(9 * 60_000), sources: ['systemd', 'dpkg'],
  applications: [
    { kind: 'memcached', name: 'Memcached', version: '1.6.14', running: true, listen: [local(11211)], process: 'memcached',
      unit: 'memcached.service', package: 'memcached', container: '', image: '', evidence: ['service', 'package'] },
    { kind: 'pgbouncer', name: 'PgBouncer', version: '1.23.1', running: true, listen: [local(6432)], process: 'pgbouncer',
      unit: 'pgbouncer.service', package: 'pgbouncer', container: '', image: '', evidence: ['service', 'package'] },
    { kind: 'postgres', name: 'PostgreSQL', version: '16.3-1.pgdg22.04+1', running: true, listen: [local(5432)], process: 'postgres',
      unit: 'postgresql@16-main.service', package: 'postgresql-16', container: '', image: '', evidence: ['service', 'package'] },
  ],
  listeners: [], containers: [], services: ['memcached.service', 'pgbouncer.service', 'postgresql@16-main.service'],
}

const dependents = [
  { id: 'd1', name: 'orders', engine: 'postgres', port: 5432, why: 'PostgreSQL on port 5432', backups: 0 },
  { id: 'd2', name: 'billing', engine: 'postgres', port: 5432, why: 'PostgreSQL on port 5432', backups: 0 },
]

function preview(deleteData: boolean) {
  return {
    id: deleteData ? 'p2' : 'p1', assetId: 'a-closed-healthy', action: 'remove', items: [{ name: 'postgresql-16', label: 'PostgreSQL' }],
    purge: deleteData, deleteData, startServices: false, needsApproval: deleteData, createdBy: 'dev@northwind.id',
    createdAt: ago(2_000), expiresAt: new Date(Date.now() + 15 * 60_000).toISOString(), dependents,
    result: {
      action: 'remove', purge: deleteData, delete_data: deleteData, keeps_data: true, purge_allowed: deleteData,
      changes: [
        { kind: 'remove', name: 'postgresql-16', from: '16.3-1.pgdg22.04+1', asked: true },
        { kind: 'remove', name: 'postgresql', from: '16+257.pgdg22.04+1' },
        { kind: 'remove', name: 'postgresql-contrib', from: '16+257.pgdg22.04+1' },
      ],
      disk_kb: -61_440, services: ['postgresql@16-main.service'],
      warnings: ['postgresql@16-main.service is running; it stops.'],
      data_dirs: [
        { path: '/etc/postgresql/16', package: 'postgresql-16', size_kb: 64 },
        { path: '/var/lib/postgresql/16', package: 'postgresql-16', size_kb: 2_457_600 },
      ],
      hash: 'h',
    },
  }
}

async function stub(page: Page) {
  const asked: unknown[] = []
  await page.route('**/api/v1/assets/*/applications', (r) => r.fulfill({ json: apps }))
  await page.route('**/api/v1/databases?asset=*', (r) => r.fulfill({ json: { databases: [] } }))
  await page.route('**/api/v1/assets/*/software/preview', async (r) => {
    const body = r.request().postDataJSON()
    asked.push(body)
    await r.fulfill({ json: preview(Boolean(body.deleteData)) })
  })
  await page.route('**/api/v1/assets/*/software/runs', async (r) => {
    if (r.request().method() === 'POST') {
      asked.push(r.request().postDataJSON())
      return r.fulfill({ status: 202, json: { id: 'r1', state: 'awaiting_approval', mode: 'remove' } })
    }
    return r.fulfill({ json: { runs: [], needsApproval: false } })
  })
  return asked
}

test('PostgreSQL is removed from What runs here, keeping or deleting its data', async ({ page }) => {
  const asked = await stub(page)
  await signIn(page)
  await page.goto('/assets/a-closed-healthy?tab=apps')
  await expect(page.getByText('PostgreSQL', { exact: true })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Remove PostgreSQL' })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Remove Memcached' })).toBeVisible()
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/01-apps.png` })

  await page.getByRole('button', { name: 'Remove PostgreSQL' }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByText('Keep its data')).toBeVisible()
  await expect(dialog.getByText('2 databases in Argus use this')).toBeVisible()
  if (SHOTS) await dialog.screenshot({ path: `${SHOTS}/02-keep-data.png` })

  await dialog.getByText('Delete its data too').click()
  await expect(dialog.getByRole('button', { name: 'Ask to remove' })).toBeVisible()
  await dialog.getByLabel('Type the server name to confirm').fill('closed-healthy')
  await expect(dialog.getByRole('button', { name: 'Ask to remove' })).toBeDisabled()
  await dialog.getByLabel(/I understand the data is deleted for good/).check()
  if (SHOTS) await dialog.screenshot({ path: `${SHOTS}/03-delete-data.png` })
  await dialog.getByRole('button', { name: 'Ask to remove' }).click()
  await expect(dialog).toBeHidden()
  expect(asked).toContainEqual({ action: 'remove', items: [{ name: 'postgresql-16', label: 'PostgreSQL' }], deleteData: true })
  expect(asked).toContainEqual({ previewId: 'p2', retireDatabases: ['d1', 'd2'] })
})

test('the removal confirmation fits a phone and reads in the dark', async ({ page }) => {
  await stub(page)
  await signIn(page)
  await page.emulateMedia({ colorScheme: 'dark' })
  await page.goto('/assets/a-closed-healthy?tab=apps')
  await page.getByRole('button', { name: 'Remove PostgreSQL' }).click()
  await expect(page.getByRole('dialog').getByText('Keep its data')).toBeVisible()
  if (SHOTS) await page.getByRole('dialog').screenshot({ path: `${SHOTS}/04-dark.png` })
  await page.setViewportSize({ width: 390, height: 844 })
  await expect(page.getByRole('dialog').getByText('Delete its data too')).toBeVisible()
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/05-phone.png` })
})
