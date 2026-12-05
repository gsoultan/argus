import { describe, expect, it, vi } from 'vitest'
import { fireEvent, screen } from '@testing-library/react'
import { renderWithProviders as ui } from '~/test/render'
import { MySQLReplicationPanel, channelHealth, type MySQLReplicationReading, type MySQLSource } from '~/components/DatabaseMySQLReplication'
import type { Admin, AdminOp, Collect } from '~/components/DatabaseAdmin'

/*
MySQL and MariaDB's Replication reads one fixed operation, says how each
channel is doing, and stops or starts one only through a confirmation that
shows the agent's own statement.
*/

const src = (over: Partial<MySQLSource>): MySQLSource => ({ channel: '', host: '10.0.0.1', port: 3306, ioRunning: 'Yes', sqlRunning: 'Yes', lagS: 0, ...over })

const reading: MySQLReplicationReading = {
  flavor: 'mysql', version: '8.0.46', serverId: 2, binaryLog: true, format: 'ROW', file: 'binlog.000002', position: 157,
  replicas: [{ thread: 31, user: 'repl', host: '10.0.0.9:50122', timeS: 3600, state: 'Source has sent all binlog to replica', gtid: true }],
  sources: [
    src({ channel: 'east', lagS: 4, sourceFile: 'binlog.000001', readPos: 133043, execFile: 'binlog.000001', execPos: 133043, user: 'repl' }),
    src({ channel: 'west', host: '10.0.0.2', sqlRunning: 'No', lagS: undefined, sqlErrno: 1062, sqlError: "Duplicate entry '7' for key 'items.PRIMARY'" }),
  ],
}

function fakeAdmin(): { admin: Admin; ops: AdminOp[] } {
  const ops: AdminOp[] = []
  const admin = (async (op: AdminOp) => {
    ops.push(op)
    if (op.kind === 'mysql.replication') return { data: reading }
    if (op.preview) return { data: { sql: `${op.kind === 'mysql.repl.stop' ? 'STOP' : 'START'} REPLICA FOR CHANNEL '${op.myRepl?.channel}'` } }
    return { data: {}, ms: 5 }
  }) as Admin
  return { admin, ops }
}
const noSql = vi.fn<Collect>(async () => ({ cols: [], rows: [] }))
const base = { levels: {}, self: 'argus-ana-dba-1', narrow: false, collect: noSql }

describe('MySQL Replication', () => {
  it('says how each channel does, and stops one after a confirmation', async () => {
    const { admin, ops } = fakeAdmin()
    ui(<MySQLReplicationPanel {...base} level="dba" admin={admin} />)
    expect(await screen.findByText('From 10.0.0.1:3306')).toBeInTheDocument()
    expect(screen.getByText('failing')).toBeInTheDocument()
    expect(screen.getByText(/Duplicate entry/)).toBeInTheDocument()
    expect(screen.getByText('Applying failed (error 1062)')).toBeInTheDocument()
    fireEvent.click(screen.getAllByRole('button', { name: 'Stop' })[0]!)
    expect(await screen.findByText("STOP REPLICA FOR CHANNEL 'east'")).toBeInTheDocument()
    fireEvent.click(screen.getAllByRole('button', { name: 'Stop' }).at(-1)!)
    await vi.waitFor(() => expect(ops.some((o) => o.kind === 'mysql.repl.stop' && !o.preview)).toBe(true))
    expect(ops.find((o) => o.kind === 'mysql.repl.stop' && !o.preview)?.myRepl).toEqual({ channel: 'east', flavor: 'mysql' })
  })

  it('reads a channel’s health', () => {
    expect(channelHealth(src({})).word).toBe('running')
    expect(channelHealth(src({ ioRunning: 'No', sqlRunning: 'No', lagS: undefined })).word).toBe('stopped')
    expect(channelHealth(src({ ioRunning: 'Connecting' })).word).toBe('connecting')
    expect(channelHealth(src({ lagS: 600 })).word).toBe('behind')
    expect(channelHealth(src({ lagS: 600, delayS: 3600 })).word).toBe('running')
  })

  it('asks for DBA below it and reads nothing', () => {
    const { admin, ops } = fakeAdmin()
    ui(<MySQLReplicationPanel {...base} level="owner" admin={admin} />)
    expect(screen.getByText(/The server’s replication/)).toBeInTheDocument()
    expect(ops).toHaveLength(0)
  })
})
