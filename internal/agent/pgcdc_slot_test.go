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

// slot.create runs the one statement and never takes a name Argus keeps for
// the streaming replicas it makes; slot.list runs nothing through the helper.
func TestBuildAdminSlotCreate(t *testing.T) {
	sql, err := buildAdminSQL(&tunnel.PGAdminOp{Kind: tunnel.AdminSlotCreate, Name: "debezium_orders", SlotType: "logical"}, "ana@corp.example")
	if err != nil || len(sql.run) != 1 || sql.run[0] != "SELECT pg_create_logical_replication_slot('debezium_orders', 'pgoutput')" {
		t.Fatalf("%+v %v", sql, err)
	}
	for _, op := range []tunnel.PGAdminOp{
		{Kind: tunnel.AdminSlotCreate, Name: "argus_replica_db02", SlotType: "physical"},
		{Kind: tunnel.AdminSlotCreate, Name: "x'); DROP TABLE t; --", SlotType: "physical"},
		{Kind: tunnel.AdminSlotCreate, Name: "fine", SlotType: "logical", Plugin: "a b"},
	} {
		if _, err := buildAdminSQL(&op, "ana@corp.example"); err == nil {
			t.Errorf("%+v was not refused", op)
		}
	}
	if b, err := buildAdminSQL(&tunnel.PGAdminOp{Kind: tunnel.AdminSlotList}, ""); err != nil || len(b.run) != 0 {
		t.Fatalf("slot.list: %+v %v", b, err)
	}
}
