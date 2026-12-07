import { test, expect, type Page } from '@playwright/test'

/**
 * A server's Disks tab, What uses space, against e2e/authstub.mjs with the
 * disk space and log calls answered here: folders a level at a time, what
 * grew since a week ago, the largest files with what to do about each, and
 * space a deleted file still holds.
 */
test.use({ baseURL: 'http://localhost:5511', serviceWorkers: 'block' })

const SHOTS = process.env.ARGUS_SHOTS
const GB = 1024 ** 3
const MB = 1024 ** 2
const DAY = 24 * 3600_000
const ago = (ms: number) => new Date(Date.now() - ms).toISOString()

async function signIn(page: Page) {
  await page.goto('/')
  await page.getByLabel(/^email$/i).fill('dev@northwind.id')
  await page.getByLabel(/^password$/i).fill('stub-password')
  await page.getByRole('button', { name: /^sign in$/i }).click()
  await expect(page.getByText('Dev Admin')).toBeVisible()
}

const dir = (path: string, bytes: number, items: number, kind?: string) => ({ path, bytes, items, files: items * 40, kind })

function view() {
  const scanned = ago(4 * 60_000)
  return {
    hostname: 'closed-healthy', enrolled: true, reported: true, supported: true, scanning: false, scanAsked: false,
    runs: [] as unknown[], needsApproval: false, confirm: 'closed-healthy',
    report: {
      scanned_at: scanned, took_ms: 38_000,
      filesystems: [{
        mount: '/', fs: 'ext4', total: 40 * GB, used: 35 * GB, avail: 5 * GB, counted: 32.7 * GB, files: 218_402, folders: 21_377,
        skipped: ['/boot', '/data', '/proc', '/sys'],
        dirs: [
          dir('/', 32.7 * GB, 22), dir('/var', 21 * GB, 14), dir('/home', 6.8 * GB, 3), dir('/usr', 4.1 * GB, 10),
          dir('/var/lib', 14.2 * GB, 41), dir('/var/log', 5.6 * GB, 30, 'log'), dir('/var/cache', 0.9 * GB, 9),
          dir('/var/lib/docker', 9.8 * GB, 12, 'container'), dir('/var/lib/postgresql', 4.1 * GB, 1, 'database'),
          dir('/var/lib/snapd', 0.2 * GB, 8, 'packages'), dir('/var/lib/apt', 71 * MB, 4),
          dir('/home/deploy', 6.7 * GB, 9), dir('/var/log/nginx', 3.4 * GB, 12, 'log'), dir('/var/log/journal', 1.9 * GB, 2, 'log'),
        ],
        largest: [
          { path: '/var/log/nginx/access.log', bytes: 3.1 * GB, modified: ago(60_000), kind: 'log' },
          { path: '/home/deploy/backup-2026-11-02.sql.gz', bytes: 2.4 * GB, modified: ago(34 * DAY), kind: 'archive' },
          { path: '/swap.img', bytes: 2 * GB, modified: ago(90 * DAY), kind: 'swap' },
          { path: '/var/lib/docker/overlay2/9f3c1e0d2b7a/diff/srv/app.tar', bytes: 1.8 * GB, modified: ago(12 * DAY), kind: 'container' },
          { path: '/home/deploy/app/core.48211', bytes: 0.9 * GB, modified: ago(6 * DAY), kind: 'dump' },
          { path: '/var/lib/postgresql/17/main/base/16384/2619', bytes: 0.8 * GB, modified: ago(60_000), kind: 'database' },
          { path: '/home/deploy/media/promo-final-v3.mp4', bytes: 0.6 * GB, modified: ago(48 * DAY) },
        ],
      }, {
        mount: '/data', fs: 'xfs', total: 200 * GB, used: 61 * GB, avail: 139 * GB, counted: 60.8 * GB, files: 1204, folders: 88,
        dirs: [dir('/data', 60.8 * GB, 2), dir('/data/uploads', 60.7 * GB, 1180)],
        largest: [{ path: '/data/uploads/2026/archive.zip', bytes: 4.2 * GB, modified: ago(90 * DAY), kind: 'archive' }],
      }],
    },
    before: {
      '/': { scannedAt: ago(7 * DAY + 4 * 60_000), used: 31.8 * GB,
        dirs: { '/': 29.5 * GB, '/var': 17.9 * GB, '/home': 6.7 * GB, '/usr': 4.1 * GB, '/var/lib': 11.3 * GB, '/var/log': 5.4 * GB,
          '/var/cache': 0.9 * GB, '/var/lib/docker': 7.2 * GB, '/var/lib/postgresql': 3.8 * GB, '/var/lib/snapd': 0.2 * GB } },
    },
  }
}

