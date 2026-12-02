import { describe, expect, it, vi } from 'vitest'
import { fireEvent, screen } from '@testing-library/react'
import { useState } from 'react'
import { renderWithProviders as ui } from '~/test/render'
import { ReachAction } from '~/components/network/ReachParts'

/*
The foot of every "which machines can connect" screen. "Ask for approval"
used to sit greyed out with nothing saying why: what it waited on, the
"I understand" box for the private network or the server's name for
anywhere, lived far off under the picked option card, and on Redis the
name box was pushed below the window where it could not be reached. Both
now sit beside the button, and a button that cannot be pressed says why.
*/

function Harness({ reach, onApply }: { reach: string; onApply: () => void }) {
  const [ack, setAck] = useState(false)
  const [name, setName] = useState('')
  return (
    <ReachAction host="imp-redis" what="Redis" reach={reach} same={false} ack={ack} setAck={setAck} nets={['10.0.0.0/24']}
      confirmName={name} setConfirmName={setName} asks busy={false} onApply={onApply} onDiscard={() => {}} />
  )
}

describe('ReachAction', () => {
  it('says the private network waits on the acknowledgement, which sits beside the button', () => {
    const apply = vi.fn()
    ui(<Harness reach="network" onApply={apply} />)
    const go = screen.getByRole('button', { name: 'Ask for approval' })
    expect(go).toBeDisabled()
    expect(go).toHaveAccessibleDescription('Tick the box above to go on.')
    fireEvent.click(screen.getByLabelText('I understand every machine on 10.0.0.0/24 can reach Redis'))
    expect(go).toBeEnabled()
    expect(go).not.toHaveAccessibleDescription()
    fireEvent.click(go)
    expect(apply).toHaveBeenCalledOnce()
  })

  it('says anywhere waits on the server name, typed beside the button', () => {
    ui(<Harness reach="any" onApply={() => {}} />)
    const go = screen.getByRole('button', { name: 'Ask for approval' })
    expect(go).toHaveAccessibleDescription('Type imp-redis above to go on.')
    fireEvent.change(screen.getByLabelText("Type the server's name"), { target: { value: 'IMP-REDIS' } })
    expect(go).toBeEnabled()
  })

  it('shows no dead button when nothing would change', () => {
    ui(<ReachAction host="h" what="Redis" reach="local" same ack={false} setAck={() => {}} nets={[]} confirmName="" setConfirmName={() => {}}
      asks={false} busy={false} onApply={() => {}} onDiscard={() => {}} />)
    expect(screen.queryByRole('button')).toBeNull()
    expect(screen.getByText(/This is how it is now/)).toBeTruthy()
  })
})
