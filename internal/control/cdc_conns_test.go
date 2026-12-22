package control

import (
	"context"
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// The alert rings once at nine in ten ordinary slots, not on every reading
// above the line, and closes only below eight in ten: a server hovering at
// 90% must not ring and close every five minutes. A reading from an agent
// too old to send connections changes nothing.
func TestWatchConnsRingsOnceAndCloses(t *testing.T) {
	a, s, _, db, _ := dbFixture(t)
	ctx := context.Background()
	key := cdcKey{db.AssetID, db.Port}
	srv := &CDCServer{}
	open := func() int {
		var n int
		if err := s.db(ctx).QueryRow(ctx, `SELECT count(*) FROM console_alerts WHERE subject = $1 AND closed = ''`,
			connsSubject(key)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// max 100, 3 for superusers: 97 ordinary slots; 88 is nine in ten.
	at := func(inUse int) *tunnel.PGConnCount {
		return &tunnel.PGConnCount{VersionNum: 160004, Max: 100, SuperuserReserved: 3, InUse: inUse}
	}
	a.watchConns(ctx, key, db, srv, at(80))
	if srv.ConnsAlerted || open() != 0 {
		t.Fatal("rang at 80 of 97")
	}
	a.watchConns(ctx, key, db, srv, at(90))
	a.watchConns(ctx, key, db, srv, at(95))
	if !srv.ConnsAlerted || open() != 1 {
		t.Fatalf("want one open alert at 90 then 95, have %d (alerted %v)", open(), srv.ConnsAlerted)
	}
	a.watchConns(ctx, key, db, srv, nil)
	a.watchConns(ctx, key, db, srv, at(85))
	if !srv.ConnsAlerted || open() != 1 {
		t.Fatal("closed between eight and nine in ten, or on a reading with no connections")
	}
	a.watchConns(ctx, key, db, srv, at(70))
	if srv.ConnsAlerted || open() != 0 {
		t.Fatalf("still open at 70 of 97: %d", open())
	}
}

// The words say whether Argus's people still get in, and how they could.
func TestConnsAlertText(t *testing.T) {
	c := tunnel.PGConnCount{VersionNum: 160004, Max: 100, SuperuserReserved: 3, Reserved: 3, InUse: 94, ArgusReserved: true}
	sev, title, detail := connsAlertText(c, "db-01")
	if sev != "critical" || !strings.Contains(title, "out of connections") || !strings.Contains(detail, "still get in on the slots kept") {
		t.Fatalf("%s / %s / %s", sev, title, detail)
	}
	c = tunnel.PGConnCount{VersionNum: 160004, Max: 100, SuperuserReserved: 3, InUse: 90}
	if sev, _, detail = connsAlertText(c, "db-01"); sev != "warning" || !strings.Contains(detail, "Keep a few slots for Argus") {
		t.Fatalf("%s / %s", sev, detail)
	}
	c.VersionNum = 150008
	if _, _, detail = connsAlertText(c, "db-01"); !strings.Contains(detail, "for Connections only") {
		t.Fatal(detail)
	}
}