function logs() {
  return {
    hostname: 'closed-healthy', enrolled: true, reported: true, supported: true, reason: '', scanning: false, scanAsked: false,
    report: {
      scanned_at: ago(30 * 60_000), os: 'linux', supported: true, disks: [], items: [], protected: [], active_over: GB, utc_offset_minutes: 420,
      open: [{ pid: 812, fd: 7, process: 'nginx', unit: 'nginx.service', path: '/var/log/nginx/access.log.1', bytes: 2.3 * GB }],
    },
    previews: [], runs: [], confirm: 'closed-healthy',
    rule: { id: 'r', position: 0, tag: '', mode: 'off', percent: 90, keepDays: 14, needsApproval: false, activeOverMb: 0,
      activeKeepMb: 100, dumps: false, windowDays: [], windowStartMinute: 0, windowMinutes: 0 },
  }
}

async function stub(page: Page) {
  await page.route('**/api/v1/assets/*/disk-space', (r) => r.fulfill({ json: view() }))
  await page.route('**/api/v1/assets/*/logs', (r) => r.fulfill({ json: logs() }))
}

test('What uses space shows the folders a level at a time, the largest files, and what grew', async ({ page }) => {
  await stub(page)
  await signIn(page)
  await page.goto('/assets/a-closed-healthy?tab=disks')
  await page.getByText('What uses space').click()
  await expect(page.getByText('Folders by size')).toBeVisible()
  await expect(page.getByText('+3.2 GB')).toBeVisible()
  await expect(page.getByText(/full in about 11 days/)).toBeVisible()
  await expect(page.getByText(/2\.3 GB is used by files that were deleted/)).toBeVisible()
  await expect(page.getByText('Swap in use · kept')).toBeVisible()

  // Into /var, then /var/lib: the path above the list follows.
  await page.getByRole('button', { name: 'Open /var', exact: true }).click()
  await page.getByRole('button', { name: 'Open /var/lib', exact: true }).click()
  await expect(page.getByText('docker', { exact: true })).toBeVisible()
  await expect(page.getByText('+2.6 GB')).toBeVisible()
  await expect(page.getByText('Containers · prune images instead').first()).toBeVisible()
  if (SHOTS) {
    await page.screenshot({ path: `${SHOTS}/space.png`, fullPage: true })
    await page.emulateMedia({ colorScheme: 'dark' })
    await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'dark'))
    await page.screenshot({ path: `${SHOTS}/space-dark.png`, fullPage: true })
    await page.evaluate(() => document.documentElement.setAttribute('data-mantine-color-scheme', 'light'))
    await page.setViewportSize({ width: 390, height: 844 })
    await page.screenshot({ path: `${SHOTS}/space-phone.png`, fullPage: true })
    await page.setViewportSize({ width: 1440, height: 900 })
  }

  // Back up by the path, and over to another filesystem.
  await page.getByRole('button', { name: '/', exact: true }).click()
  await expect(page.getByText('home', { exact: true })).toBeVisible()
  await page.getByRole('combobox', { name: 'Filesystem' }).click()
  await page.getByRole('option', { name: /^\/data/ }).click()
  await expect(page.getByText('uploads', { exact: true })).toBeVisible()
  await expect(page.getByText('compared once there is an earlier scan')).toBeVisible()

  // The deleted-but-open callout leads to the Logs tab, where it is freed.
  await page.getByRole('combobox', { name: 'Filesystem' }).click()
  await page.getByRole('option', { name: /^\/ ·/ }).click()
  await page.getByRole('button', { name: 'Free it in Logs' }).click()
  await expect(page).toHaveURL(/tab=logs/)
})

