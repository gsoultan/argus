package tunnel

import "testing"

// A slot name reaches pg_drop_replication_slot as a literal, so anything
// Postgres would not name a slot is refused before it gets near SQL.
func TestGrantCDCValidate(t *testing.T) {
	ok := []GrantCDC{{Op: CDCStatus}, {Op: CDCDropSlot, Slot: "debezium_orders"}}
	for _, g := range ok {
		if err := g.Validate(); err != nil {
			t.Errorf("%+v: %v", g, err)
		}
	}
	bad := []*GrantCDC{nil, {}, {Op: "drop-all"}, {Op: CDCStatus, Slot: "x"}, {Op: CDCDropSlot},
		{Op: CDCDropSlot, Slot: "x'); DROP TABLE t; --"}, {Op: CDCDropSlot, Slot: "Upper"},
		{Op: CDCDropSlot, Slot: string(make([]byte, 64))}}
	for _, g := range bad {
		if g.Validate() == nil {
			t.Errorf("%+v passed", g)
		}
	}
}

func TestPGSlotDropText(t *testing.T) {
	got, err := PGSlotDropText(&PGAdminOp{Kind: AdminSlotDrop, Name: "debezium_orders"})
	if err != nil || got != "SELECT pg_drop_replication_slot('debezium_orders')" {
		t.Errorf("%q %v", got, err)
	}
	if _, err := PGSlotDropText(&PGAdminOp{Kind: AdminSubscriptionSkip, Name: "debezium_orders"}); err == nil {
		t.Error("another operation passed as a slot drop")
	}
	if _, err := PGSlotDropText(&PGAdminOp{Kind: AdminSlotDrop, Name: "a b"}); err == nil {
		t.Error("a bad name passed")
	}
}
