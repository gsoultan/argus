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
