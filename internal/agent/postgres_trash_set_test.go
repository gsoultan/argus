//go:build !windows

package agent

import (
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// Emptying many tables that point at each other: one TRUNCATE, every table
// kept, CASCADE's extra tables kept and named, and one call puts them all
// back in an order their foreign keys accept. A table an extension owns is
// never emptied, and refusing it empties nothing.
func TestPostgresTrashEmptiesASet(t *testing.T) {
	dsn, _, _, dbname := pgTest(t)
	superExec(t, dsn, "DROP TABLE IF EXISTS argus_t_set_c, argus_t_set_b, argus_t_set_a, argus_t_set_d, argus_t_set_x CASCADE",
		"DROP EXTENSION IF EXISTS argus_t_ext CASCADE")
	h := openPG(t, tunnel.LevelOwner, nil)
	defer h.close()
	count := func(q string) string { return superQuery(t, dsn, q)[0][0] }
	for i, q := range []string{
		"CREATE TABLE argus_t_set_a (id int PRIMARY KEY)",
		"CREATE TABLE argus_t_set_b (id int PRIMARY KEY, a int REFERENCES argus_t_set_a)",
		// Not in the statement: CASCADE reaches it through b.
		"CREATE TABLE argus_t_set_c (id int PRIMARY KEY, b int REFERENCES argus_t_set_b, up int REFERENCES argus_t_set_c)",
		"CREATE TABLE argus_t_set_d (id int)",
		"INSERT INTO argus_t_set_a SELECT generate_series(1, 5)",
		"INSERT INTO argus_t_set_b SELECT g, g FROM generate_series(1, 5) g",
		"INSERT INTO argus_t_set_c VALUES (1, 1, NULL), (2, 2, 1)",
		"INSERT INTO argus_t_set_d VALUES (1)",
	} {
		if _, _, a := h.run(uint32(100+i), q, 0); a.Type != "done" {
			t.Fatalf("%s: %+v", q, a)
		}
	}

	// Without CASCADE, a table outside the list that points in is refused
	// by Postgres, and nothing is emptied or kept.
	stmt := "TRUNCATE argus_t_set_b, argus_t_set_a"
	_, _, final := h.do(tunnel.PGRequest{ID: 1, Op: "run", SQL: stmt, Confirm: dbname + "/argus_t_set_b, argus_t_set_a"})
	if final.Type != "error" || count("SELECT count(*) FROM argus_t_set_a") != "5" {
		t.Fatalf("without cascade: %+v", final)
	}

	// Four tables: the phrase is the count.
	stmt = "TRUNCATE argus_t_set_b, argus_t_set_a, argus_t_set_d, argus_t_set_a CASCADE"
	_, _, final = h.do(tunnel.PGRequest{ID: 2, Op: "run", SQL: stmt})
	if final.Guard == nil || final.Guard.Confirm != dbname+"/4 tables" {
		t.Fatalf("guard: %+v", final)
	}
	_, _, final = h.do(tunnel.PGRequest{ID: 3, Op: "run", SQL: stmt, Confirm: final.Guard.Confirm})
	if final.Type != "done" || final.Tag != "TRUNCATE TABLE" || len(final.Trash) != 4 || final.Rows != 13 {
		t.Fatalf("truncate set: %+v", final)
	}
	var sources []string
	for _, it := range final.Trash {
		sources = append(sources, it.Source)
	}
	if !strings.Contains(strings.Join(sources, " "), "argus_t_set_c") {
		t.Fatalf("CASCADE's table is not named: %v", sources)
	}
	for _, tb := range []string{"a", "b", "c", "d"} {
		if count("SELECT count(*) FROM argus_t_set_"+tb) != "0" {
			t.Fatalf("argus_t_set_%s not emptied", tb)
		}
	}
	grp := count("SELECT grp FROM argus_trash.items WHERE id = " + itoa64(final.Trash[0].ID))
	if grp == "" || count("SELECT count(*) FROM argus_trash.items WHERE grp = "+grp) != "4" {
		t.Fatalf("not one group: %q", grp)
	}

	// Put all back: parents before children, in one statement.
	_, rows, final := h.run(4, "SELECT * FROM argus_trash_fn.restore_group("+grp+")", 0)
	if final.Type != "done" || len(rows) != 4 {
		t.Fatalf("restore group: %+v %v", final, rows)
	}
	if count("SELECT (SELECT count(*) FROM argus_t_set_a) + (SELECT count(*) FROM argus_t_set_b) + (SELECT count(*) FROM argus_t_set_c) + (SELECT count(*) FROM argus_t_set_d)") != "13" {
		t.Fatal("not all put back")
	}
	_, _, final = h.run(5, "SELECT * FROM argus_trash_fn.restore_group("+grp+")", 0)
	if final.Type != "error" {
		t.Fatalf("restoring a group twice: %+v", final)
	}

	// A table an extension owns stops the whole statement.
	superExec(t, dsn, "CREATE TABLE argus_t_set_x (id int)", "INSERT INTO argus_t_set_x VALUES (1)",
		"GRANT ALL ON argus_t_set_x TO PUBLIC")
	if out := superQuery(t, dsn, "SELECT count(*) FROM pg_available_extensions WHERE name = 'argus_t_ext'"); out[0][0] == "0" {
		// No extension file to install: mark the table as an extension's
		// member the way CREATE EXTENSION would.
		superExec(t, dsn, "CREATE EXTENSION IF NOT EXISTS plpgsql",
			"INSERT INTO pg_depend SELECT 'pg_class'::regclass, 'argus_t_set_x'::regclass, 0, 'pg_extension'::regclass, e.oid, 0, 'e' FROM pg_extension e WHERE e.extname = 'plpgsql'")
		defer superExec(t, dsn, "DELETE FROM pg_depend WHERE objid = 'argus_t_set_x'::regclass AND deptype = 'e'")
	}
	stmt = "TRUNCATE argus_t_set_d, argus_t_set_x"
	_, _, final = h.do(tunnel.PGRequest{ID: 6, Op: "run", SQL: stmt, Confirm: dbname + "/argus_t_set_d, argus_t_set_x"})
	if final.Type != "error" || final.Code != "AR006" || !strings.Contains(final.Error, "extension") {
		t.Fatalf("extension table: %+v", final)
	}
	if count("SELECT count(*) FROM argus_t_set_d") != "1" || count("SELECT count(*) FROM argus_t_set_x") != "1" {
		t.Fatal("refusing emptied something")
	}
}
