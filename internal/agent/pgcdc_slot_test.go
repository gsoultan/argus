package agent

import (
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// A person's slot.drop runs the one statement, and never on a replica's slot.
func TestBuildAdminSlotDrop(t *testing.T) {
	sql, err := buildAdminSQL(&tunnel.PGAdminOp{Kind: tunnel.AdminSlotDrop, Name: "debezium_orders"}, "ana@corp.example")
	if err != nil || len(sql.run) != 1 || sql.run[0] != "SELECT pg_drop_replication_slot('debezium_orders')" {
		t.Fatalf("%+v %v", sql, err)
	}
	for _, name := range []string{"argus_replica_db02", "x'); DROP TABLE t; --", "Upper"} {
		if _, err := buildAdminSQL(&tunnel.PGAdminOp{Kind: tunnel.AdminSlotDrop, Name: name}, "ana@corp.example"); err == nil {
			t.Errorf("%q was not refused", name)
		}
	}
}
