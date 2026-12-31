package tunnel

import (
	"strings"
	"testing"
)

func TestParseOwnerStatement(t *testing.T) {
	ok := []struct {
		sql  string
		want OwnerStatement
	}{
		{"ALTER TABLE orders ADD COLUMN note text", OwnerStatement{Object: OwnerOfRelation, Name: "orders", What: "ALTER TABLE"}},
		{"alter table if exists only app.orders alter column id set not null;", OwnerStatement{Object: OwnerOfRelation, Schema: "app", Name: "orders", What: "ALTER TABLE"}},
		{`ALTER TABLE "App"."Order Lines" RENAME TO lines`, OwnerStatement{Object: OwnerOfRelation, Schema: "App", Name: "Order Lines", What: "ALTER TABLE"}},
		{"ALTER MATERIALIZED VIEW public.totals OWNER TO app", OwnerStatement{Object: OwnerOfRelation, Schema: "public", Name: "totals", What: "ALTER MATERIALIZED VIEW", NewOwner: "app"}},
		{`alter table only app.orders owner to "App Owner";`, OwnerStatement{Object: OwnerOfRelation, Schema: "app", Name: "orders", What: "ALTER TABLE", NewOwner: "App Owner"}},
		{"ALTER SCHEMA app OWNER TO shop", OwnerStatement{Object: OwnerOfSchema, Name: "app", What: "ALTER SCHEMA", NewOwner: "shop"}},
		{"ALTER TABLE orders RENAME owner TO owner_id", OwnerStatement{Object: OwnerOfRelation, Name: "orders", What: "ALTER TABLE"}},
		{"ALTER TABLE orders RENAME COLUMN owner TO owner_id", OwnerStatement{Object: OwnerOfRelation, Name: "orders", What: "ALTER TABLE"}},
		{"ALTER SEQUENCE orders_id_seq RESTART WITH 1000", OwnerStatement{Object: OwnerOfRelation, Name: "orders_id_seq", What: "ALTER SEQUENCE"}},
		{"ALTER INDEX app.orders_pkey SET (fillfactor = 80)", OwnerStatement{Object: OwnerOfRelation, Schema: "app", Name: "orders_pkey", What: "ALTER INDEX"}},
		{"ALTER SCHEMA app RENAME TO shop", OwnerStatement{Object: OwnerOfSchema, Name: "app", What: "ALTER SCHEMA"}},
		{"ALTER ROLE app SET statement_timeout = '5s'", OwnerStatement{Object: OwnerOfRole, Name: "app", What: "ALTER ROLE"}},
		{"ALTER USER app IN DATABASE shop RESET ALL", OwnerStatement{Object: OwnerOfRole, Name: "app", What: "ALTER ROLE"}},
		{"ALTER POLICY own_rows ON app.orders USING (owner = current_user)", OwnerStatement{Object: OwnerOfRelation, Schema: "app", Name: "orders", What: "ALTER POLICY"}},
		{"COMMENT ON TABLE orders IS 'one row; per order'", OwnerStatement{Object: OwnerOfRelation, Name: "orders", What: "COMMENT ON TABLE"}},
		{"COMMENT ON COLUMN app.orders.total IS 'in cents'", OwnerStatement{Object: OwnerOfRelation, Schema: "app", Name: "orders", What: "COMMENT ON COLUMN"}},
		{"COMMENT ON COLUMN orders.total IS NULL", OwnerStatement{Object: OwnerOfRelation, Name: "orders", What: "COMMENT ON COLUMN"}},
		{"COMMENT ON CONSTRAINT orders_total_check ON app.orders IS 'x'", OwnerStatement{Object: OwnerOfRelation, Schema: "app", Name: "orders", What: "COMMENT ON CONSTRAINT"}},
		{"COMMENT ON SCHEMA app IS 'the shop'", OwnerStatement{Object: OwnerOfSchema, Name: "app", What: "COMMENT ON SCHEMA"}},
		{"GRANT SELECT, UPDATE (total) ON app.orders TO reporting", OwnerStatement{Object: OwnerOfRelation, Schema: "app", Name: "orders", What: "GRANT"}},
		{"GRANT USAGE ON SEQUENCE orders_id_seq TO reporting WITH GRANT OPTION", OwnerStatement{Object: OwnerOfRelation, Name: "orders_id_seq", What: "GRANT"}},
		{"GRANT USAGE ON SCHEMA app TO reporting", OwnerStatement{Object: OwnerOfSchema, Name: "app", What: "GRANT"}},
		{"REVOKE GRANT OPTION FOR SELECT ON TABLE orders FROM reporting CASCADE", OwnerStatement{Object: OwnerOfRelation, Name: "orders", What: "REVOKE"}},
		{"CREATE INDEX ON orders (lower(email)) WHERE deleted_at IS NULL", OwnerStatement{Object: OwnerOfRelation, Name: "orders", What: "CREATE INDEX"}},
		{"CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS orders_ref ON ONLY app.orders USING btree (ref)", OwnerStatement{Object: OwnerOfRelation, Schema: "app", Name: "orders", What: "CREATE INDEX"}},
		{"DROP INDEX CONCURRENTLY IF EXISTS app.orders_ref", OwnerStatement{Object: OwnerOfRelation, Schema: "app", Name: "orders_ref", What: "DROP INDEX"}},
		{"CREATE POLICY own_rows ON orders FOR SELECT USING (true)", OwnerStatement{Object: OwnerOfRelation, Name: "orders", What: "CREATE POLICY"}},
		{"CREATE OR REPLACE TRIGGER stamp BEFORE UPDATE OF total ON app.orders FOR EACH ROW EXECUTE FUNCTION app.stamp()", OwnerStatement{Object: OwnerOfRelation, Schema: "app", Name: "orders", What: "CREATE TRIGGER"}},
		{"DROP TRIGGER IF EXISTS stamp ON app.orders", OwnerStatement{Object: OwnerOfRelation, Schema: "app", Name: "orders", What: "DROP TRIGGER"}},
		{"REFRESH MATERIALIZED VIEW CONCURRENTLY totals", OwnerStatement{Object: OwnerOfRelation, Name: "totals", What: "REFRESH MATERIALIZED VIEW"}},
		{"CREATE TABLE app.orders (id bigint PRIMARY KEY, note text DEFAULT 'a; b')", OwnerStatement{Object: OwnerOfSchema, Name: "app", What: "CREATE TABLE"}},
		{`create unlogged table if not exists "Shop"."Order Lines" (x int);`, OwnerStatement{Object: OwnerOfSchema, Name: "Shop", What: "CREATE TABLE"}},
		{"CREATE TABLE app.orders_2027 PARTITION OF app.orders FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')", OwnerStatement{Object: OwnerOfSchema, Name: "app", What: "CREATE TABLE"}},
		{"-- why\nALTER TABLE orders /* a comment */ ENABLE ROW LEVEL SECURITY ;  ", OwnerStatement{Object: OwnerOfRelation, Name: "orders", What: "ALTER TABLE"}},
	}
	for _, c := range ok {
		got, err := ParseOwnerStatement(c.sql)
		if err != nil {
			t.Errorf("%q: %v", c.sql, err)
			continue
		}
		if got != c.want {
			t.Errorf("%q: got %+v, want %+v", c.sql, got, c.want)
		}
	}

	refused := []struct{ sql, says string }{
		{"", "no statement"},
		{"ALTER TABLE orders ADD x int; DROP TABLE orders", "more than one statement"},
		{"ALTER TABLE orders ADD x int; SET ROLE postgres", "more than one statement"},
		{"SELECT 1", "Argus runs ALTER TABLE"},
		{"UPDATE orders SET total = 0", "Argus runs ALTER TABLE"},
		{"DO $$ BEGIN END $$", "Argus runs ALTER TABLE"},
		{"SET ROLE postgres", "Argus runs ALTER TABLE"},
		{"ALTER SYSTEM SET work_mem = '1GB'", "Argus runs ALTER TABLE"},
		{"ALTER FUNCTION f() OWNER TO app", "Argus runs ALTER TABLE"},
		{"ALTER TABLE orders OWNER TO CURRENT_USER", "name the role"},
		{"ALTER TABLE orders OWNER TO app, ADD x int", "statement of its own"},
		{"ALTER TABLE orders ADD x int, OWNER TO app", "statement of its own"},
		{"ALTER TABLE orders OWNER TO a.b", "more parts"},
		{"ALTER TABLE ALL IN TABLESPACE a SET TABLESPACE b", "ALL is not an object"},
		{"ALTER ROLE app PASSWORD 'x'", "Roles & access"},
		{"ALTER ROLE app SUPERUSER", "Roles & access"},
		{"ALTER ROLE ALL SET work_mem = '1MB'", "ALL is not an object"},
		{"ALTER ROLE CURRENT_USER SET work_mem = '1MB'", "CURRENT_USER is not an object"},
		{"GRANT app TO someone", "Roles & access"},
		{"GRANT SELECT ON ALL TABLES IN SCHEMA app TO reporting", "different owners"},
		{"GRANT SELECT ON a, b TO reporting", "one object at a time"},
		{"GRANT EXECUTE ON FUNCTION f() TO reporting", "FUNCTION is not one of those"},
		{"DROP TABLE orders", "Trash"},
		{"DROP INDEX a, b", "one index at a time"},
		{"COMMENT ON FUNCTION f() IS 'x'", "Argus comments"},
		{"COMMENT ON COLUMN total IS 'x'", "table.column"},
		{"COMMENT ON CONSTRAINT c ON DOMAIN d IS 'x'", "domain"},
		{"ALTER TABLE a.b.c.d ADD x int", "more parts"},
		{"CREATE TABLE t (x int)", "schema.table"},
		{"CREATE TEMP TABLE app.t (x int)", "temporary"},
		{"CREATE UNLOGGED VIEW app.v AS SELECT 1", "Argus runs ALTER TABLE"},
		{"CREATE TABLE a.b.c (x int)", "more parts"},
		{"CREATE TABLE app.t (x int); DROP TABLE app.u", "more than one statement"},
		{"ALTER TABLE " + strings.Repeat("x", 64) + " ADD y int", "not a Postgres name"},
		{"ALTER TABLE orders ADD note text DEFAULT '" + strings.Repeat("x", MaintOwnerMaxSQL) + "'", "longer than"},
	}
	for _, c := range refused {
		_, err := ParseOwnerStatement(c.sql)
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%q: got %v, want a refusal saying %q", c.sql, err, c.says)
		}
	}
}

