//go:build !windows

package agent

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// MySQL and MariaDB had no Replication panel. A DBA reads the server's
// binary log and the replicas reading it, and, on a replica, its channels,
// and stops and starts a channel's threads as the administrator.
func TestMySQLReplication(t *testing.T) {
	m := newMyService(t)
	root := myRoot(t, m.sock)
	myDB(t, root, "argus_t_repl")
	h := m.mustOpen(t, "argus_t_repl", tunnel.LevelDBA)
	id := uint32(0)
	read := func() tunnel.MySQLReplication {
		t.Helper()
		id++
		a := h.admin(id, tunnel.PGAdminOp{Kind: tunnel.AdminMySQLRepl})
		if a.Type != "admin" {
			t.Fatalf("replication: %+v", a)
		}
		var r tunnel.MySQLReplication
		if err := json.Unmarshal(a.Admin, &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := read()
	if r.ServerID == 0 || r.Flavor == "" {
		t.Fatalf("the server: %+v", r)
	}
	if r.BinaryLog && r.File == "" {
		t.Fatalf("the binary log is on but has no position: %+v", r)
	}
	spec := &tunnel.MySQLReplSpec{Flavor: r.Flavor, Legacy: r.Legacy}
	if len(r.Sources) == 0 {
		// Not a replica: a stop is refused, not sent.
		id++
		if a := h.admin(id, tunnel.PGAdminOp{Kind: tunnel.AdminMySQLReplStop, MyRepl: spec}); a.Type != "error" {
			t.Fatalf("a stop on a server that is no replica: %+v", a)
		}
		if os.Getenv("ARGUS_TEST_MYSQL_REPLICA") != "" {
			t.Fatal("ARGUS_TEST_MYSQL_REPLICA is set but this server replicates from nowhere")
		}
		return
	}
	ch := r.Sources[0]
	if ch.Host == "" || ch.IORunning == "" {
		t.Fatalf("the channel: %+v", ch)
	}
	spec.Channel = ch.Channel
	id++
	if a := h.admin(id, tunnel.PGAdminOp{Kind: tunnel.AdminMySQLReplStop, MyRepl: spec}); a.Type != "admin" {
		t.Fatalf("stop: %+v", a)
	}
	if s := read().Sources[0]; s.IORunning != "No" || s.SQLRunning != "No" || s.LagS != nil {
		t.Fatalf("after stop: %+v", s)
	}
	id++
	if a := h.admin(id, tunnel.PGAdminOp{Kind: tunnel.AdminMySQLReplStart, MyRepl: spec}); a.Type != "admin" {
		t.Fatalf("start: %+v", a)
	}
	for range 50 {
		if s := read().Sources[0]; s.IORunning == "Yes" && s.SQLRunning == "Yes" {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("the channel did not start again: %+v", read().Sources[0])
}

func TestMySQLReplText(t *testing.T) {
	for _, c := range []struct {
		op   tunnel.PGAdminOp
		want string
	}{
		{tunnel.PGAdminOp{Kind: tunnel.AdminMySQLReplStop, MyRepl: &tunnel.MySQLReplSpec{Flavor: tunnel.MyFlavorMySQL}}, "STOP REPLICA"},
		{tunnel.PGAdminOp{Kind: tunnel.AdminMySQLReplStart, MyRepl: &tunnel.MySQLReplSpec{Flavor: tunnel.MyFlavorMySQL, Channel: "east"}}, "START REPLICA FOR CHANNEL 'east'"},
		{tunnel.PGAdminOp{Kind: tunnel.AdminMySQLReplStart, MyRepl: &tunnel.MySQLReplSpec{Flavor: tunnel.MyFlavorMariaDB, Channel: "e'ast"}}, "START REPLICA 'e''ast'"},
		{tunnel.PGAdminOp{Kind: tunnel.AdminMySQLReplStop, MyRepl: &tunnel.MySQLReplSpec{Flavor: tunnel.MyFlavorMySQL, Legacy: true}}, "STOP SLAVE"},
	} {
		if got, err := tunnel.MySQLReplText(&c.op); err != nil || got != c.want {
			t.Errorf("got %q, %v; want %q", got, err, c.want)
		}
	}
	if !myLegacy("8.0.21", false) || myLegacy("8.0.22", false) || myLegacy("8.4.0", false) || !myLegacy("10.4.30-MariaDB", true) || myLegacy("10.11.14-MariaDB-0ubuntu0.24.04.1", true) {
		t.Error("myLegacy")
	}
}
