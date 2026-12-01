import { useCallback, useEffect, useRef, useState } from 'react'
import { IndexesPage } from '~/components/indexes/IndexesPage'
import type { AdminPanelProps } from '~/components/DatabaseAdmin'
import type { IxFocus, IxReport } from '~/lib/indexes/model'
import { readPgIndexes } from '~/lib/indexes/postgres'
import { readMyIndexes } from '~/lib/indexes/mysql'

/*
The Indexes page for Postgres and MySQL: read with ordinary recorded
statements as the person's own role, plus at DBA on MySQL the agent's
mysql.perf for how often each index is read. A fix goes to a query tab.
*/

export interface SqlIndexesProps extends AdminPanelProps {
  engine: 'postgres' | 'mysql'
  focus?: IxFocus | null
}

export function useIndexReport(read: () => Promise<IxReport>) {
  const [report, setReport] = useState<IxReport | null>(null)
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

export function SqlIndexes(p: SqlIndexesProps) {
  const dba = p.level === 'dba'
  const { report, error, busy, asOf, refresh } = useIndexReport(() => p.engine === 'postgres'
    ? readPgIndexes(p.collect)
    : readMyIndexes(p.collect, dba ? p.admin : null))
  return (
    <IndexesPage report={report} error={error} busy={busy} asOf={asOf} onRefresh={() => void refresh()} narrow={p.narrow} onBack={p.onBack}
      focus={p.focus} onOpenFix={p.onOpenSql} fixLabel="Open in Query"
      blurb={p.engine === 'postgres'
        ? 'Every index in this database, table by table: its columns, size, how often it is read, and what to change. Read as your role; a fix opens in a query tab.'
        : 'Every index in this database, table by table: its columns, size and, at DBA, how often it is read. Read as your user; a fix opens in a query tab.'} />
  )
}
