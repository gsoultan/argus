package control

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

var cdcT0 = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

func cdcAt(d time.Duration) *time.Time { t := cdcT0.Add(d); return &t }

// A slot that loses its reader keeps the reader's name and is idle from the
// last time it was seen read, not from when the watch noticed; a slot never
// seen read is idle from its first sighting. Growth comes from the last two
// readings.
func TestCDCNextKeepsTheLastReader(t *testing.T) {
	read := tunnel.PGCDCSlot{Name: "debezium_orders", Type: "logical", Active: true, RetainedBytes: 1 << 20,
		ReaderApp: "Debezium", ReaderAddr: "10.0.4.12", ReaderUser: "cdc"}
	s := cdcNext(CDCSlot{}, false, read, cdcT0)
	if s.FirstSeen != cdcT0 || s.LastReadAt == nil || s.IdleSince != nil || s.ReaderApp != "Debezium" {
		t.Fatalf("first reading: %+v", s)
	}
	gone := tunnel.PGCDCSlot{Name: "debezium_orders", Type: "logical", RetainedBytes: 1<<20 + 600<<20}
	s = cdcNext(s, true, gone, cdcT0.Add(30*time.Minute))
	if s.Active || s.IdleSince == nil || !s.IdleSince.Equal(cdcT0) {
		t.Fatalf("idle since %v, want the last read at %v", s.IdleSince, cdcT0)
	}
	if s.ReaderApp != "Debezium" || s.ReaderAddr != "10.0.4.12" {
		t.Errorf("the last reader was forgotten: %+v", s)
	}
	if s.GrowthBPH != 1200<<20 {
		t.Errorf("growth %d bytes/h, want %d", s.GrowthBPH, int64(1200<<20))
	}
	// Still idle: the start does not move.
	s = cdcNext(s, true, gone, cdcT0.Add(time.Hour))
	if !s.IdleSince.Equal(cdcT0) {
		t.Errorf("idle since moved to %v", s.IdleSince)
	}

	never := cdcNext(CDCSlot{}, false, tunnel.PGCDCSlot{Name: "orphan"}, cdcT0)
	if never.IdleSince == nil || !never.IdleSince.Equal(cdcT0) || never.LastReadAt != nil {
		t.Errorf("never read: %+v", never)
	}
}

// A slot dropped and made again under the same name is a new slot, not the
// old one's history.
func TestCDCMergeGoneAndBack(t *testing.T) {
	known := []CDCSlot{
		{Name: "a", FirstSeen: cdcT0, LastReadAt: cdcAt(0), ReaderApp: "old"},
		{Name: "b", FirstSeen: cdcT0},
		{Name: "c", FirstSeen: cdcT0, GoneAt: cdcAt(0)},
	}
	now := cdcT0.Add(8 * 24 * time.Hour)
	out := cdcMerge(known, []tunnel.PGCDCSlot{{Name: "b"}}, now)
	if len(out) != 2 || out[0].Name != "a" || out[1].Name != "b" {
		t.Fatalf("got %+v; a gone a week ago should fall off, a just gone should stay", out)
	}
	if out[0].GoneAt == nil || !out[0].GoneAt.Equal(now) || out[0].Active {
		t.Errorf("a is gone now: %+v", out[0])
	}
	back := cdcMerge(out, []tunnel.PGCDCSlot{{Name: "a"}}, now.Add(time.Hour))
	if back[0].GoneAt != nil || back[0].ReaderApp != "" || !back[0].FirstSeen.Equal(now.Add(time.Hour)) {
		t.Errorf("a slot made again carried the old one's history: %+v", back[0])
	}
}

