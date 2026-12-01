import { Box, Modal } from '@mantine/core'
import { IndexesPage } from '~/components/indexes/IndexesPage'
import { useIndexReport } from '~/components/indexes/SqlIndexes'
import type { StoreSession } from '~/components/useStoreSession'
import { coll, type MongoPerf } from '~/lib/mongoPerformance'
import { analyzeMongoIndexes, mongoShallow, mongoSpec } from '~/lib/indexes/mongo'
import type { Ix, IxFocus, IxReport, IxTable } from '~/lib/indexes/model'

/*
MongoDB's Indexes page. It opens over the collections like the workspace's
other panels. At DBA one perf read gives every collection's indexes with
sizes and uses; below DBA a collection's indexes are listed with
getIndexes() as the person's own user when it is opened, a recorded command
like any other. A fix goes on the command line, never run from here.
*/

export function MongoIndexes({ s, dba, collections, opened, onClose, narrow, onUse, focus }: {
  s: StoreSession
  dba: boolean
  collections: { name: string; count?: number }[]
  opened: boolean
  onClose: () => void
  narrow: boolean
  onUse: (cmd: string) => void
  focus?: IxFocus | null
}) {
  const { report, error, busy, asOf, refresh } = useIndexReport(async (): Promise<IxReport> => {
    if (!dba) return mongoShallow(collections)
    const a = await s.ask({ op: 'perf' })
    if (a.type !== 'result' || !a.data) throw new Error(a.error ?? 'no answer')
    return analyzeMongoIndexes(a.data as MongoPerf)
  })
  const loadTable = async (t: IxTable): Promise<Ix[] | string> => {
    const a = await s.ask({ op: 'run', command: `${coll(t.name)}.getIndexes()` })
    if (a.type !== 'result') return a.error ?? 'MongoDB did not list the indexes'
    return (Array.isArray(a.data) ? a.data : []).map((d) => mongoSpec((typeof d === 'string' ? JSON.parse(d) : d) as Record<string, unknown>))
  }
  return (
    <Modal opened={opened} onClose={onClose} size="90%" fullScreen={narrow} withCloseButton={false} padding={0}>
      <Box style={{ display: 'flex', flexDirection: 'column', height: narrow ? '100dvh' : '85dvh' }}>
        <IndexesPage report={report} error={error} busy={busy} asOf={asOf} onRefresh={() => void refresh()} narrow={narrow} onBack={onClose}
          focus={focus} tableWord="collection" rowWord="documents" loadTable={dba ? undefined : loadTable}
          onOpenFix={(cmd) => { onUse(cmd); onClose() }} fixLabel="Put on the command line"
          blurb="Every index in this database, collection by collection: its keys, size, how often it is used, and what to change. A fix goes on the command line." />
      </Box>
    </Modal>
  )
}
