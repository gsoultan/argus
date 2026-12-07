package tunnel

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// The cases live in a file the console's tests read too, so the two
// classifiers cannot drift apart without one of them failing.
type sqlClassCase struct {
	SQL  string   `json:"sql"`
	Want SQLClass `json:"want"`
}

func loadSQLClassCases(t *testing.T) []sqlClassCase {
	t.Helper()
	b, err := os.ReadFile("testdata/sqlclass.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []sqlClassCase
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) < 20 {
		t.Fatalf("only %d cases", len(cases))
	}
	return cases
}

func TestClassifySQL(t *testing.T) {
	for _, tc := range loadSQLClassCases(t) {
		got := ClassifySQL(tc.SQL)
		// The shared cases are what the console sees; the agent's own
		// fields are tested below.
		got.Names, got.Alias, got.Returning, got.IfExists = nil, "", false, false
		if !reflect.DeepEqual(got, tc.Want) {
			t.Errorf("%q\n got  %+v\n want %+v", tc.SQL, got, tc.Want)
		}
	}
}

// What the agent needs to say a statement again: each name in parts, a
// DELETE's alias, whether it returns rows already, DROP … IF EXISTS.
func TestClassifySQLNames(t *testing.T) {
	cases := []struct {
		sql       string
		names     [][]string
		alias     string
		returning bool
		ifExists  bool
	}{
		{"DELETE FROM public.orders o WHERE o.id = 1", [][]string{{"public", "orders"}}, "o", false, false},
		{"DELETE FROM ONLY \"My Orders\" AS m WHERE true", [][]string{{"My Orders"}}, "m", false, false},
		{"DELETE FROM orders WHERE id = 1 RETURNING id", [][]string{{"orders"}}, "", true, false},
		{"DELETE FROM orders USING refunds r WHERE r.order_id = orders.id", [][]string{{"orders"}}, "", false, false},
		{"DROP TABLE IF EXISTS a, \"S\".\"b.c\" CASCADE", [][]string{{"a"}, {"S", "b.c"}}, "", false, true},
		{"TRUNCATE ONLY a, b", [][]string{{"a"}, {"b"}}, "", false, false},
	}
	for _, tc := range cases {
		c := ClassifySQL(tc.sql)
		if !reflect.DeepEqual(c.Names, tc.names) || c.Alias != tc.alias || c.Returning != tc.returning || c.IfExists != tc.ifExists {
			t.Errorf("%q: names %q alias %q returning %v if exists %v", tc.sql, c.Names, c.Alias, c.Returning, c.IfExists)
		}
	}
}

func TestGuardSQL(t *testing.T) {
	cases := []struct {
		sql, confirm string
		code         string
	}{
		{"DELETE FROM orders", "", GuardNoWhere},
		{"DELETE FROM orders", "orders/orders", ""},
		{"DELETE FROM orders", "orders/order", GuardNoWhere},
		{"delete from orders where id = 1", "", ""},
		{"UPDATE orders SET status = 'x'", "", GuardNoWhere},
		{"UPDATE orders SET status = (SELECT s FROM t WHERE t.id = 1)", "", GuardNoWhere},
		{"UPDATE orders SET status = 'x' WHERE id = 1", "", ""},
		{"TRUNCATE orders", "", GuardDrop},
		{"TRUNCATE orders", "orders/orders", ""},
		{"TRUNCATE a, b, c CASCADE", "orders/a, b, c", ""},
		{"TRUNCATE a, b, c, d CASCADE", "orders/a, b, c, d", GuardDrop},
		{"TRUNCATE a, b, c, d CASCADE", "orders/4 tables", ""},
		{"TRUNCATE a, b, c, d CASCADE", "orders/3 tables", GuardDrop},
		{"DROP TABLE orders CASCADE", "", GuardDrop},
		{"DROP TABLE public.orders, refunds", "orders/public.orders, refunds", ""},
		{"DROP SCHEMA billing", "", GuardDrop},
		{"DROP DATABASE orders", "", GuardDropDB},
		{"DROP DATABASE orders", "orders/orders", GuardDropDB},
		{"DROP INDEX orders_status_idx", "", ""},
		// Dropping or emptying a partition loses its rows like a DROP TABLE
		// does; it used to run unasked because only DROP and TRUNCATE were read.
		{"ALTER TABLE events DROP PARTITION p2024_01", "", GuardDrop},
		{"ALTER TABLE events DROP PARTITION p2024_01, p2024_02", "orders/events", ""},
		{"alter table `shop`.`events` truncate partition all", "", GuardDrop},
		{"ALTER TABLE events ON CLUSTER main DROP PARTITION 202401", "orders/events", ""},
		{"ALTER TABLE events DROP DETACHED PARTITION '202401' SETTINGS allow_drop_detached = 1", "", GuardDrop},
		{"ALTER TABLE events DETACH PARTITION events_2024_01", "", ""},
		{"ALTER TABLE events ADD PARTITION (PARTITION p2025 VALUES LESS THAN (2026))", "", ""},
		{"ALTER TABLE events DROP COLUMN note", "", ""},
		{"ALTER TABLE events REORGANIZE PARTITION pmax INTO (PARTITION p1 VALUES LESS THAN (10), PARTITION pmax VALUES LESS THAN MAXVALUE)", "", ""},
		{"SELECT * FROM orders", "", ""},
		{"-- DELETE FROM orders\nSELECT 1", "", ""},
		{"SELECT 'DELETE FROM orders'", "", ""},
		{"WITH gone AS (DELETE FROM orders RETURNING id) SELECT count(*) FROM gone", "", ""},
	}
	for _, tc := range cases {
		g := GuardSQL(ClassifySQL(tc.sql), "orders", tc.confirm)
		code := ""
		if g != nil {
			code = g.Code
			if g.Reason == "" {
				t.Errorf("%q: a refusal with no reason", tc.sql)
			}
		}
		if code != tc.code {
			t.Errorf("%q confirm %q: got %q want %q", tc.sql, tc.confirm, code, tc.code)
		}
	}
}

