//go:build !windows

package agent

import (
	"encoding/json"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// The Replication page's slot operations against a real server: a slot
// created there is listed at once as not active, with the WAL it keeps,
// and is gone after a drop. A slot nobody reads keeps WAL for ever, so
// one this test leaves behind is dropped first.
func TestPostgresSlotListCreateDrop(t *testing.T) {
	dsn, _, _, _ := pgTest(t)
	if got := superQuery(t, dsn, "SHOW wal_level"); got[0][0] != "logical" {
		t.Skip("the test server's wal_level is not logical")
	}
	superTry(t, dsn, "SELECT pg_drop_replication_slot('argus_t_slot_l')", "SELECT pg_drop_replication_slot('argus_t_slot_p')")
	t.Cleanup(func() {
		superTry(t, dsn, "SELECT pg_drop_replication_slot('argus_t_slot_l')", "SELECT pg_drop_replication_slot('argus_t_slot_p')")
	})
	h := openPG(t, tunnel.LevelDBA, nil)
	list := func(id uint32) map[string]tunnel.PGCDCSlot {
		a := h.admin(id, tunnel.PGAdminOp{Kind: tunnel.AdminSlotList})
		var slots []tunnel.PGCDCSlot
		if err := json.Unmarshal(a.Admin, &slots); err != nil || a.Type != "admin" {
			t.Fatalf("slot.list: %+v %v", a, err)
		}
		by := map[string]tunnel.PGCDCSlot{}
		for _, s := range slots {
			by[s.Name] = s
		}
		return by
	}
	if a := h.admin(1, tunnel.PGAdminOp{Kind: tunnel.AdminSlotCreate, Name: "argus_t_slot_l", SlotType: "logical"}); a.Type == "error" {
		t.Fatalf("create logical: %+v", a)
	}
	if a := h.admin(2, tunnel.PGAdminOp{Kind: tunnel.AdminSlotCreate, Name: "argus_t_slot_p", SlotType: "physical"}); a.Type == "error" {
		t.Fatalf("create physical: %+v", a)
	}
	got := list(3)
	l, p := got["argus_t_slot_l"], got["argus_t_slot_p"]
	if l.Type != "logical" || l.Plugin != "pgoutput" || l.Active || l.Database == "" {
		t.Fatalf("the logical slot reads %+v", l)
	}
	if p.Type != "physical" || p.Active {
		t.Fatalf("the physical slot reads %+v", p)
	}
	if a := h.admin(4, tunnel.PGAdminOp{Kind: tunnel.AdminSlotCreate, Name: "argus_t_slot_l", SlotType: "logical"}); a.Type != "error" {
		t.Fatal("a second slot of the same name was not refused")
	}
	for i, name := range []string{"argus_t_slot_l", "argus_t_slot_p"} {
		if a := h.admin(uint32(5+i), tunnel.PGAdminOp{Kind: tunnel.AdminSlotDrop, Name: name}); a.Type == "error" {
			t.Fatalf("drop %s: %+v", name, a)
		}
	}
	got = list(7)
	if _, ok := got["argus_t_slot_l"]; ok {
		t.Fatal("the dropped slot is still listed")
	}
}
