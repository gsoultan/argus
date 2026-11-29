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
	// Without a copy changes nothing about an extension's table.
	_, _, final = h.do(tunnel.PGRequest{ID: 7, Op: "run", SQL: stmt, Confirm: dbname + "/argus_t_set_d, argus_t_set_x" + tunnel.NoCopy})
	if final.Type != "error" || final.Code != "AR006" || count("SELECT count(*) FROM argus_t_set_d") != "1" {
		t.Fatalf("extension table without a copy: %+v", final)
	}
}

// No room on the database server's disk for the copy: refused with AR009 and
// nothing emptied; the person may then go ahead without a copy, which keeps
// nothing. What is in the trash can be thrown away early, one item or all,
// by someone who could have removed it, and not by a reader.
func TestPostgresTrashRoomNoCopyAndDiscard(t *testing.T) {
	dsn, _, _, dbname := pgTest(t)
	superExec(t, dsn, "DROP TABLE IF EXISTS argus_t_room_e, argus_t_room_f CASCADE")
	const g = int64(1) << 30
	old := diskSpace
	t.Cleanup(func() { diskSpace = old })
	diskSpace = func(string) (int64, int64) { return 2 * g, 10 * g } // all of it is the reserve

	h := openPG(t, tunnel.LevelOwner, nil)
	defer func() { h.close() }()
	count := func(q string) string { return superQuery(t, dsn, q)[0][0] }
	for i, q := range []string{
		"CREATE TABLE argus_t_room_e (id int)", "CREATE TABLE argus_t_room_f (id int)",
		"INSERT INTO argus_t_room_e SELECT generate_series(1, 50)", "INSERT INTO argus_t_room_f SELECT generate_series(1, 7)",
	} {
		if _, _, a := h.run(uint32(100+i), q, 0); a.Type != "done" {
			t.Fatalf("%s: %+v", q, a)
		}
	}
	stmt := "TRUNCATE argus_t_room_e, argus_t_room_f"
	phrase := dbname + "/argus_t_room_e, argus_t_room_f"
	_, _, final := h.do(tunnel.PGRequest{ID: 1, Op: "run", SQL: stmt, Confirm: phrase})
	if final.Type != "error" || final.Code != tunnel.GuardNoRoom || !strings.Contains(final.Error, "to spare") {
		t.Fatalf("no room: %+v", final)
	}
	if count("SELECT count(*) FROM argus_t_room_e") != "50" {
		t.Fatal("refusing for room emptied something")
	}
	before := count("SELECT count(*) FROM argus_trash.items")
	_, _, final = h.do(tunnel.PGRequest{ID: 2, Op: "run", SQL: stmt, Confirm: phrase + tunnel.NoCopy})
	if final.Type != "done" || final.Tag != "TRUNCATE TABLE" || len(final.Trash) != 0 {
		t.Fatalf("without a copy: %+v", final)
	}
	if count("SELECT count(*) FROM argus_t_room_e") != "0" || count("SELECT count(*) FROM argus_t_room_f") != "0" ||
		count("SELECT count(*) FROM argus_trash.items") != before {
		t.Fatal("without a copy did not empty them, or kept something")
	}

	// Room again: a copy is kept, and can be thrown away early.
	diskSpace = func(string) (int64, int64) { return 50 * g, 100 * g }
	superExec(t, dsn, "INSERT INTO argus_t_room_e SELECT generate_series(1, 5)", "INSERT INTO argus_t_room_f SELECT generate_series(1, 3)")
	_, _, final = h.do(tunnel.PGRequest{ID: 3, Op: "run", SQL: "TRUNCATE argus_t_room_e", Confirm: dbname + "/argus_t_room_e"})
	if final.Type != "done" || len(final.Trash) != 1 {
		t.Fatalf("with room: %+v", final)
	}
	id := itoa64(final.Trash[0].ID)
	kept := count("SELECT kept FROM argus_trash.items WHERE id = " + id)

	// One session at a time for one person: closing one ends their others.
	h.close()
	r := openPG(t, tunnel.LevelRead, nil)
	_, _, rf := r.run(1, "SELECT * FROM argus_trash_fn.discard("+id+")", 0)
	r.close()
	if rf.Type != "error" || count("SELECT count(*) FROM argus_trash.items WHERE id = "+id) != "1" {
		t.Fatalf("a reader threw it away: %+v", rf)
	}
	h = openPG(t, tunnel.LevelOwner, nil)

	_, rows, final := h.run(4, "SELECT * FROM argus_trash_fn.discard("+id+")", 0)
	if final.Type != "done" || len(rows) != 1 {
		t.Fatalf("discard: %+v %v", final, rows)
	}
	if count("SELECT count(*) FROM argus_trash.items WHERE id = "+id) != "0" || count("SELECT count(*) FROM pg_class WHERE oid = to_regclass('"+kept+"')") != "0" {
		t.Fatal("the item or its copy is still there")
	}
	if _, _, again := h.run(5, "SELECT * FROM argus_trash_fn.discard("+id+")", 0); again.Type != "error" {
		t.Fatalf("discarding twice: %+v", again)
	}

	_, _, final = h.do(tunnel.PGRequest{ID: 6, Op: "run", SQL: "TRUNCATE argus_t_room_f", Confirm: dbname + "/argus_t_room_f"})
	if final.Type != "done" || len(final.Trash) != 1 {
		t.Fatalf("second copy: %+v", final)
	}
	if _, rows, final = h.run(7, "SELECT * FROM argus_trash_fn.discard_all()", 0); final.Type != "done" || len(rows) == 0 {
		t.Fatalf("discard all: %+v", final)
	}
	if count("SELECT count(*) FROM argus_trash.items WHERE restored IS NULL AND expires > now()") != "0" {
		t.Fatal("discard all left something the owner level could throw away")
	}
}
