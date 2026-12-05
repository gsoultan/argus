package control

import (
	"context"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// CHECK TABLE only reads, but on production it waits for approval like a
// change: a corrupt page makes the server exit, and a large table holds
// others up. Disabling an event waits too. The lists never wait.
func TestMySQLIntegrityWaits(t *testing.T) {
	a, s, _, pg, admin := dbFixture(t)
	ctx := context.Background()
	db, err := s.CreateDatabase(ctx, Database{AssetID: pg.AssetID, Engine: tunnel.EngineMySQL, Name: "shop", Host: "127.0.0.1", Port: 3306}, admin)
	if err != nil {
		t.Fatal(err)
	}
	gate := func(op tunnel.PGAdminOp) *tunnel.PGAnswer {
		return a.statementGate(ctx, admin, db, tunnel.LevelDBA, &tunnel.PGRequest{ID: 1, Op: "admin", Admin: &op})
	}
	for _, k := range []string{tunnel.AdminMySQLIntegrity, tunnel.AdminMySQLEvents} {
		if no := gate(tunnel.PGAdminOp{Kind: k}); no != nil {
			t.Fatalf("%s waited: %+v", k, no)
		}
	}
	no := gate(tunnel.PGAdminOp{Kind: tunnel.AdminMySQLCheck, MyCheck: &tunnel.MySQLCheckSpec{Tables: []string{"orders"}, Quick: true}})
	if no == nil || no.Code != tunnel.GuardNeedsApproval || no.Approve != "CHECK TABLE `shop`.`orders` QUICK" {
		t.Fatalf("a production check did not wait: %+v", no)
	}
	no = gate(tunnel.PGAdminOp{Kind: tunnel.AdminMySQLEventEnable, MyEvent: &tunnel.MySQLEventSpec{Event: "nightly"}})
	if no == nil || no.Approve != "ALTER EVENT `shop`.`nightly` DISABLE" {
		t.Fatalf("disabling an event did not wait: %+v", no)
	}
}
