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

// MySQL and MongoDB may only be read: their cdc job has no step that
// changes anything, and MongoDB has no other backup job at all.
func TestCDCGrantByEngine(t *testing.T) {
	g := func(engine, job, op string) GrantBackup {
		b := GrantBackup{Job: job, Engine: engine, DatabaseID: "d", Name: "orders", Host: "127.0.0.1", Port: 3306}
		if job == BackupJobCDC {
			b.CDC = &GrantCDC{Op: op}
			if op == CDCStartJob {
				b.CDC.Job = "capture"
			}
			if op == CDCDropSlot {
				b.CDC.Slot = "s"
			}
		}
		return b
	}
	for _, b := range []GrantBackup{g(EngineMySQL, BackupJobCDC, CDCStatus), g(EngineMongoDB, BackupJobCDC, CDCStatus)} {
		if err := b.Validate(); err != nil {
			t.Errorf("%s status refused: %v", b.Engine, err)
		}
	}
	for _, b := range []GrantBackup{
		g(EngineMySQL, BackupJobCDC, CDCDropSlot), g(EngineMySQL, BackupJobCDC, CDCStartJob),
		g(EngineMongoDB, BackupJobCDC, CDCDropSlot), g(EngineMongoDB, BackupJobCDC, CDCStartAgent),
		g(EngineMongoDB, BackupJobCatalog, ""), g(EngineMongoDB, BackupJobDump, ""),
		func() GrantBackup { b := g(EngineMongoDB, BackupJobCDC, CDCStatus); b.Name = "a.b"; return b }(),
		func() GrantBackup {
			b := g(EngineMongoDB, BackupJobCDC, CDCStatus)
			b.ConfigPath = "/etc/shadow"
			return b
		}(),
	} {
		if err := b.Validate(); err == nil {
			t.Errorf("%s %s %+v passed", b.Engine, b.Job, b.CDC)
		}
	}
}

// slot.create builds one statement from a checked name and plugin: the name
// and plugin go into the SQL as literals, so anything else is refused.
func TestPGSlotCreateSQL(t *testing.T) {
	for _, c := range []struct {
		name, kind, plugin, want string
	}{
		{"debezium_orders", "logical", "", "SELECT pg_create_logical_replication_slot('debezium_orders', 'pgoutput')"},
		{"orders_json", "logical", "wal2json", "SELECT pg_create_logical_replication_slot('orders_json', 'wal2json')"},
		{"standby_b", "physical", "ignored", "SELECT pg_create_physical_replication_slot('standby_b')"},
		{"x'); DROP TABLE t; --", "logical", "", ""},
		{"Upper", "physical", "", ""},
		{"ok_name", "logical", "pgoutput'); DROP TABLE t; --", ""},
		{"ok_name", "temporary", "", ""},
		{"ok_name", "", "", ""},
	} {
		got, err := PGSlotCreateSQL(c.name, c.kind, c.plugin)
		if c.want == "" {
			if err == nil {
				t.Errorf("%q %q %q was not refused: %s", c.name, c.kind, c.plugin, got)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%q %q %q: %q %v", c.name, c.kind, c.plugin, got, err)
		}
	}
	text, err := PGSlotText(&PGAdminOp{Kind: AdminSlotCreate, Name: "a_b", SlotType: "physical"})
	if err != nil || text != "SELECT pg_create_physical_replication_slot('a_b')" {
		t.Fatalf("%q %v", text, err)
	}
	if _, err := PGSlotText(&PGAdminOp{Kind: AdminPublicationDrop, Name: "a_b"}); err == nil {
		t.Fatal("a publication drop was taken for a slot change")
	}
	if (&PGAdminOp{Kind: AdminSlotList}).Mutates() || !(&PGAdminOp{Kind: AdminSlotCreate}).Mutates() {
		t.Fatal("slot.list must be a read and slot.create a change")
	}
}
