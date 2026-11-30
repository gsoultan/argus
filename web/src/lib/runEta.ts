import type { PackageRun, RunTypical } from '~/lib/live'
import { scaledExpect } from '~/lib/eta'

/*
What an update run on a server should take: its own earlier runs of the
same mode first, scaled by how many packages each planned; then the
organization's (PackagesView.typical); otherwise nothing to go by.
*/

const took = (r: PackageRun) => (r.startedAt && r.finishedAt ? Date.parse(r.finishedAt) - Date.parse(r.startedAt) : NaN)

export function runExpect(run: PackageRun, past: readonly PackageRun[], typical?: Partial<Record<PackageRun['mode'], RunTypical>>): number | null {
  const size = run.planned > 0 ? run.planned : undefined
  const own = past
    .filter((p) => p.id !== run.id && p.mode === run.mode && p.state === 'done')
    .map((p) => ({ ms: took(p), size: p.planned > 0 ? p.planned : undefined }))
    .filter((p) => p.ms > 0)
    .slice(0, 5)
  const mine = scaledExpect(own, size)
  if (mine !== null) return mine
  const org = typical?.[run.mode]
  if (!org || org.runs === 0) return null
  return size && org.perPackageMs ? org.perPackageMs * size : org.ms
}
