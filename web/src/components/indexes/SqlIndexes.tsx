import { useCallback, useEffect, useRef, useState } from 'react'
import { IndexesPage } from '~/components/indexes/IndexesPage'
import type { AdminPanelProps } from '~/components/DatabaseAdmin'
import type { IxFocus, IxReport } from '~/lib/indexes/model'
import { readPgIndexes } from '~/lib/indexes/postgres'
import { readMyIndexes } from '~/lib/indexes/mysql'
import { pgQualified } from '~/lib/indexes/postgres'
import { COLUMN_SQL, myDialect, msDialect, pgDialect, pickColumns, type IxDialect, type PickColumn } from '~/lib/indexes/statements'
import type { IxChanges } from '~/components/indexes/IndexesPage'
import type { Collect, RunSteps } from '~/components/DatabaseAdmin'
import type { IxTable } from '~/lib/indexes/model'

/*
The Indexes page for Postgres and MySQL: read with ordinary recorded
statements as the person's own role, plus at DBA on MySQL the agent's
mysql.perf for how often each index is read. A fix goes to a query tab.
*/

export interface SqlIndexesProps extends AdminPanelProps {
  engine: 'postgres' | 'mysql'
  focus?: IxFocus | null
}

export function useIndexReport<R = IxReport>(read: () => Promise<R>) {
  const [report, setReport] = useState<R | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)
  const [asOf, setAsOf] = useState<Date | null>(null)
  const alive = useRef(true)
  useEffect(() => { alive.current = true; return () => { alive.current = false } }, [])
  const readRef = useRef(read)
  readRef.current = read
  const refresh = useCallback(async () => {
    setBusy(true)
    try {
      const r = await readRef.current()
      if (!alive.current) return
      setReport(r); setError(null); setAsOf(new Date())
    } catch (e) {
      if (alive.current) setError(e instanceof Error ? e.message : String(e))
    } finally {
      if (alive.current) setBusy(false)
    }
  }, [])
  useEffect(() => { void refresh() }, [refresh])
  return { report, error, busy, asOf, refresh }
}

/** Turns the workspace's step runner into the page's: an error naming the step, or null. */
export function useChanges(engine: 'postgres' | 'mysql' | 'mssql', collect: Collect, runSteps: RunSteps | undefined, needsApproval: boolean): IxChanges | undefined {
  const loadColumns = useCallback(async (t: IxTable): Promise<PickColumn[] | string> => {
    const r = engine === 'postgres' ? await collect(COLUMN_SQL.postgres, 2000, [pgQualified(t.schema, t.name)])
      : engine === 'mysql' ? await collect(COLUMN_SQL.mysql(t.name), 2000)
      : await collect(COLUMN_SQL.mssql(t), 2000)
    return r.error ? `Could not read the columns: ${r.error.error ?? 'refused'}` : pickColumns(r.rows)
  }, [engine, collect])
  if (!runSteps) return undefined
  const dialect: IxDialect = engine === 'postgres' ? pgDialect : engine === 'mysql' ? myDialect : msDialect
  return {
    dialect, loadColumns, needsApproval,
    run: async (steps, cleanup) => {
      const r = await runSteps(steps, cleanup)
      return r.ok ? null : steps.length > 1 ? `step ${r.at + 1}: ${r.error}` : r.error
    },
  }
}

export function SqlIndexes(p: SqlIndexesProps) {
  const changes = useChanges(p.engine, p.collect, p.runSteps, !!p.writesNeedApproval)
  const dba = p.level === 'dba'
  const { report, error, busy, asOf, refresh } = useIndexReport(() => p.engine === 'postgres'
    ? readPgIndexes(p.collect)
    : readMyIndexes(p.collect, dba ? p.admin : null))
  return (
    <IndexesPage report={report} error={error} busy={busy} asOf={asOf} onRefresh={() => void refresh()} narrow={p.narrow} onBack={p.onBack}
      focus={p.focus} onOpenFix={p.onOpenSql} fixLabel="Open in Query" changes={changes}
      blurb={p.engine === 'postgres'
        ? 'Every index in this database, table by table: what it covers, its size, how often it is read, and what to change. Changes run as your role and are recorded.'
        : 'Every index in this database, table by table: its columns, size and, at DBA, how often it is read. Changes run as your user and are recorded.'} />
  )
}
