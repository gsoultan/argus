import { useCallback, useEffect, useMemo, useState } from 'react'
import { PartitionsPage, readOnlyWhy } from '~/components/partitions/PartitionsPage'
import { useIndexReport } from '~/components/indexes/SqlIndexes'
import type { AdminPanelProps } from '~/components/DatabaseAdmin'
import type { RunPlan } from '~/components/partitions/PartitionForms'
import { plainError, type PtNote, type PtReport } from '~/lib/partitions/model'
import { withSafety } from '~/lib/partitions/safety'
import type { PtDialect } from '~/lib/partitions/dialect'
import { pgPtDialect, readPgPartitions } from '~/lib/partitions/postgres'
import { myPtDialect, readMyPartitions } from '~/lib/partitions/mysql'
import { msPtDialect, readMsPartitions } from '~/lib/partitions/mssql'
import { chPtDialect, readChPartitions } from '~/lib/partitions/clickhouse'
import { chAdvice, msAdvice, myAdvice, pgAdvice } from '~/lib/partitions/stats'

/*
The Partitions page for the SQL engines. Everything is read with ordinary
recorded statements as the person's own role, so it shows what that role
may see, and the suggestions are read after the list so the list is never
held up by them. Changes run through runSteps: one approval for all of a
change's statements where the database needs one, a ROLLBACK when a
transaction fails part way, and the agent's guard answered only for a
change whose name the person typed.
*/

export type SqlEngine = 'postgres' | 'mysql' | 'mssql' | 'clickhouse'

export interface SqlPartitionsProps extends AdminPanelProps {
  engine: SqlEngine
  /** This database's statement time limit in seconds (its safety settings); 0 or absent is the agent's 60 s. */
  statementLimitS?: number
}

const READ: Record<SqlEngine, (c: AdminPanelProps['collect']) => Promise<PtReport>> = {
  postgres: readPgPartitions, mysql: readMyPartitions, mssql: readMsPartitions, clickhouse: readChPartitions,
}
const ADVICE: Record<SqlEngine, (c: AdminPanelProps['collect']) => Promise<PtNote[]>> = {
  postgres: pgAdvice, mysql: myAdvice, mssql: msAdvice, clickhouse: chAdvice,
}

const BLURB: Record<SqlEngine, string> = {
  postgres: 'Every partitioned table and its partitions, the tables worth partitioning and how, from how each is used. Changes run as your role, are recorded, and a dropped partition goes to Trash.',
  mysql: 'Every partitioned table and its partitions, the tables worth partitioning and how, from how each is used. Changes run as your user and are recorded.',
  mssql: 'Every partitioned table, its partition function and scheme, and the tables worth partitioning and how, from how each is used. Changes run as your user and are recorded.',
  clickhouse: 'Every MergeTree table’s partitions: rows, size and parts, and the tables worth partitioning and by what. Changes run as your user and are recorded.',
}

export function SqlPartitions(p: SqlPartitionsProps) {
  const { report, error, busy, asOf, refresh } = useIndexReport<PtReport>(() => READ[p.engine](p.collect))
  const [advice, setAdvice] = useState<PtNote[] | null>(null)
  useEffect(() => {
    if (!report) return
    let live = true
    ADVICE[p.engine](p.collect).then((a) => { if (live) setAdvice(a) }, () => { if (live) setAdvice([]) })
    return () => { live = false }
  }, [report, p.engine, p.collect])

  const dialect: PtDialect = useMemo(() => withSafety(p.engine === 'postgres' ? pgPtDialect
    : p.engine === 'mysql' ? myPtDialect(!!report?.mariadb)
      : p.engine === 'mssql' ? msPtDialect : chPtDialect, p.statementLimitS || 60), [p.engine, report?.mariadb, p.statementLimitS])

  const run: RunPlan = useCallback(async (plan) => {
    if (!p.runSteps) return 'this session cannot run changes'
    const r = await p.runSteps(plan.steps.map((s) => s.sql), undefined, { guarded: plan.destructive, undo: plan.undo })
    if (r.ok) return null
    const why = plainError(r.error)
    return plan.steps.length > 1 ? `step ${r.at + 1} (${plan.steps[r.at]?.title ?? ''}): ${why}` : why
  }, [p])

  return (
    <PartitionsPage report={report} error={error} busy={busy} asOf={asOf} onRefresh={() => { setAdvice(null); void refresh() }}
      narrow={p.narrow} onBack={p.onBack} blurb={BLURB[p.engine]} dialect={dialect} advice={advice}
      readOnly={p.runSteps ? readOnlyWhy(p.level, p.engine) : 'This session cannot run changes.'}
      needsApproval={!!p.writesNeedApproval} run={run} collect={p.collect} onOpenSql={p.onOpenSql}
      schema={p.engine === 'postgres' ? 'public' : p.engine === 'mssql' ? 'dbo' : undefined} onAskForAccess={p.onAskForAccess} />
  )
}
