import { describe, expect, it } from 'vitest'
import { readerName } from '~/lib/cdc'

// The same cases as internal/control/cdc_reader_test.go: the page and the
// bell must name a slot's reader the same way, and not only Debezium.
describe('readerName', () => {
  it.each([
    ['Debezium', 'debezium_orders', 'logical', 'pgoutput', 'Debezium'],
    ['debezium-connector-orders', 'orders', 'logical', 'pgoutput', 'Debezium (debezium-connector-orders)'],
    ['hermod-cdc', 'hermod_orders', 'logical', 'pgoutput', 'Hermod (hermod-cdc)'],
    ['orders_sub', 'orders_sub', 'logical', 'pgoutput', 'Postgres subscription (orders_sub)'],
    ['pg_16384_sync_16390_7312', 'orders_sub', 'logical', 'pgoutput', 'Postgres subscription (copying a table) (pg_16384_sync_16390_7312)'],
    ['pg_recvlogical', 'audit', 'logical', 'wal2json', 'pg_recvlogical'],
    ['connect-cluster-orders', 'orders', 'logical', 'pgoutput', 'Kafka Connect (connect-cluster-orders)'],
    ['airbyte-source-postgres', 'airbyte_slot', 'logical', 'pgoutput', 'Airbyte (airbyte-source-postgres)'],
    ['walreceiver', 'standby_b', 'physical', '', 'Streaming standby (walreceiver)'],
    ['', 'standby_b', 'physical', '', 'Streaming standby'],
    ['billing-sync', 'billing', 'logical', 'wal2json', 'billing-sync'],
    ['admsys', 'x', 'logical', 'pgoutput', 'admsys'],
    ['', 'orders', 'logical', 'pgoutput', ''],
  ])('%s on %s', (app, slot, type, plugin, want) => {
    expect(readerName(app, slot, type, plugin)).toBe(want)
  })
})
