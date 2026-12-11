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
		want string
		err  string
	}{
		{MaintPGAnalyze, MaintTarget{}, "ANALYZE", ""},
		{MaintPGAnalyze, MaintTarget{Schema: "public", Table: "payments"}, "ANALYZE public.payments", ""},
		{MaintPGVacuum, MaintTarget{Schema: "public", Table: "order_items"}, "VACUUM (ANALYZE) public.order_items", ""},
		{MaintPGVacuum, MaintTarget{}, "VACUUM (ANALYZE)", ""},
		{MaintPGFreeze, MaintTarget{Schema: "app", Table: "Events"}, `VACUUM (FREEZE, ANALYZE) app."Events"`, ""},
		{MaintPGReindex, MaintTarget{Schema: "public", Table: "orders", Index: "orders_customer_idx"}, "REINDEX INDEX CONCURRENTLY public.orders_customer_idx", ""},
		{MaintPGReindex, MaintTarget{Schema: "public", Table: "orders"}, "REINDEX TABLE CONCURRENTLY public.orders", ""},
		// A name that would end the statement is quoted, never run.
		{MaintPGVacuum, MaintTarget{Schema: "public", Table: `x"; DROP TABLE y; --`}, `VACUUM (ANALYZE) public."x""; DROP TABLE y; --"`, ""},
		{MaintPGReindex, MaintTarget{}, "", "Argus does not rebuild a whole database"},
		{MaintPGVacuum, MaintTarget{Table: "orders"}, "", "name the schema too"},
		{MaintPGVacuum, MaintTarget{Schema: "public"}, "", "name a table"},
		{MaintPGAnalyze, MaintTarget{Schema: "public", Table: "t", Index: "i"}, "", "not an index"},
		{MaintPGVacuum, MaintTarget{Schema: "public", Table: strings.Repeat("a", 64)}, "", "longer than 63"},
		{"pg.cluster", MaintTarget{Schema: "public", Table: "t"}, "", "unknown maintenance kind"},
	}
	for _, c := range cases {
		got, err := MaintText(c.kind, c.t)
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
		"unknown kind":         {RunID: testRunID, Kind: "pg.vacuum_full"},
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
