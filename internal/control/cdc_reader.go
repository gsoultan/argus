package control

import (
	"regexp"
	"strings"
)

/*
What reads a replication slot, by name.

Postgres knows a slot's reader only by the application_name its connection
gave, the address it came from and the role it signed in as. Change
capture keeps the last of these for each slot, so a slot whose reader has
stopped still says who it was; cdcReaderTool turns the application name
into the tool people know, so a paused Hermod or Kafka Connect worker reads
as that, not as an abandoned slot. The web keeps the same table
(web/src/lib/cdc.ts, readerTool).
*/

// cdcTools are known readers, matched in order against the lower-cased
// application_name.
var cdcTools = []struct {
	match *regexp.Regexp
	name  string
}{
	{regexp.MustCompile(`debezium`), "Debezium"},
	{regexp.MustCompile(`hermod`), "Hermod"},
	{regexp.MustCompile(`^pg_\d+_sync_\d+_\d+$`), "Postgres subscription (copying a table)"},
	{regexp.MustCompile(`pg_recvlogical`), "pg_recvlogical"},
	{regexp.MustCompile(`pg_receivewal|pg_receivexlog`), "pg_receivewal"},
	{regexp.MustCompile(`pg_basebackup`), "pg_basebackup"},
	{regexp.MustCompile(`kafka.?connect|connect-cluster`), "Kafka Connect"},
	{regexp.MustCompile(`airbyte`), "Airbyte"},
	{regexp.MustCompile(`fivetran`), "Fivetran"},
	{regexp.MustCompile(`striim`), "Striim"},
	{regexp.MustCompile(`estuary|flow-capture`), "Estuary Flow"},
	{regexp.MustCompile(`peerdb`), "PeerDB"},
	{regexp.MustCompile(`materialize`), "Materialize"},
	{regexp.MustCompile(`sequin`), "Sequin"},
	{regexp.MustCompile(`electric`), "ElectricSQL"},
	{regexp.MustCompile(`maxwell`), "Maxwell"},
	{regexp.MustCompile(`flink`), "Flink CDC"},
	{regexp.MustCompile(`aws.?dms|(^|[^a-z])dms([^a-z]|$)`), "AWS DMS"},
	{regexp.MustCompile(`datastream`), "Google Datastream"},
	{regexp.MustCompile(`goldengate`), "Oracle GoldenGate"},
	{regexp.MustCompile(`qlik|attunity`), "Qlik Replicate"},
	{regexp.MustCompile(`pglogical`), "pglogical"},
	{regexp.MustCompile(`walreceiver|^standby`), "Streaming standby"},
}

// cdcReaderTool names the tool that reads a slot: a known one by its
// application_name, a standby for a physical slot read without a name, a
// Postgres subscription for a pgoutput slot read under the slot's own name
// (which is what CREATE SUBSCRIPTION does), and otherwise the application
// name as it is. Empty when nothing is known.
func cdcReaderTool(app, slot, slotType, plugin string) string {
	a := strings.ToLower(strings.TrimSpace(app))
	for _, t := range cdcTools {
		if a != "" && t.match.MatchString(a) {
			return t.name
		}
	}
	switch {
	case a != "" && plugin == "pgoutput" && a == strings.ToLower(slot):
		return "Postgres subscription"
	case a != "":
		return strings.TrimSpace(app)
	case slotType == "physical":
		return "Streaming standby"
	}
	return ""
}

// cdcReaderName is the tool with the application name beside it when the
// two differ: "Hermod (hermod-orders)".
func cdcReaderName(app, slot, slotType, plugin string) string {
	tool := cdcReaderTool(app, slot, slotType, plugin)
	if app = strings.TrimSpace(app); app == "" || strings.EqualFold(app, tool) {
		return tool
	}
	return tool + " (" + app + ")"
}