func TestCDCWant(t *testing.T) {
	set := DefaultCDCSettings
	now := cdcT0.Add(time.Hour)
	cases := []struct {
		name string
		s    CDCSlot
		want string
	}{
		{"read", CDCSlot{Active: true}, ""},
		{"idle past the limit", CDCSlot{IdleSince: cdcAt(0)}, "idle"},
		{"idle under the limit", CDCSlot{IdleSince: cdcAt(45 * time.Minute)}, ""},
		{"read but keeping too much", CDCSlot{Active: true, RetainedBytes: 11 << 30}, "idle"},
		{"lost", CDCSlot{Active: true, WalStatus: "lost"}, "lost"},
		{"quiet", CDCSlot{IdleSince: cdcAt(0), QuietUntil: cdcAt(2 * time.Hour)}, ""},
		{"quiet that ran out", CDCSlot{IdleSince: cdcAt(0), QuietUntil: cdcAt(30 * time.Minute)}, "idle"},
		// Quiet never hides that a slot can never resume.
		{"quiet but lost", CDCSlot{WalStatus: "lost", QuietUntil: cdcAt(2 * time.Hour)}, "lost"},
		{"a replica's", CDCSlot{Replica: true, IdleSince: cdcAt(0)}, ""},
		{"gone", CDCSlot{GoneAt: cdcAt(0), IdleSince: cdcAt(0)}, ""},
	}
	for _, c := range cases {
		if got := cdcWant(c.s, set, now); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// Slots keep overlapping WAL, so the fastest-growing one sets the rate.
func TestCDCHoursLeft(t *testing.T) {
	srv := CDCServer{WalDisk: 100 << 30, WalFree: 10 << 30, Slots: []CDCSlot{
		{GrowthBPH: 1 << 30}, {GrowthBPH: 2 << 30}, {GrowthBPH: 9 << 30, GoneAt: cdcAt(0)}}}
	if h := cdcHoursLeft(srv); h == nil || *h != 5 {
		t.Errorf("hours left %v, want 5", h)
	}
	srv.Slots = []CDCSlot{{GrowthBPH: -1 << 20}}
	if h := cdcHoursLeft(srv); h != nil {
		t.Errorf("a shrinking slot gave %v hours", *h)
	}
	if h := cdcHoursLeft(CDCServer{WalFree: 1, Slots: []CDCSlot{{GrowthBPH: 1}}}); h != nil {
		t.Error("an unmeasured disk gave hours")
	}
}

// The guard drops only with an admin's say-so, only when the disk is about
// to fill, only a slot nobody has read for long enough, and never a
// replica's; of those, the one keeping the most.
func TestCDCGuardVictim(t *testing.T) {
	now := cdcT0.Add(48 * time.Hour)
	set := DefaultCDCSettings
	set.Guard = true
	srv := CDCServer{Settings: set, Slots: []CDCSlot{
		{Name: "read", Active: true, RetainedBytes: 90 << 30},
		{Name: "replica", Replica: true, IdleSince: cdcAt(0), RetainedBytes: 80 << 30},
		{Name: "recent", IdleSince: cdcAt(40 * time.Hour), RetainedBytes: 70 << 30},
		{Name: "small", IdleSince: cdcAt(0), RetainedBytes: 1 << 30},
		{Name: "big", IdleSince: cdcAt(0), RetainedBytes: 20 << 30},
	}}
	one, three := 1.0, 3.0
	if v := cdcGuardVictim(srv, &one, now); v == nil || v.Name != "big" {
		t.Fatalf("victim %+v, want big", v)
	}
	if v := cdcGuardVictim(srv, &three, now); v != nil {
		t.Errorf("dropped %s with 3 h left and the guard at 2 h", v.Name)
	}
	if v := cdcGuardVictim(srv, nil, now); v != nil {
		t.Errorf("dropped %s on a disk that is not filling", v.Name)
	}
	srv.Settings.Guard = false
	if v := cdcGuardVictim(srv, &one, now); v != nil {
		t.Errorf("dropped %s with the guard off", v.Name)
	}
}

func TestCDCAlertText(t *testing.T) {
	now := cdcT0.Add(2*time.Hour + 10*time.Minute)
	s := CDCSlot{Name: "debezium_orders", IdleSince: cdcAt(0), RetainedBytes: 42 << 30, ReaderApp: "Debezium", ReaderAddr: "10.0.4.12"}
	sev, title, detail := cdcAlertText(s, DefaultCDCSettings, "db-01", nil, now)
	if sev != "warning" || title != "Slot debezium_orders on db-01 has had no reader for 2 h 10 m" {
		t.Errorf("%s %q", sev, title)
	}
	if want := "last read by Debezium at 10.0.4.12"; !strings.Contains(detail, want) {
		t.Errorf("detail %q lacks %q", detail, want)
	}
	h := 6.0
	if sev, _, detail := cdcAlertText(s, DefaultCDCSettings, "db-01", &h, now); sev != "critical" || !strings.Contains(detail, "about 6 hours") {
		t.Errorf("a disk 6 h from full: %s %q", sev, detail)
	}
	s.WalStatus = "lost"
	if sev, title, _ := cdcAlertText(s, DefaultCDCSettings, "db-01", nil, now); sev != "critical" || !strings.Contains(title, "is lost") {
		t.Errorf("lost: %s %q", sev, title)
	}
}

func TestCDCSettingsValidate(t *testing.T) {
	if err := DefaultCDCSettings.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []func(*CDCSettings){
		func(s *CDCSettings) { s.IdleMin = 4 },
		func(s *CDCSettings) { s.KeepGB = 0 },
		func(s *CDCSettings) { s.FullH = 721 },
		func(s *CDCSettings) { s.GuardFullH = 49 },
		func(s *CDCSettings) { s.GuardIdleH = 0 },
	} {
		s := DefaultCDCSettings
		bad(&s)
		if s.Validate() == nil {
			t.Errorf("%+v passed", s)
		}
	}
}

// Slots belong to a server, so two Argus databases on one Postgres are one
// server to watch, and another port is another server.
func TestCDCGroups(t *testing.T) {
	g := cdcGroups([]Database{
		{AssetID: "a", Port: 5432, Name: "orders", Engine: "postgres"},
		{AssetID: "a", Port: 5432, Name: "billing", Engine: "postgres"},
		{AssetID: "a", Port: 5433, Name: "orders", Engine: "postgres"},
	})
	if len(g) != 2 || len(g[cdcKey{"a", 5432}]) != 2 {
		t.Errorf("%+v", g)
	}
}

// What the panel reads is what the watch stored; quieting a slot needs the
// DBA level, and only an admin turns the disk guard on.
func TestCDCRoutes(t *testing.T) {
	a, s, h, db, _ := dbFixture(t)
	ctx := context.Background()
	k := cdcKey{db.AssetID, db.Port}
	if err := s.ensureCDCServer(ctx, k); err != nil {
		t.Fatal(err)
	}
	reading := &tunnel.PGCDCStatus{Version: "16.4", WalLevel: "logical", MaxSlots: 10, KeepLimitBytes: -1,
		WalFreeBytes: 50 << 30, WalDiskBytes: 100 << 30, Unkeyed: []string{"orders: public.audit"}}
	srv := CDCServer{Slots: cdcMerge(nil, []tunnel.PGCDCSlot{
		{Name: "debezium_orders", Type: "logical", Plugin: "pgoutput", Active: true, RetainedBytes: 42 << 30, ReaderAddr: db.Hostname},
	}, time.Now().Add(-time.Hour))}
	if err := s.saveCDCReading(ctx, k, reading, srv, time.Now()); err != nil {
		t.Fatal(err)
	}

	var view struct {
		cdcView
		Slots []CDCSlot `json:"slots"`
	}
	w := do(t, h, http.MethodGet, "/api/v1/databases/"+db.ID+"/cdc", "admin-token", "")
	if w.Code != http.StatusOK {
		t.Fatalf("get: %d %s", w.Code, w.Body)
	}
	_ = json.Unmarshal(w.Body.Bytes(), &view)
	if view.WalLevel != "logical" || len(view.Slots) != 1 || view.Slots[0].RetainedBytes != 42<<30 ||
		!view.CanSettings || len(view.Unkeyed) != 1 || view.Settings.IdleMin != 30 {
		t.Fatalf("view: %s", w.Body)
	}
	if view.Slots[0].ReaderHost != db.Hostname {
		t.Errorf("the reader's address was not named as the Argus server there: %+v", view.Slots[0])
	}

	ana, _ := newAccount(t, s, "operator")
	a.UserTokens["ana"] = ana
	if w := do(t, h, http.MethodPut, "/api/v1/databases/"+db.ID+"/assignments", "admin-token",
		fmt.Sprintf(`{"userEmail":%q,"level":"dba"}`, ana)); w.Code >= 300 {
		t.Fatalf("assign: %d %s", w.Code, w.Body)
	}
	set := `{"idleMin":30,"keepGb":10,"fullH":24,"guard":true,"guardFullH":2,"guardIdleH":24}`
	if w := do(t, h, http.MethodPut, "/api/v1/databases/"+db.ID+"/cdc/settings", "ana", set); w.Code != http.StatusForbidden {
		t.Errorf("a DBA turned the disk guard on: %d", w.Code)
	}
	if w := do(t, h, http.MethodPut, "/api/v1/databases/"+db.ID+"/cdc/settings", "admin-token",
		`{"idleMin":1,"keepGb":10,"fullH":24,"guardFullH":2,"guardIdleH":24}`); w.Code != http.StatusBadRequest {
		t.Errorf("a 1-minute idle limit passed: %d", w.Code)
	}
	if w := do(t, h, http.MethodPut, "/api/v1/databases/"+db.ID+"/cdc/settings", "admin-token", set); w.Code != http.StatusOK {
		t.Fatalf("settings: %d %s", w.Code, w.Body)
	}
	if got, _ := s.cdcServer(ctx, k); !got.Settings.Guard || got.Settings.By == "" {
		t.Errorf("settings not stored: %+v", got.Settings)
	}

	if w := do(t, h, http.MethodPost, "/api/v1/databases/"+db.ID+"/cdc/slots/debezium_orders/quiet", "ana", `{"days":31}`); w.Code != http.StatusBadRequest {
		t.Errorf("quiet for 31 days: %d", w.Code)
	}
	if w := do(t, h, http.MethodPost, "/api/v1/databases/"+db.ID+"/cdc/slots/nope/quiet", "ana", `{"days":3}`); w.Code != http.StatusNotFound {
		t.Errorf("quiet an unknown slot: %d", w.Code)
	}
	if w := do(t, h, http.MethodPost, "/api/v1/databases/"+db.ID+"/cdc/slots/debezium_orders/quiet", "ana", `{"days":3}`); w.Code != http.StatusOK {
		t.Fatalf("quiet: %d %s", w.Code, w.Body)
	}
	got, _ := s.cdcServer(ctx, k)
	if q := got.Slots[0].QuietUntil; q == nil || time.Until(*q) < 71*time.Hour || got.Slots[0].QuietBy != ana {
		t.Errorf("quiet not stored: %+v", got.Slots[0])
	}
	// Stored and read back, the growth history survives for the next reading.
	if got.Slots[0].prevAt == nil || got.Slots[0].prevRetained == nil {
		t.Error("the last reading's size was not kept, so growth cannot be measured")
	}
}

// Dropping a slot loses its reader's place, so on production it waits for
// approval of its own statement, and is refused outright for a bad name.
func TestPostgresSlotDropWaits(t *testing.T) {
	a, s, h, db, admin := dbFixture(t)
	ctx := context.Background()
	ana, _ := newAccount(t, s, "operator")
	a.UserTokens["ana"] = ana
	if w := do(t, h, http.MethodPut, "/api/v1/databases/"+db.ID+"/assignments", "admin-token",
		fmt.Sprintf(`{"userEmail":%q,"level":"dba"}`, ana)); w.Code >= 300 {
		t.Fatalf("assign: %d %s", w.Code, w.Body)
	}
	gate := func(op tunnel.PGAdminOp, approval string) *tunnel.PGAnswer {
		return a.statementGate(ctx, ana, db, tunnel.LevelDBA, &tunnel.PGRequest{ID: 1, Op: "admin", Admin: &op, Approval: approval})
	}
	if no := gate(tunnel.PGAdminOp{Kind: tunnel.AdminSlotDrop, Name: "x'); DROP TABLE t; --"}, ""); no == nil || no.Code == tunnel.GuardNeedsApproval {
		t.Fatalf("a bad slot name was not refused outright: %+v", no)
	}
	drop := tunnel.PGAdminOp{Kind: tunnel.AdminSlotDrop, Name: "debezium_orders"}
	no := gate(drop, "")
	if no == nil || no.Code != tunnel.GuardNeedsApproval || no.Approve != "SELECT pg_drop_replication_slot('debezium_orders')" {
		t.Fatalf("a production drop did not wait for its own text: %+v", no)
	}
	body, _ := json.Marshal(map[string]any{"items": []map[string]any{{"sql": no.Approve}},
		"justification": "nobody has read it since the connector was removed"})
	w := do(t, h, http.MethodPost, "/api/v1/databases/"+db.ID+"/statements", "ana", string(body))
	if w.Code != http.StatusCreated {
		t.Fatalf("ask: %d %s", w.Code, w.Body)
	}
	var ask StatementAsk
	_ = json.Unmarshal(w.Body.Bytes(), &ask)
	if no := gate(drop, ask.RequestID); no == nil {
		t.Fatal("ran before anyone approved it")
	}
	if _, err := s.DecideRequest(ctx, ask.RequestID, "approved", "", admin, false); err != nil {
		t.Fatal(err)
	}
	if no := gate(tunnel.PGAdminOp{Kind: tunnel.AdminSlotDrop, Name: "other_slot"}, ask.RequestID); no == nil {
		t.Fatal("another slot was dropped under this approval")
	}
	if no := gate(drop, ask.RequestID); no != nil {
		t.Fatalf("the approved drop was stopped: %+v", no)
	}
	if no := gate(drop, ask.RequestID); no == nil {
		t.Fatal("an approval was used twice")
	}
}

// A new slot keeps WAL until it is read, so creating one on production waits
// for approval of its own statement like a drop; a bad plugin is refused
// outright, and an approval for one slot does not create another.
func TestPostgresSlotCreateWaits(t *testing.T) {
	a, s, h, db, admin := dbFixture(t)
	ctx := context.Background()
	ana, _ := newAccount(t, s, "operator")
	a.UserTokens["ana"] = ana
	if w := do(t, h, http.MethodPut, "/api/v1/databases/"+db.ID+"/assignments", "admin-token",
		fmt.Sprintf(`{"userEmail":%q,"level":"dba"}`, ana)); w.Code >= 300 {
		t.Fatalf("assign: %d %s", w.Code, w.Body)
	}
	gate := func(op tunnel.PGAdminOp, approval string) *tunnel.PGAnswer {
		return a.statementGate(ctx, ana, db, tunnel.LevelDBA, &tunnel.PGRequest{ID: 1, Op: "admin", Admin: &op, Approval: approval})
	}
	if no := gate(tunnel.PGAdminOp{Kind: tunnel.AdminSlotCreate, Name: "orders", SlotType: "logical", Plugin: "x'); --"}, ""); no == nil || no.Code == tunnel.GuardNeedsApproval {
		t.Fatalf("a bad plugin was not refused outright: %+v", no)
	}
	if no := gate(tunnel.PGAdminOp{Kind: tunnel.AdminSlotCreate, Name: "orders", SlotType: "logical", Preview: true}, ""); no != nil {
		t.Fatalf("a preview waited for approval: %+v", no)
	}
	create := tunnel.PGAdminOp{Kind: tunnel.AdminSlotCreate, Name: "orders", SlotType: "logical"}
	no := gate(create, "")
	if no == nil || no.Code != tunnel.GuardNeedsApproval || no.Approve != "SELECT pg_create_logical_replication_slot('orders', 'pgoutput')" ||
		!strings.Contains(no.Error, "creating a replication slot") {
		t.Fatalf("a production create did not wait for its own text: %+v", no)
	}
	body, _ := json.Marshal(map[string]any{"items": []map[string]any{{"sql": no.Approve}}, "justification": "the orders connector"})
	w := do(t, h, http.MethodPost, "/api/v1/databases/"+db.ID+"/statements", "ana", string(body))
	if w.Code != http.StatusCreated {
		t.Fatalf("ask: %d %s", w.Code, w.Body)
	}
	var ask StatementAsk
	_ = json.Unmarshal(w.Body.Bytes(), &ask)
	if _, err := s.DecideRequest(ctx, ask.RequestID, "approved", "", admin, false); err != nil {
		t.Fatal(err)
	}
	if no := gate(tunnel.PGAdminOp{Kind: tunnel.AdminSlotCreate, Name: "orders", SlotType: "physical"}, ask.RequestID); no == nil {
		t.Fatal("a physical slot was created under a logical slot's approval")
	}
	if no := gate(create, ask.RequestID); no != nil {
		t.Fatalf("the approved create was stopped: %+v", no)
	}
}
