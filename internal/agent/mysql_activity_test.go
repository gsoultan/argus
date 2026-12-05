//go:build !windows

package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// MySQL and MariaDB had no Activity & locks: a DBA could not see who held
// the lock a statement waited on, nor end that connection, because the
// person's argus- user sees its own threads only. The agent reads and ends
// them as the administrator, and only threads in this schema or blocking one
// in it.
func TestMySQLActivityAndKill(t *testing.T) {
	sock, port := myTest(t)
	root := myRoot(t, sock)
	dir := t.TempDir()
	svc := MySQL(MySQLConfig{StoreConfig: StoreConfig{Verifier: &tunnel.GrantVerifier{Host: "db-01"}, RecordDir: dir}, Sockets: []string{sock}})
	m := myService{svc: svc, dir: dir, sock: sock, port: port}
	myDB(t, root, "argus_t_act")
	myDB(t, root, "argus_t_act_other")

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	conn := func(db string) (*sql.Conn, int64) {
		w := mysqlWay{socket: sock, user: "root"}
		pool := w.open("root", "", db)
		t.Cleanup(func() { _ = pool.Close() })
		c, err := pool.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		var id int64
		if err := c.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&id); err != nil {
			t.Fatal(err)
		}
		return c, id
	}
	holder, holderID := conn("argus_t_act")
	waiter, waiterID := conn("argus_t_act")
	_, elsewhereID := conn("argus_t_act_other")
	for _, q := range []string{"START TRANSACTION", "UPDATE items SET name = 'held' WHERE id = 1"} {
		if _, err := holder.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	waited := make(chan error, 1)
	go func() {
		_, err := waiter.ExecContext(ctx, "UPDATE items SET name = 'waits' WHERE id = 1")
		waited <- err
	}()

	read := m.mustOpen(t, "argus_t_act", tunnel.LevelRead)
	if a := read.admin(1, tunnel.PGAdminOp{Kind: tunnel.AdminMySQLActivity}); a.Type != "error" || a.Code != "42501" {
		t.Fatalf("activity below DBA: %+v", a)
	}

	h := m.mustOpen(t, "argus_t_act", tunnel.LevelDBA)
	var act tunnel.MySQLActivity
	for range 50 {
		a := h.admin(2, tunnel.PGAdminOp{Kind: tunnel.AdminMySQLActivity})
		if a.Type != "admin" {
			t.Fatalf("activity: %+v", a)
		}
		act = tunnel.MySQLActivity{}
		if err := json.Unmarshal(a.Admin, &act); err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(act.Threads, func(x tunnel.MySQLThread) bool { return x.ID == waiterID && len(x.BlockedBy) > 0 }) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	byID := map[int64]tunnel.MySQLThread{}
	for _, x := range act.Threads {
		byID[x.ID] = x
	}
	if w := byID[waiterID]; !slices.Equal(w.BlockedBy, []int64{holderID}) {
		t.Fatalf("the waiter is blocked by %v, want %d; missing %v; threads %+v", w.BlockedBy, holderID, act.Missing, act.Threads)
	}
	if hd := byID[holderID]; hd.TrxS == 0 || hd.TrxRows == 0 {
		t.Fatalf("the holder's transaction: %+v", hd)
	}
	if _, ok := byID[elsewhereID]; ok {
		t.Fatal("a thread in another schema, blocking nobody here, was listed")
	}
	if !slices.ContainsFunc(act.Threads, func(x tunnel.MySQLThread) bool { return x.Yours }) {
		t.Fatal("the session's own connection is not marked")
	}
	if act.Threads[0].ID != waiterID {
		t.Fatalf("the blocked thread is not first: %+v", act.Threads[0])
	}

	// Out of reach: another schema's thread.
	if a := h.admin(3, tunnel.PGAdminOp{Kind: tunnel.AdminMySQLKill, MyKill: &tunnel.MySQLKillSpec{Thread: elsewhereID}}); a.Type != "error" ||
		!strings.Contains(a.Error, "not working in this database") {
		t.Fatalf("killing a thread elsewhere: %+v", a)
	}
	// The preview names the statement and runs nothing.
	a := h.admin(4, tunnel.PGAdminOp{Kind: tunnel.AdminMySQLKill, Preview: true, MyKill: &tunnel.MySQLKillSpec{Thread: holderID}})
	if a.Type != "admin" || !strings.Contains(string(a.Admin), "KILL CONNECTION ") {
		t.Fatalf("preview: %+v", a)
	}
	// Ending the holder rolls its transaction back, and the waiter goes on.
	if a := h.admin(5, tunnel.PGAdminOp{Kind: tunnel.AdminMySQLKill, MyKill: &tunnel.MySQLKillSpec{Thread: holderID}}); a.Type != "admin" || a.Tag != "KILL" {
		t.Fatalf("kill: %+v", a)
	}
	select {
	case err := <-waited:
		if err != nil {
			t.Fatalf("the waiter: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the waiter is still blocked")
	}
	if !slices.ContainsFunc(h.rec, func(r tunnel.PGRecord) bool {
		return r.Kind == "admin" && r.Request == 5 && strings.HasPrefix(r.SQL, "KILL CONNECTION ")
	}) {
		t.Fatal("the kill was not recorded before it ran")
	}
}
