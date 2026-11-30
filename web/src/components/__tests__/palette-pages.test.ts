import { describe, expect, it } from 'vitest'
import { pageMatches, pagesFor } from '~/components/nav'

/*
 * The command palette matched a page by its label alone, so someone typing
 * "kafka", "nats" or "stream" found nothing: those live on Brokers, and the
 * word "Brokers" is not what people think of. A page's blurb counts too.
 */
describe('finding a page in the command palette', () => {
  const found = (q: string) => pagesFor('admin').filter((p) => pageMatches(p, q.trim().toLowerCase())).map((p) => p.to)

  it.each(['kafka', 'NATS', 'stream', 'RabbitMQ', 'topics'])('finds Brokers for %s', (q) => {
    expect(found(q)).toContain('/brokers')
  })

  it('still finds a page by its label', () => {
    expect(found('websites')).toContain('/websites')
  })

  it('lists every page for an empty search', () => {
    expect(found('')).toEqual(pagesFor('admin').map((p) => p.to))
  })

  it('finds nothing for a word no page uses', () => {
    expect(found('zzqx')).toEqual([])
  })
})