func TestOwnerRunText(t *testing.T) {
	sql := "ALTER TABLE orders ADD COLUMN note text;"
	stmt, err := ParseOwnerStatement(sql)
	if err != nil {
		t.Fatal(err)
	}
	target := stmt.OwnerTarget("app")
	if target != (MaintTarget{Object: OwnerOfRelation, Schema: "app", Table: "orders"}) {
		t.Fatalf("target %+v", target)
	}
	if target.String() != "app.orders" {
		t.Errorf("String() = %q", target.String())
	}
	text, err := MaintText(MaintPGAsOwner, target, map[string]string{MaintOwnerSQL: sql})
	if err != nil || text != "ALTER TABLE orders ADD COLUMN note text" {
		t.Fatalf("text %q, %v", text, err)
	}
	g := GrantMaint{RunID: "0b0e2a54-8f0e-4a3c-9a43-6a1d0f3c1e2b", Kind: MaintPGAsOwner, Target: target, Options: map[string]string{MaintOwnerSQL: sql}}
	if err := g.Validate(EnginePostgres); err != nil {
		t.Fatal(err)
	}
	if MaintWeight(MaintPGAsOwner) != MaintLocks || !MaintBlocksWhileWaiting(MaintPGAsOwner) {
		t.Error("a run as the owner takes locks, so it always waits for approval and gives up waiting for a lock")
	}

	role, _ := ParseOwnerStatement("ALTER ROLE app SET work_mem = '64MB'")
	if rt := role.OwnerTarget("public"); rt != (MaintTarget{Object: OwnerOfRole, Role: "app"}) || rt.String() != "role app" {
		t.Errorf("role target %+v %q", rt, rt.String())
	}
	schema, _ := ParseOwnerStatement("GRANT USAGE ON SCHEMA shop TO reporting")
	if st := schema.OwnerTarget("public"); st != (MaintTarget{Object: OwnerOfSchema, Schema: "shop"}) || st.String() != "schema shop" {
		t.Errorf("schema target %+v %q", st, st.String())
	}

	// A target that is not what the statement names would have the agent
	// act as the wrong owner: the statement decides, never the target.
	wrong := []MaintTarget{
		{Object: OwnerOfRelation, Schema: "app", Table: "customers"},
		{Object: OwnerOfRole, Role: "orders"},
		{Object: OwnerOfRelation, Table: "orders"},
		{Object: OwnerOfRelation, Schema: "app", Table: "orders", Index: "x"},
		{Object: OwnerOfRelation, Schema: "app", Table: "orders", Role: "postgres"},
	}
	for _, w := range wrong {
		if _, err := MaintText(MaintPGAsOwner, w, map[string]string{MaintOwnerSQL: sql}); err == nil {
			t.Errorf("target %+v was taken for %q", w, sql)
		}
	}
	qualified := "ALTER TABLE shop.orders ADD COLUMN note text"
	if _, err := MaintText(MaintPGAsOwner, MaintTarget{Object: OwnerOfRelation, Schema: "app", Table: "orders"}, map[string]string{MaintOwnerSQL: qualified}); err == nil {
		t.Error("a target in another schema than the statement names was taken")
	}
	if _, err := MaintText(MaintPGAsOwner, target, map[string]string{MaintOwnerSQL: sql, "extra": "1"}); err == nil {
		t.Error("an unknown option was taken")
	}
	if _, err := MaintText(MaintPGVacuum, MaintTarget{Object: OwnerOfRole, Role: "app"}, nil); err == nil {
		t.Error("another kind took an owner's target")
	}
}

