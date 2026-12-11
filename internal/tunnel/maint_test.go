package tunnel

import (
	"strings"
	"testing"
)

const testRunID = "0f8b2c1e-3a4d-4e5f-8a9b-0c1d2e3f4a5b"

func TestMaintText(t *testing.T) {
	cases := []struct {
		kind string
		t    MaintTarget
		opts map[string]string
		want string
		err  string
	}{
		{MaintPGAnalyze, MaintTarget{}, nil, "ANALYZE", ""},
		{MaintPGAnalyze, MaintTarget{Schema: "public", Table: "payments"}, nil, "ANALYZE public.payments", ""},
		{MaintPGVacuum, MaintTarget{Schema: "public", Table: "order_items"}, nil, "VACUUM (ANALYZE) public.order_items", ""},
		{MaintPGVacuum, MaintTarget{}, nil, "VACUUM (ANALYZE)", ""},
		{MaintPGFreeze, MaintTarget{Schema: "app", Table: "Events"}, nil, `VACUUM (FREEZE, ANALYZE) app."Events"`, ""},
		{MaintPGReindex, MaintTarget{Schema: "public", Table: "orders", Index: "orders_customer_idx"}, nil, "REINDEX INDEX CONCURRENTLY public.orders_customer_idx", ""},
		{MaintPGReindex, MaintTarget{Schema: "public", Table: "orders"}, nil, "REINDEX TABLE CONCURRENTLY public.orders", ""},
		// A name that would end the statement is quoted, never run.
		{MaintPGVacuum, MaintTarget{Schema: "public", Table: `x"; DROP TABLE y; --`}, nil, `VACUUM (ANALYZE) public."x""; DROP TABLE y; --"`, ""},
		{MaintPGReindex, MaintTarget{}, nil, "", "Argus does not rebuild a whole database"},
		{MaintPGVacuum, MaintTarget{Table: "orders"}, nil, "", "name the schema too"},
		{MaintPGVacuum, MaintTarget{Schema: "public"}, nil, "", "name a table"},
		{MaintPGAnalyze, MaintTarget{Schema: "public", Table: "t", Index: "i"}, nil, "", "not an index"},
		{MaintPGVacuum, MaintTarget{Schema: "public", Table: strings.Repeat("a", 64)}, nil, "", "longer than 63"},
		{"pg.cluster", MaintTarget{Schema: "public", Table: "t"}, nil, "", "unknown maintenance kind"},
		{MaintPGVacuum, MaintTarget{Schema: "public", Table: "a\nb"}, nil, "", "line break"},
		{MaintPGVacuumFull, MaintTarget{Schema: "public", Table: "events"}, nil, "VACUUM (FULL, ANALYZE) public.events", ""},
		{MaintPGVacuumFull, MaintTarget{}, nil, "", "one named table"},
		{MaintPGDropInvalid, MaintTarget{Schema: "public", Index: "orders_pkey_ccnew"}, nil, "DROP INDEX CONCURRENTLY public.orders_pkey_ccnew", ""},
		{MaintPGDropInvalid, MaintTarget{Schema: "public", Table: "orders"}, nil, "", "invalid index"},
		{MaintPGVacuum, MaintTarget{Schema: "public", Table: "t"}, map[string]string{"fillfactor": "50"}, "", "takes no options"},
		// Settings: set and reset in one run, in name order, numbers
		// written back by Go, so nothing typed reaches the statement.
		{MaintPGAutovacuum, MaintTarget{Schema: "public", Table: "orders"},
			map[string]string{"autovacuum_vacuum_scale_factor": "0.02", "autovacuum_analyze_scale_factor": "", "autovacuum_vacuum_threshold": "1000"},
			"ALTER TABLE public.orders SET (autovacuum_vacuum_scale_factor = 0.02, autovacuum_vacuum_threshold = 1000);\nALTER TABLE public.orders RESET (autovacuum_analyze_scale_factor);", ""},
		{MaintPGAutovacuum, MaintTarget{Schema: "public", Table: "orders"}, map[string]string{"fillfactor": "50"}, "", "not an autovacuum setting"},
		{MaintPGAutovacuum, MaintTarget{Schema: "public", Table: "orders"}, map[string]string{"autovacuum_vacuum_scale_factor": "0.1); DROP TABLE x; --"}, "", "must be a number"},
		{MaintPGAutovacuum, MaintTarget{Schema: "public", Table: "orders"}, map[string]string{"autovacuum_vacuum_scale_factor": "1e2"}, "", "must be a number"},
		{MaintPGAutovacuum, MaintTarget{Schema: "public", Table: "orders"}, map[string]string{"autovacuum_vacuum_threshold": "10.5"}, "", "whole number"},
		{MaintPGAutovacuum, MaintTarget{Schema: "public", Table: "orders"}, nil, "", "at least one"},
	}
	for _, c := range cases {
		got, err := MaintText(c.kind, c.t, c.opts)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s %+v: error %v, want one saying %q", c.kind, c.t, err, c.err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s %+v = %q, %v; want %q", c.kind, c.t, got, err, c.want)
		}
	}
}

