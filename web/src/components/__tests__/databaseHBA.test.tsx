import { describe, expect, it } from 'vitest'
import { fireEvent, screen, within } from '@testing-library/react'
import { renderWithProviders as ui } from '~/test/render'
import { HBAPanel } from '~/components/DatabaseHBA'
import type { Admin, AdminOp, Collect } from '~/components/DatabaseAdmin'
import {
  hbaApprovalText, hbaBlocked, hbaDiff, hbaText, hbaWarnings, itemsOf, parseHBARule, trustOffServer, type PGHBAView,
} from '~/lib/pgHBA'

/*
Sign-in rules: pg_hba.conf as an ordered list the panel edits as a whole,
then sends with the hash of the file it was read from. The reading mirrors
internal/tunnel/pghba.go, so what the panel says stops a change is what
the agent would refuse.
*/

const collect: Collect = async () => ({ cols: [], rows: [] })
const base = { collect, levels: {}, self: 'r_hakim', narrow: false, onBack: () => {} }

const rule = (text: string) => parseHBARule(text).rule!

const view: PGHBAView = {
  file: '/etc/postgresql/16/main/pg_hba.conf', base: 'a'.repeat(64), version: '16.4', ssl: true, method: 'scram-sha-256',
  entries: [
    { line: 6, text: 'local all postgres peer', comment: 'Database administrative login by Unix domain socket', rule: rule('local all postgres peer') },
    { line: 11, text: 'local all all peer', rule: rule('local all all peer') },
    { line: 13, text: 'host all all 127.0.0.1/32 scram-sha-256', rule: rule('host all all 127.0.0.1/32 scram-sha-256') },
  ],
  argus: ['host all all 10.0.0.61/32 scram-sha-256 # argus'],
  admin: { what: 'Argus’s administration, as postgres through the server’s socket', line: 6, method: 'peer', known: true, ok: true },
  session: { what: 'people’s sessions, as their own role from 127.0.0.1', line: 13, method: 'scram-sha-256', known: true, ok: true },
}

function fakeAdmin(v: PGHBAView): { admin: Admin; ops: AdminOp[] } {
  const ops: AdminOp[] = []
  const admin = (async (op: AdminOp) => {
    ops.push(op)
    if (op.kind === 'hba') return { data: v }
    return { data: { ...v, changed: true, loaded: op.hba!.rules.length + 1, backup: `${v.file}.argus-previous` } }
  }) as Admin
  return { admin, ops }
}

describe('pg_hba.conf rules', () => {
  it('reads what Postgres reads, and refuses what Postgres would', () => {
    expect(rule('hostssl app,reports +readers 192.168.1.0 255.255.255.0 cert clientcert=verify-full')).toMatchObject({
      type: 'hostssl', database: 'app,reports', user: '+readers', address: '192.168.1.0', mask: '255.255.255.0', method: 'cert', options: ['clientcert=verify-full'],
    })
    expect(rule('host "my db" all .example.com md5 # a note')).toMatchObject({ database: '"my db"', address: '.example.com', method: 'md5' })
    for (const bad of ['hots all all 10.0.0.0/8 md5', 'host all all 10.0.0.0/8', 'host all all 10.0.0.1/8 md5', 'host all all 10.0.0.1 md5',
      'host all all 10.0.0.0/8 passwd', 'host all all 10.0.0.0/8 peer', 'local all all md5 bogus', 'host "all all 10.0.0.0/8 md5', 'host all ,x 10.0.0.0/8 md5']) {
      expect(parseHBARule(bad).error, bad).toBeTruthy()
    }
    expect(parseHBARule('host all all 10.0.0.1/8 md5').error).toContain('10.0.0.0/8')
    expect(hbaText(rule('host all all 10.0.0.0/8 scram-sha-256'))).toBe('host    all             all             10.0.0.0/8              scram-sha-256')
  })

  it('says what a draft changes, and the approval text is the agent’s', () => {
    const draft = itemsOf(view)
    expect(hbaDiff(view, draft).same).toBe(true)
    const moved = [draft[0]!, draft[2]!, draft[1]!]
    expect(hbaDiff(view, moved)).toMatchObject({ moved: true, same: false })
    const added = [...draft, { key: 'x', text: 'host all all 0.0.0.0/0 trust', rule: rule('host all all 0.0.0.0/0 trust') }]
    expect(hbaDiff(view, added).added).toHaveLength(1)
    expect(trustOffServer(added)).toHaveLength(1)
    expect(hbaWarnings(view, added)[0]).toContain('any machine sign in with no password')
    expect(hbaApprovalText(view.base, moved)).toBe(`PG_HBA FROM sha256:${view.base}\nPG_HBA 1 local all postgres peer\n` +
      'PG_HBA 2 host all all 127.0.0.1/32 scram-sha-256\nPG_HBA 3 local all all peer\nRELOAD POSTGRES')
    // Removing the line Argus administers through is said out loud.
    expect(hbaWarnings(view, draft.slice(1)).join(' ')).toContain('Line 6 is the rule that lets in Argus’s administration')
    expect(hbaBlocked([{ key: 'y', text: 'host all all 10.0.0.0/8 md5 # argus', rule: rule('host all all 10.0.0.0/8 md5') }])).toContain('Network panel')
  })
})

