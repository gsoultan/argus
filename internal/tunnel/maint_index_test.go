package tunnel

import (
	"strings"
	"testing"
)

// The console's preview (web/src/lib/indexes/owner.test.ts) checks the
// same texts, so what a DBA reads before asking is what is approved and run.
func TestMaintIndexText(t *testing.T) {
	cols := func(c ...MaintIndexColumn) MaintIndexSpec { return MaintIndexSpec{Columns: c} }
	cases := []struct {
		name string
		kind string
		t    MaintTarget
		opts map[string]string
		want string
		err  string
	}{
		{"plain", MaintPGCreateIndex, MaintTarget{Schema: "public", Table: "orders", Index: "orders_customer_id_idx"},
			MaintIndexOptions(cols(MaintIndexColumn{Name: "customer_id"})),
			"CREATE INDEX CONCURRENTLY orders_customer_id_idx ON public.orders USING btree (customer_id)", ""},
		{"unique, desc, include, quoted", MaintPGCreateIndex, MaintTarget{Schema: "App", Table: "order", Index: "by_when"},
			MaintIndexOptions(MaintIndexSpec{Columns: []MaintIndexColumn{{Name: "tenant"}, {Name: "createdAt", Desc: true}},
				Include: []string{"desc"}, Unique: true}),
			`CREATE UNIQUE INDEX CONCURRENTLY by_when ON "App"."order" USING btree (tenant, "createdAt" DESC) INCLUDE ("desc")`, ""},
		{"gin", MaintPGCreateIndex, MaintTarget{Schema: "public", Table: "docs", Index: "docs_body_idx"},
			MaintIndexOptions(MaintIndexSpec{Columns: []MaintIndexColumn{{Name: "body"}}, Method: "gin"}),
			"CREATE INDEX CONCURRENTLY docs_body_idx ON public.docs USING gin (body)", ""},
		// A name that would end the statement is quoted, never run.
		{"injection in a column", MaintPGCreateIndex, MaintTarget{Schema: "public", Table: "t", Index: "i"},
			MaintIndexOptions(cols(MaintIndexColumn{Name: `a); DROP TABLE t; --`})),
			`CREATE INDEX CONCURRENTLY i ON public.t USING btree ("a); DROP TABLE t; --")`, ""},
		{"no columns", MaintPGCreateIndex, MaintTarget{Schema: "public", Table: "t", Index: "i"},
			map[string]string{"columns": "[]"}, "", "at least one column"},
		{"no name", MaintPGCreateIndex, MaintTarget{Schema: "public", Table: "t"},
			MaintIndexOptions(cols(MaintIndexColumn{Name: "a"})), "", "its own name"},
		{"twice", MaintPGCreateIndex, MaintTarget{Schema: "public", Table: "t", Index: "i"},
			MaintIndexOptions(MaintIndexSpec{Columns: []MaintIndexColumn{{Name: "a"}}, Include: []string{"a"}}), "", "named twice"},
		{"unknown method", MaintPGCreateIndex, MaintTarget{Schema: "public", Table: "t", Index: "i"},
			map[string]string{"columns": `[{"name":"a"}]`, "method": "btree (a); DROP TABLE t; --"}, "", "not an index method"},
		{"a WHERE is never taken", MaintPGCreateIndex, MaintTarget{Schema: "public", Table: "t", Index: "i"},
			map[string]string{"columns": `[{"name":"a"}]`, "where": "pg_sleep(1) IS NULL"}, "", "not something Argus sets"},
		{"an expression is never taken", MaintPGCreateIndex, MaintTarget{Schema: "public", Table: "t", Index: "i"},
			map[string]string{"columns": `[{"name":"a","expr":"lower(a)"}]`}, "", "list of names"},
		{"unique hash", MaintPGCreateIndex, MaintTarget{Schema: "public", Table: "t", Index: "i"},
			MaintIndexOptions(MaintIndexSpec{Columns: []MaintIndexColumn{{Name: "a"}}, Method: "hash", Unique: true}), "", "B-tree"},
		{"gin desc", MaintPGCreateIndex, MaintTarget{Schema: "public", Table: "t", Index: "i"},
			MaintIndexOptions(MaintIndexSpec{Columns: []MaintIndexColumn{{Name: "a", Desc: true}}, Method: "gin"}), "", "descending"},
		{"drop", MaintPGDropIndex, MaintTarget{Schema: "public", Index: "orders_old_idx"}, nil,
			"DROP INDEX CONCURRENTLY public.orders_old_idx", ""},
		{"drop quoted", MaintPGDropIndex, MaintTarget{Schema: "app", Index: "Order Idx"}, nil,
			`DROP INDEX CONCURRENTLY app."Order Idx"`, ""},
		{"drop with a table", MaintPGDropIndex, MaintTarget{Schema: "public", Table: "t", Index: "i"}, nil, "", "name the index"},
		{"drop with options", MaintPGDropIndex, MaintTarget{Schema: "public", Index: "i"}, map[string]string{"cascade": "true"}, "", "no options"},
		{"line break", MaintPGDropIndex, MaintTarget{Schema: "public", Index: "a\nb"}, nil, "", "line break"},
	}
	for _, c := range cases {
		got, err := MaintText(c.kind, c.t, c.opts)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: error %v, want one saying %q", c.name, err, c.err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s = %q, %v; want %q", c.name, got, err, c.want)
		}
	}
}

func TestMaintIndexWeights(t *testing.T) {
	if MaintWeight(MaintPGCreateIndex) != MaintHeavy || !MaintIsChange(MaintPGCreateIndex) {
		t.Error("creating an index is a change that waits where changes do")
	}
	if MaintWeight(MaintPGDropIndex) != MaintDrops {
		t.Error("dropping an index always waits for an approver")
	}
	if MaintBlocksWhileWaiting(MaintPGCreateIndex) || MaintBlocksWhileWaiting(MaintPGDropIndex) {
		t.Error("a concurrent build or drop blocks nobody while it waits, so it must not run under a lock timeout")
	}
}
