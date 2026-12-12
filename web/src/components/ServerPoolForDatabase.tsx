import { useState } from 'react'
import { Button, Code, Group, Stack, Text } from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import { AnchorLink } from '~/components/links'
import { answerError, isLoopback, type DBProxy } from '~/lib/dbProxyApi'
import { dbProxyQuery, useChangeDBProxy } from '~/lib/dbProxyQueries'
import { FS, SP } from '~/theme'

/** A per-database pool, as this panel needs it. */
interface OldPool { port: number; role: string }

/**
 * The server's own pools (its Pooling tab) that serve a database of this
 * server. Empty when the server has none, or the person may not see them.
 */
export function useServerPools(assetId: string | undefined): DBProxy[] {
  const { data } = useQuery({ ...dbProxyQuery(assetId ?? '', !!assetId), retry: false })
  return data?.state === 'ok' && data.result?.supported ? data.result.proxies : []
}

/**
 * Where a database stands with the server's pool: pooled by it, or not
 * yet, with each of its per-database pools movable into it. A move adds the
 * database with the old pool's role and password, which stay on the server;
 * the old pool keeps running until it is removed here.
 */
export function ServerPoolForDatabase({ assetId, hostname, database, pools, servers }: {
  assetId: string; hostname: string; database: string; pools: OldPool[]; servers: DBProxy[]
}) {
  const change = useChangeDBProxy(assetId)
  const [err, setErr] = useState<string | null>(null)
  const [moved, setMoved] = useState<number | null>(null)
  const pool = servers.find((s) => s.routes.length > 0 || s.lookup) ?? servers[0]
  if (!pool) return null
  const route = servers.flatMap((s) => s.routes.map((r) => ({ s, r }))).find(({ r }) => isLoopback(r.host) && r.database === database)
  const tab = <AnchorLink to="/assets/$assetId" params={{ assetId }} search={{ tab: 'dbproxy' }} size={FS.meta}>the server’s Pooling tab</AnchorLink>
  return (
    <Stack gap={SP.tight} data-testid="server-pool-for-database">
      {route ? (
        <Text size={FS.meta}>
          Pooled by this server’s pool on port {route.s.port}, as{' '}
          <Code fz={FS.micro}>postgres://{route.r.anyUser ? '<role>' : route.r.role}@{hostname}:{route.s.port}/{route.r.name}</Code>.
          Change it on {tab}.
        </Text>
      ) : (
        <Text size={FS.meta} c="dimmed">This server pools its databases on {tab}; {database} is not in that pool yet.</Text>
      )}
      {!route && pools.map((p) => (
        <Group key={p.port} gap={SP.tight}>
          <Text size={FS.meta}>The pool of {p.role} on port {p.port}:</Text>
          <Button size="compact-xs" variant="default" loading={change.isPending}
            onClick={() => {
              setErr(null)
              change.mutate({ op: 'pool.adopt', port: pool.port, from: p.port, ...(pool.lookup ? { anyUser: true } : {}) }, {
                onSuccess: (a) => { const e = answerError(a); setErr(e); if (!e) setMoved(p.port) },
                onError: (e) => setErr(e.message),
              })
            }}>
            Move into the pool on port {pool.port}
          </Button>
        </Group>
      ))}
      {moved !== null && (
        <Text size={FS.meta} c="teal">
          {database} is in the pool on port {pool.port} now. Point applications there when they are ready, then remove the pool on port {moved} here.
        </Text>
      )}
      {err && <Text size={FS.meta} c="rose">{err}</Text>}
    </Stack>
  )
}
