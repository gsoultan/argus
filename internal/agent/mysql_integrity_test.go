//go:build !windows

package agent

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

func TestMySQLIntegrityText(t *testing.T) {
	s, err := tunnel.MySQLCheckText(&tunnel.MySQLCheckSpec{Tables: []string{"items", "odd`name"}, Quick: true}, "shop")
	if err != nil || s != "CHECK TABLE `shop`.`items`, `shop`.`odd``name` QUICK" {
		t.Fatalf("%q %v", s, err)
	}
	if _, err := tunnel.MySQLCheckText(&tunnel.MySQLCheckSpec{}, "shop"); err == nil {
		t.Fatal("checked nothing")
	}
	if _, err := tunnel.MySQLCheckText(&tunnel.MySQLCheckSpec{Tables: []string{"a\nb"}}, "shop"); err == nil {
		t.Fatal("took a newline")
	}
	e, _ := tunnel.MySQLEventText(&tunnel.MySQLEventSpec{Event: "nightly", Enabled: false}, "shop")
	if e != "ALTER EVENT `shop`.`nightly` DISABLE" {
		t.Fatal(e)
	}
	op := tunnel.PGAdminOp{Kind: tunnel.AdminMySQLCheck}
	if !op.Mutates() || !tunnel.MySQLAdminKind(op.Kind) || !tunnel.MySQLAdminRead(tunnel.AdminMySQLEvents) {
		t.Fatal("a check is gated like a change; the reads are reads")
	}
}

// MySQL and MariaDB had no Integrity or Events panel. Against a real
// server: the tables and events of this schema are listed, CHECK TABLE
// runs on them and only them, an event is disabled and enabled again, and
// each change is recorded.
func TestMySQLIntegrityAndEvents(t *testing.T) {
	m := newMyService(t)
	root := myRoot(t, m.sock)
	myDB(t, root, "argus_t_int")
	myDB(t, root, "argus_t_int_other")
	myExec(t, root, "CREATE VIEW argus_t_int.v AS SELECT id FROM argus_t_int.items",
		"CREATE EVENT argus_t_int.nightly ON SCHEDULE EVERY 1 DAY STARTS '2030-01-01 03:00:00' DO DELETE FROM argus_t_int.items WHERE id > 100",
		"CREATE EVENT argus_t_int_other.theirs ON SCHEDULE EVERY 1 DAY DO SELECT 1")
	h, err := m.open(t, "ana_sari", "argus_t_int", tunnel.LevelDBA, nil)
	if err != nil {
		t.Fatal(err)
	}

	a := h.admin(1, tunnel.PGAdminOp{Kind: tunnel.AdminMySQLIntegrity})
	var v tunnel.MySQLIntegrity
	if a.Type != "admin" || json.Unmarshal(a.Admin, &v) != nil {
		t.Fatalf("integrity: %+v", a)
	}
	names := []string{}
	for _, x := range v.Tables {
		names = append(names, x.Name+":"+x.Kind)
	}
	if !slices.Equal(names, []string{"items:table", "v:view"}) || v.Tables[0].Engine != "InnoDB" {
		t.Fatalf("tables %v", v.Tables)
	}

	a = h.admin(2, tunnel.PGAdminOp{Kind: tunnel.AdminMySQLCheck, MyCheck: &tunnel.MySQLCheckSpec{Tables: []string{"items", "v"}}})
	var c tunnel.MySQLCheckResult
	if a.Type != "admin" || json.Unmarshal(a.Admin, &c) != nil {
		t.Fatalf("check: %+v", a)
	}
	ok := 0
	for _, r := range c.Rows {
		if r.MsgType == "status" && r.Text == "OK" {
			ok++
		}
	}
	if ok != 2 || c.Rows[0].Table != "items" {
		t.Fatalf("check rows %+v", c.Rows)
	}
	// Only this schema's tables: another one's is refused before anything runs.
	if a := h.admin(3, tunnel.PGAdminOp{Kind: tunnel.AdminMySQLCheck, MyCheck: &tunnel.MySQLCheckSpec{Tables: []string{"argus_t_int_other.items"}}}); a.Type != "error" || !strings.Contains(a.Error, "not a table in argus_t_int") {
		t.Fatalf("another schema: %+v", a)
	}

	a = h.admin(4, tunnel.PGAdminOp{Kind: tunnel.AdminMySQLEvents})
	var ev tunnel.MySQLEvents
	if a.Type != "admin" || json.Unmarshal(a.Admin, &ev) != nil {
		t.Fatalf("events: %+v", a)
	}
	if len(ev.Events) != 1 || ev.Events[0].Name != "nightly" || ev.Events[0].Status != "ENABLED" || ev.Events[0].Schedule != "every 1 DAY" || ev.Scheduler == "" {
		t.Fatalf("events %+v", ev)
	}
	if a := h.admin(5, tunnel.PGAdminOp{Kind: tunnel.AdminMySQLEventEnable, MyEvent: &tunnel.MySQLEventSpec{Event: "theirs"}}); a.Type != "error" {
		t.Fatalf("another schema's event: %+v", a)
	}
	if a := h.admin(6, tunnel.PGAdminOp{Kind: tunnel.AdminMySQLEventEnable, MyEvent: &tunnel.MySQLEventSpec{Event: "nightly"}}); a.Type != "admin" {
		t.Fatalf("disable: %+v", a)
	}
	var status string
	_ = root.QueryRow("SELECT STATUS FROM information_schema.EVENTS WHERE EVENT_SCHEMA = 'argus_t_int'").Scan(&status)
	if status != "DISABLED" {
		t.Fatalf("status %s", status)
	}
	if !mysqlRecorded(t, m.dir, "ALTER EVENT `argus_t_int`.`nightly` DISABLE") || !mysqlRecorded(t, m.dir, "CHECK TABLE `argus_t_int`.`items`, `argus_t_int`.`v`") {
		t.Fatal("not recorded")
	}
	// Below DBA the agent refuses, against the signed grant.
	h2, err := m.open(t, "ana_sari", "argus_t_int", tunnel.LevelWrite, nil)
	if err != nil {
		t.Fatal(err)
	}
	if a := h2.admin(1, tunnel.PGAdminOp{Kind: tunnel.AdminMySQLIntegrity}); a.Code != "42501" {
		t.Fatalf("at write: %+v", a)
	}
}