describe('Sign-in rules panel', () => {
  it('is labelled, not hidden, below DBA and asks the agent for nothing', () => {
    const { admin, ops } = fakeAdmin(view)
    ui(<HBAPanel {...base} admin={admin} level="write" />)
    expect(screen.getByText('Needs DBA access')).toBeInTheDocument()
    expect(ops).toHaveLength(0)
  })

  it('lists the rules in order, with the ones Argus signs in through', async () => {
    const { admin, ops } = fakeAdmin(view)
    ui(<HBAPanel {...base} admin={admin} level="dba" />)
    expect(await screen.findAllByTestId('hba-rule')).toHaveLength(3)
    expect(ops[0]).toEqual({ kind: 'hba' })
    expect(screen.getByText('Argus’s administration signs in here')).toBeInTheDocument()
    expect(screen.getByText('people’s sessions sign in here')).toBeInTheDocument()
    expect(screen.getByText(/10\.0\.0\.61\/32 scram-sha-256 # argus/)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Save and reload Postgres' })).not.toBeInTheDocument()
  })

  it('adds a rule first, moves one, removes one, and sends the whole list with the file’s hash', async () => {
    const { admin, ops } = fakeAdmin(view)
    ui(<HBAPanel {...base} admin={admin} level="dba" />)
    await screen.findAllByTestId('hba-rule')
    fireEvent.click(screen.getByRole('button', { name: 'Add a rule' }))
    fireEvent.change(screen.getByLabelText('From'), { target: { value: '10.20.0.0/16' } })
    fireEvent.click(screen.getByRole('radio', { name: 'First' }))
    fireEvent.click(screen.getByRole('button', { name: 'Add to the list' }))
    fireEvent.click(screen.getByRole('button', { name: 'Move rule 4 up' }))
    fireEvent.click(screen.getByRole('button', { name: 'Move rule 3 up' }))
    fireEvent.click(screen.getByRole('button', { name: 'Remove rule 4' }))
    expect(screen.getByText(/Save 1 added · 1 removed · order changed/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Save and reload Postgres' }))
    await screen.findByText(/Saved and Postgres reloaded/)
    expect(ops.at(-1)).toEqual({ kind: 'hba.set', hba: { base: view.base, rules: [
      { from: undefined, text: 'host    all             all             10.20.0.0/16            scram-sha-256' },
      { from: 13, text: 'host all all 127.0.0.1/32 scram-sha-256' },
      { from: 6, text: 'local all postgres peer' },
    ] } })
  })

  it('will not add a rule Postgres would refuse, and says why', async () => {
    const { admin } = fakeAdmin(view)
    ui(<HBAPanel {...base} admin={admin} level="dba" />)
    await screen.findAllByTestId('hba-rule')
    fireEvent.click(screen.getByRole('button', { name: 'Add a rule' }))
    fireEvent.change(screen.getByLabelText('From'), { target: { value: '10.20.0.1/16' } })
    expect(screen.getByText(/has bits set past its mask; the range is 10\.20\.0\.0\/16/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Add to the list' })).toBeDisabled()
  })

  it('edits a rule in place, and says when the agent refused and nothing changed', async () => {
    const ops: AdminOp[] = []
    const admin = (async (op: AdminOp) => {
      ops.push(op)
      if (op.kind === 'hba') return { data: view }
      return { error: { error: 'after the reload Argus could not sign in to Postgres again (no pg_hba.conf entry), so /etc/postgresql/16/main/pg_hba.conf was put back as it was and Postgres reloaded' } }
    }) as Admin
    ui(<HBAPanel {...base} admin={admin} level="dba" />)
    const rows = await screen.findAllByTestId('hba-rule')
    fireEvent.click(within(rows[2]!).getByRole('button', { name: 'Edit rule 3' }))
    fireEvent.change(screen.getByLabelText('From'), { target: { value: '127.0.0.0/8' } })
    fireEvent.click(screen.getByRole('button', { name: 'Keep this change' }))
    expect(screen.getByText('changed from line 13')).toBeInTheDocument()
    expect(screen.getByText(/Line 13 is the rule that lets in people’s sessions/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Save and reload Postgres' }))
    expect(await screen.findByText(/put back as it was and Postgres reloaded/)).toBeInTheDocument()
    expect(screen.getByText('Nothing was changed')).toBeInTheDocument()
  })
})