func FuzzClassifySQL(f *testing.F) {
	for _, s := range []string{"DELETE FROM t", "/* /* */ x */ drop table t", "$a$ $b$ $a$", "e'\\''", `"a""b"`, "((("} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		_ = ClassifySQL(s) // never panics, always ends
	})
}

func TestPGOutsideTransaction(t *testing.T) {
	for sql, want := range map[string]bool{
		"CREATE INDEX CONCURRENTLY ON public.orders (customer_id)":                         true,
		"-- Check first: an index costs every write.\nCREATE INDEX CONCURRENTLY ON t (a);": true,
		"create unique index concurrently t_a on t (a)":                                    true,
		"DROP INDEX CONCURRENTLY t_a":                                                      true,
		"REINDEX (CONCURRENTLY) TABLE t":                                                   true,
		"REINDEX TABLE CONCURRENTLY t":                                                     true,
		"REINDEX DATABASE app":                                                             true,
		"VACUUM (ANALYZE) t":                                                               true,
		"CREATE DATABASE x":                                                                true,
		"ALTER SYSTEM SET work_mem = '64MB'":                                               true,
		"CREATE INDEX t_a ON t (a)":                                                        false,
		"CREATE INDEX concurrently_named ON t (a)":                                         false,
		"DROP INDEX t_a":                                                                   false,
		"REINDEX TABLE t":                                                                  false,
		"SELECT 'CREATE INDEX CONCURRENTLY'":                                               false,
		"ALTER TABLE t ADD COLUMN a int":                                                   false,
		"SELECT 1; VACUUM":                                                                 false,
	} {
		if got := PGOutsideTransaction(sql); got != want {
			t.Errorf("PGOutsideTransaction(%q) = %v, want %v", sql, got, want)
		}
	}
}

// A TRUNCATE gives up its copy in Trash only for its own phrase, and nothing
// else takes that suffix.
func TestTruncateNoCopy(t *testing.T) {
	cases := []struct {
		sql, confirm string
		runs, noCopy bool
	}{
		{"TRUNCATE a, b, c, d CASCADE", "orders/4 tables without a copy", true, true},
		{"TRUNCATE a, b, c, d CASCADE", "orders/4 tables", true, false},
		{"TRUNCATE a", "orders/a without a copy", true, true},
		{"TRUNCATE a", "orders/b without a copy", false, false},
		{"TRUNCATE a", "without a copy", false, false},
		{"DROP TABLE a", "orders/a without a copy", false, false},
		{"DELETE FROM a", "orders/a without a copy", false, false},
	}
	for _, tc := range cases {
		c := ClassifySQL(tc.sql)
		if runs := GuardSQL(c, "orders", tc.confirm) == nil; runs != tc.runs {
			t.Errorf("%q with %q: runs %v, want %v", tc.sql, tc.confirm, runs, tc.runs)
		}
		if got := TruncateNoCopy(c, "orders", tc.confirm); got != tc.noCopy {
			t.Errorf("%q with %q: no copy %v, want %v", tc.sql, tc.confirm, got, tc.noCopy)
		}
	}
}

func TestDiskRoom(t *testing.T) {
	const g = int64(1) << 30
	cases := []struct{ free, size, want int64 }{
		{10 * g, 100 * g, 0},         // a tenth of the disk stays free
		{30 * g, 100 * g, 20 * g},    //
		{3 * g, 8 * g, 1 * g},        // at least 2 GiB stays free
		{1 * g, 8 * g, 0},            // never below zero
		{500 * g, 1000 * g, 400 * g}, //
	}
	for _, tc := range cases {
		if got := DiskRoom(tc.free, tc.size); got != tc.want {
			t.Errorf("DiskRoom(%d, %d) = %d, want %d", tc.free, tc.size, got, tc.want)
		}
	}
}