func TestMaintWeights(t *testing.T) {
	for _, k := range MaintKinds {
		if MaintWeight(k) == "" {
			t.Errorf("%s has no weight, so nobody could say who must approve it", k)
		}
		if MaintEngine(k) == "" {
			t.Errorf("%s has no engine", k)
		}
	}
	if MaintWeight(MaintPGAnalyze) != MaintLight || MaintWeight(MaintPGReindex) != MaintHeavy {
		t.Error("ANALYZE is light and a concurrent rebuild is heavy")
	}
	if MaintWeight(MaintPGVacuumFull) != MaintLocks || MaintWeight(MaintPGDropInvalid) != MaintDrops {
		t.Error("VACUUM FULL locks the table and dropping an index drops something")
	}
	// Only what locks others out while it waits gets a lock timeout: a
	// concurrent drop waits for old snapshots, which a timeout would cancel.
	if !MaintBlocksWhileWaiting(MaintPGVacuumFull) || !MaintBlocksWhileWaiting(MaintPGAutovacuum) || MaintBlocksWhileWaiting(MaintPGDropInvalid) {
		t.Error("lock timeouts are for VACUUM FULL and settings changes only")
	}
	if got := MaintStatements("ALTER TABLE t SET (a = 1);\nALTER TABLE t RESET (b);"); len(got) != 2 || got[1] != "ALTER TABLE t RESET (b)" {
		t.Errorf("settings split into %q", got)
	}
}

func TestGrantMaintValidate(t *testing.T) {
	ok := GrantMaint{RunID: testRunID, Kind: MaintPGVacuum, Target: MaintTarget{Schema: "public", Table: "t"}}
	if err := ok.Validate(EnginePostgres); err != nil {
		t.Fatalf("a plain vacuum was refused: %v", err)
	}
	if err := ok.Validate(""); err != nil {
		t.Fatalf("an empty engine is Postgres, as on every other grant: %v", err)
	}
	bad := map[string]GrantMaint{
		// The run id goes into application_name, so only a UUID may.
		"run id with a quote":  {RunID: "x'--", Kind: MaintPGVacuum},
		"run id in upper case": {RunID: strings.ToUpper(testRunID), Kind: MaintPGVacuum},
		"unknown kind":         {RunID: testRunID, Kind: "pg.cluster"},
		"lock timeout":         {RunID: testRunID, Kind: MaintPGVacuum, LockTimeoutMS: -1},
		"no reindex target":    {RunID: testRunID, Kind: MaintPGReindex},
	}
	for name, g := range bad {
		if err := g.Validate(EnginePostgres); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := ok.Validate(EngineMySQL); err == nil {
		t.Error("a Postgres kind was accepted for MySQL")
	}
	var none *GrantMaint
	if err := none.Validate(EnginePostgres); err == nil {
		t.Error("a maint job with no run was accepted")
	}
}

func TestBackupGrantCarriesMaint(t *testing.T) {
	b := GrantBackup{Job: BackupJobMaint, DatabaseID: "db", Name: "orders", Host: "/var/run/postgresql", Port: 5432,
		Maint: &GrantMaint{RunID: testRunID, Kind: MaintPGAnalyze}}
	if err := b.Validate(); err != nil {
		t.Fatalf("a maint job was refused: %v", err)
	}
	b.Engine = EngineMSSQL
	if err := b.Validate(); err == nil {
		t.Error("SQL Server took a maint job before it has any kinds")
	}
	b.Engine, b.Maint = "", nil
	if err := b.Validate(); err == nil {
		t.Error("a maint job with no run was accepted")
	}
}
