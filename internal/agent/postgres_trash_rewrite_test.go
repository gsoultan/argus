package agent

import (
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// What runs in place of a DELETE, DROP or TRUNCATE, and what runs as typed.
func TestTrashRewrite(t *testing.T) {
	cases := []struct{ sql, want string }{
		{"DELETE FROM public.orders o WHERE o.id = $1;",
			"WITH argus_deleted AS (\nDELETE FROM public.orders o WHERE o.id = $1\nRETURNING \"o\".*\n)\n" +
				"SELECT id, kind, source, rows, expires FROM argus_trash_fn.keep_rows(E'\"public\".\"orders\"'::regclass, " +
				"(SELECT jsonb_agg(to_jsonb(d)) FROM argus_deleted d))"},
		{"DROP TABLE IF EXISTS a, \"B\" CASCADE",
			"SELECT id, kind, source, rows, expires FROM argus_trash_fn.drop_tables(ARRAY[E'\"a\"', E'\"B\"']::text[], " +
				"ARRAY[to_regclass(E'\"a\"'), to_regclass(E'\"B\"')]::regclass[], true, true)"},
		{"TRUNCATE x.y", "SELECT id, kind, source, rows, expires FROM argus_trash_fn.empty_tables(ARRAY[E'\"x\".\"y\"']::text[], " +
			"ARRAY[to_regclass(E'\"x\".\"y\"')]::regclass[], false, true, NULL)"},
		{"DROP SCHEMA s", "SELECT id, kind, source, rows, expires FROM argus_trash_fn.drop_schemas(ARRAY[E's']::text[], false, false)"},
		// As typed: rows it returns itself, a view, an INSERT.
		{"DELETE FROM orders WHERE id = 1 RETURNING *", ""},
		{"DROP VIEW v", ""},
		{"INSERT INTO t VALUES (1)", ""},
	}
	for _, tc := range cases {
		if got := trashRewrite(tunnel.ClassifySQL(tc.sql), tc.sql, true, -1); got != tc.want {
			t.Errorf("%q\n got  %s\n want %s", tc.sql, got, tc.want)
		}
	}
}

// A TRUNCATE says whether a copy is kept and how much room the disk has.
func TestTrashRewriteTruncateRoom(t *testing.T) {
	const sql = "TRUNCATE a CASCADE"
	c := tunnel.ClassifySQL(sql)
	head := "SELECT id, kind, source, rows, expires FROM argus_trash_fn.empty_tables(ARRAY[E'\"a\"']::text[], " +
		"ARRAY[to_regclass(E'\"a\"')]::regclass[], true, "
	if got, want := trashRewrite(c, sql, true, 5<<30), head+"true, 5368709120)"; got != want {
		t.Errorf("kept, measured:\n got  %s\n want %s", got, want)
	}
	if got, want := trashRewrite(c, sql, false, -1), head+"false, NULL)"; got != want {
		t.Errorf("no copy:\n got  %s\n want %s", got, want)
	}
}
