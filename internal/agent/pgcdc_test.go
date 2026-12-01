package agent

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// The watch must see a slot nobody reads as idle, with how much WAL it
// keeps, and must read a table a publication sends updates of without a key
// as one that UPDATE will fail on. The drop must take an idle slot, call a
// slot already gone dropped, and refuse a replica's slot outright.
func TestPGCDCStatusAndDrop(t *testing.T) {
	dsn := os.Getenv("ARGUS_TEST_PG_SUPER_DSN")
	if dsn == "" {
		t.Skip("set ARGUS_TEST_PG_SUPER_DSN to a superuser on a Postgres with wal_level=logical")
	}
	ctx := context.Background()
	conn, err := pgConnect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if v, _ := row(ctx, conn, "SHOW wal_level"); v == nil || string(v[0]) != "logical" {
		t.Skip("the test server's wal_level is not logical")
	}
	cleanup := func() {
		superExec(t, dsn,
			"SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name IN ('argus_test_idle', 'argus_replica_test')",
			"DROP PUBLICATION IF EXISTS argus_test_pub",
			"DROP TABLE IF EXISTS argus_test_nokey, argus_test_keyed")
	}
	cleanup()
	t.Cleanup(cleanup)
	superExec(t, dsn,
		"CREATE TABLE argus_test_nokey (a int)",
		"CREATE TABLE argus_test_keyed (a int PRIMARY KEY)",
		"CREATE PUBLICATION argus_test_pub FOR TABLE argus_test_nokey, argus_test_keyed",
		"SELECT pg_create_logical_replication_slot('argus_test_idle', 'pgoutput')",
		"SELECT pg_create_physical_replication_slot('argus_replica_test', true)")

	op := func(g tunnel.GrantCDC) PGAdminResult {
		return pgCDCOp(ctx, conn, PGAdminRequest{Op: "cdc-" + g.Op, CDC: &g})
	}
	r := op(tunnel.GrantCDC{Op: tunnel.CDCStatus})
	if !r.OK {
		t.Fatalf("status: %s", r.Error)
	}
	if r.DataDir == "" {
		t.Error("the data directory was not read, so the disk under pg_wal cannot be measured")
	}
	var st tunnel.PGCDCStatus
	if err := json.Unmarshal(r.Data, &st); err != nil {
		t.Fatal(err)
	}
	if st.WalLevel != "logical" || st.MaxSlots == 0 || st.VersionNum < 100000 {
		t.Errorf("server settings: %+v", st)
	}
	var idle *tunnel.PGCDCSlot
	for i := range st.Slots {
		if st.Slots[i].Name == "argus_test_idle" {
			idle = &st.Slots[i]
		}
	}
	if idle == nil {
		t.Fatalf("the idle slot was not seen: %+v", st.Slots)
	}
	if idle.Active || idle.Type != "logical" || idle.Plugin != "pgoutput" || idle.ReaderApp != "" || idle.LagBytes < 0 {
		t.Errorf("idle slot: %+v", *idle)
	}
	if !slices.Contains(st.Unkeyed, "public.argus_test_nokey") || slices.Contains(st.Unkeyed, "public.argus_test_keyed") {
		t.Errorf("unkeyed tables: %v", st.Unkeyed)
	}

	if r := op(tunnel.GrantCDC{Op: tunnel.CDCDropSlot, Slot: "argus_replica_test"}); r.OK || !strings.Contains(r.Error, "replica") {
		t.Fatalf("a replica's slot was not refused: %+v", r)
	}
	r = op(tunnel.GrantCDC{Op: tunnel.CDCDropSlot, Slot: "argus_test_idle"})
	if !r.OK {
		t.Fatalf("drop: %s", r.Error)
	}
	_ = json.Unmarshal(r.Data, &st)
	if st.Dropped != "argus_test_idle" {
		t.Errorf("dropped %q", st.Dropped)
	}
	if v, _ := row(ctx, conn, "SELECT 1 FROM pg_replication_slots WHERE slot_name = 'argus_test_idle'"); v != nil {
		t.Error("the slot is still there")
	}
	// Asked again, the slot is gone: what was asked is true.
	if r := op(tunnel.GrantCDC{Op: tunnel.CDCDropSlot, Slot: "argus_test_idle"}); !r.OK {
		t.Errorf("dropping a slot already gone failed: %s", r.Error)
	}
	// A grant whose step and operation disagree does nothing.
	g := tunnel.GrantCDC{Op: tunnel.CDCDropSlot, Slot: "argus_test_idle"}
	if r := pgCDCOp(ctx, conn, PGAdminRequest{Op: "cdc-status", CDC: &g}); r.OK {
		t.Error("a drop ran under a status operation")
	}
}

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