test('before the first walk, it says when one comes and offers to scan now', async ({ page }) => {
  await page.route('**/api/v1/assets/*/disk-space', (r) => r.fulfill({ json: { ...view(), report: null, before: {} } }))
  await page.route('**/api/v1/assets/*/logs', (r) => r.fulfill({ json: logs() }))
  let asked = 0
  await page.route('**/api/v1/assets/*/disk-space/scan', (r) => { asked++; return r.fulfill({ status: 202, json: { scanId: 's1' } }) })
  await signIn(page)
  await page.goto('/assets/a-closed-healthy?tab=disks')
  await page.getByText('What uses space').click()
  await expect(page.getByText(/has not walked its disks yet/)).toBeVisible()
  await page.getByRole('button', { name: 'Scan now' }).click()
  await expect.poll(() => asked).toBe(1)
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/space-first.png` })
})

test('Delete selected reviews the files, asks for the server name, and shows the deletion until it ends', async ({ page }) => {
  let v = { ...view(), needsApproval: true }
  await page.route('**/api/v1/assets/*/disk-space', (r) => r.fulfill({ json: v }))
  await page.route('**/api/v1/assets/*/logs', (r) => r.fulfill({ json: logs() }))
  let asked: { mount: string; paths: string[]; confirm: string } | null = null
  await page.route('**/api/v1/assets/*/disk-space/delete', async (r) => {
    asked = r.request().postDataJSON()
    const files = v.report.filesystems[0]!.largest.filter((f) => asked!.paths.includes(f.path))
    const run = {
      id: 'run-1', assetHostname: 'closed-healthy', state: 'awaiting_approval', mount: '/', files, plannedBytes: 3.3 * GB,
      summary: 'delete 2 files on /, 3.3 GB', requestedBy: 'someone@northwind.id', requestedAt: ago(60_000), decidedBy: null,
      sentAt: null, finishedAt: null, message: '', freed: 0, removed: [], skipped: [],
    }
    v = { ...v, runs: [run, {
      ...run, id: 'run-0', state: 'done', summary: 'delete 1 file on /, 0.6 GB', requestedAt: ago(3 * DAY), finishedAt: ago(3 * DAY),
      freed: 0.6 * GB, decidedBy: 'second@northwind.id',
      removed: [{ path: '/home/deploy/old-release.tar', bytes: 0.6 * GB }],
      skipped: [{ path: '/home/deploy/app/core.1', why: 'it changed since the scan' }],
    }] }
    return r.fulfill({ status: 202, json: run })
  })
  await signIn(page)
  await page.goto('/assets/a-closed-healthy?tab=disks')
  await page.getByText('What uses space').click()

  // Files a service needs have no box; a log, swap or database file stays.
  await expect(page.getByRole('checkbox', { name: 'Select /swap.img' })).toHaveCount(0)
  await expect(page.getByRole('checkbox', { name: 'Select /var/log/nginx/access.log' })).toHaveCount(0)
  await page.getByRole('checkbox', { name: 'Select /home/deploy/backup-2026-11-02.sql.gz' }).check()
  await page.getByRole('checkbox', { name: 'Select /home/deploy/app/core.48211' }).check()
  await page.getByRole('button', { name: 'Delete 2 selected…' }).click()

  const dialog = page.getByRole('dialog')
  await expect(dialog.getByText('Delete 2 files from closed-healthy?')).toBeVisible()
  await expect(dialog.getByText(/88% → 80% used/)).toBeVisible()
  await expect(dialog.getByText(/another admin approves before anything is deleted/)).toBeVisible()
  const go = dialog.getByRole('button', { name: 'Ask to delete 2 files' })
  await expect(go).toBeDisabled()
  await dialog.getByLabel(/to confirm/).fill('closed-healthy')
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/space-delete.png` })
  await go.click()
  await expect.poll(() => asked?.paths.length).toBe(2)
  expect(asked!.confirm).toBe('closed-healthy')
  expect(asked!.mount).toBe('/')

  // The deletion waits on the page, and the last one shows what it left.
  await expect(page.getByText('Deleting files')).toBeVisible()
  await expect(page.locator('#root').getByText('Waiting for approval')).toBeVisible()
  await expect(page.getByRole('button', { name: 'Approve' })).toBeVisible()
  await page.getByText('delete 1 file on /, 0.6 GB').click()
  await expect(page.getByText(/it changed since the scan/)).toBeVisible()
  if (SHOTS) {
    await page.getByText('Recent deletions').scrollIntoViewIfNeeded()
    await page.screenshot({ path: `${SHOTS}/space-deletion.png` })
  }
})
