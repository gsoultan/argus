//go:build !windows

package agent

import (
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// The console explains a MySQL or SQL Server statement through the session,
// as ordinary statements. SQL Server's SET SHOWPLAN_ALL is a batch of its
// own and must hold on the session's connection for the next one, and its
// plan comes back as rows; MySQL's tree is one cell of several lines.
func TestExplainThroughTheSession(t *testing.T) {
	t.Run("sqlserver", func(t *testing.T) {
		m := newMSService(t)
		pw, port := msTest(t)
		root := msRoot(t, pw, port)
		msDB(t, root, "argus_t_xp")
		h := m.mustOpen(t, "argus_t_xp", tunnel.LevelWrite)
		if _, _, a := h.run(1, "SET SHOWPLAN_ALL ON", 1); a.Type != "done" {
			t.Fatalf("SET SHOWPLAN_ALL ON: %+v", a)
		}
		cols, rows, a := h.run(2, "DELETE FROM items WHERE id > 1", 100)
		if a.Type != "done" || len(rows) < 2 || len(cols) < 13 || cols[4].Name != "PhysicalOp" {
			t.Fatalf("the plan: %+v %d rows, cols %+v", a, len(rows), cols)
		}
		if _, _, a := h.run(3, "SET SHOWPLAN_ALL OFF", 1); a.Type != "done" {
			t.Fatalf("SET SHOWPLAN_ALL OFF: %+v", a)
		}
		_, rows, _ = h.run(4, "SELECT COUNT(*) FROM items", 1)
		if len(rows) != 1 || rows[0][0] == nil || *rows[0][0] != "3" {
			t.Fatalf("the DELETE ran under SHOWPLAN: %v", rows)
		}
	})
	t.Run("mysql", func(t *testing.T) {
		m := newMyService(t)
		root := myRoot(t, m.sock)
		myDB(t, root, "argus_t_xp")
		h := m.mustOpen(t, "argus_t_xp", tunnel.LevelRead)
		var v string
		if _, rows, _ := h.run(1, "SELECT VERSION()", 1); len(rows) == 1 && rows[0][0] != nil {
			v = *rows[0][0]
		}
		q := "EXPLAIN FORMAT=TREE SELECT * FROM items WHERE name = 'two'"
		want := "-> Filter"
		if strings.Contains(strings.ToLower(v), "mariadb") {
			q, want = "EXPLAIN FORMAT=JSON SELECT * FROM items WHERE name = 'two'", `"query_block"`
		}
		_, rows, a := h.run(2, q, 100)
		if a.Type != "done" || len(rows) != 1 || rows[0][0] == nil || !strings.Contains(*rows[0][0], want) {
			t.Fatalf("%s: %+v %v", q, a, rows)
		}
	})
}
