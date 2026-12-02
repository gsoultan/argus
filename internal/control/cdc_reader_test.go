package control

import "testing"

// A slot whose reader stopped must still say what read it, by the tool's
// name, so a paused connector is not taken for an abandoned slot. Before,
// only the raw application_name was kept, and a Postgres subscription or a
// standby with no name read as "never seen read".
func TestCDCReaderTool(t *testing.T) {
	for _, c := range []struct{ app, slot, typ, plugin, want string }{
		{"Debezium", "debezium_orders", "logical", "pgoutput", "Debezium"},
		{"debezium-connector-orders", "orders", "logical", "pgoutput", "Debezium (debezium-connector-orders)"},
		{"hermod-cdc", "hermod_orders", "logical", "pgoutput", "Hermod (hermod-cdc)"},
		{"orders_sub", "orders_sub", "logical", "pgoutput", "Postgres subscription (orders_sub)"},
		{"pg_16384_sync_16390_7312", "orders_sub", "logical", "pgoutput", "Postgres subscription (copying a table) (pg_16384_sync_16390_7312)"},
		{"pg_recvlogical", "audit", "logical", "wal2json", "pg_recvlogical"},
		{"connect-cluster-orders", "orders", "logical", "pgoutput", "Kafka Connect (connect-cluster-orders)"},
		{"airbyte-source-postgres", "airbyte_slot", "logical", "pgoutput", "Airbyte (airbyte-source-postgres)"},
		{"walreceiver", "standby_b", "physical", "", "Streaming standby (walreceiver)"},
		{"", "standby_b", "physical", "", "Streaming standby"},
		{"billing-sync", "billing", "logical", "wal2json", "billing-sync"},
		{"admsys", "x", "logical", "pgoutput", "admsys"},
		{"", "orders", "logical", "pgoutput", ""},
	} {
		if got := cdcReaderName(c.app, c.slot, c.typ, c.plugin); got != c.want {
			t.Errorf("%q on %s: %q, want %q", c.app, c.slot, got, c.want)
		}
	}
	if w := cdcReaderWords(CDCSlot{Name: "hermod_orders", Type: "logical", Plugin: "pgoutput", ReaderApp: "hermod-cdc", ReaderAddr: "10.0.2.15"}); w != "last read by Hermod (hermod-cdc) at 10.0.2.15" {
		t.Errorf("words: %q", w)
	}
}