// A hand-over runs Argus's own text, built from the names it read, with the
// schema the name was looked for in written out: what the approver reads is
// what runs, and nothing typed beyond the names reaches it.
func TestOwnerHandOverText(t *testing.T) {
	cases := []struct{ sql, schema, want string }{
		{"alter table only orders owner to app;", "public", `ALTER TABLE "public".orders OWNER TO app`},
		{`ALTER TABLE IF EXISTS "Shop"."Order Lines" OWNER TO "App Owner"`, "public", `ALTER TABLE "Shop"."Order Lines" OWNER TO "App Owner"`},
		{"ALTER SEQUENCE orders_id_seq OWNER TO app", "shop", "ALTER SEQUENCE shop.orders_id_seq OWNER TO app"},
		{"ALTER VIEW totals OWNER TO \"user\"", "shop", `ALTER VIEW shop.totals OWNER TO "user"`},
		{"ALTER SCHEMA shop OWNER TO app", "public", "ALTER SCHEMA shop OWNER TO app"},
	}
	for _, c := range cases {
		s, err := ParseOwnerStatement(c.sql)
		if err != nil {
			t.Fatalf("%q: %v", c.sql, err)
		}
		if !s.HandOver() {
			t.Fatalf("%q is not read as a hand-over", c.sql)
		}
		got, err := MaintText(MaintPGAsOwner, s.OwnerTarget(c.schema), map[string]string{MaintOwnerSQL: c.sql})
		if err != nil || got != c.want {
			t.Errorf("%q: %q, %v; want %q", c.sql, got, err, c.want)
		}
	}
}
