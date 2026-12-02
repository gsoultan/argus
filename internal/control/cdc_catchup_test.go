package control

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
A reader that is catching up is not a reader that stopped, and one that
reconnects before it confirms anything starts its catch-up over every time.
Both looked like "Falling behind" with "restart the reader" as the fix, which
for the second one is the very thing keeping it stuck: a Hermod reader on
class_slot reconnected every 90 s for hours with 12 GB to read, its
walsender in catchup, sent_lsn climbing and confirmed_flush_lsn never moving.
*/

// readingOf is one reading of class_slot with a reader connected at start,
// confirmed at confirmed.
func readingOf(start string, confirmed int64) tunnel.PGCDCSlot {
	return tunnel.PGCDCSlot{Name: "class_slot", Type: "logical", Plugin: "pgoutput", Active: true,
		RetainedBytes: 12 << 30, LagBytes: 12 << 30, ReaderApp: "hermod-cdc-imp-autocont-api-class_slot-284570-60bbe78f",
		ReaderAddr: "10.0.0.161", ReaderUser: "osiris", ReaderState: "catchup",
		SentBehindBytes: 12 << 30, ReadBytes: 100 << 20, ReaderAgeS: 80, ReaderStart: start, ConfirmedPos: confirmed}
}

// A new walsender at every reading while the confirmed position stands
// still is a reader that keeps starting over; the count resets the moment
// it confirms something.
func TestCDCNextCountsRestartsThatConfirmNothing(t *testing.T) {
	s := cdcNext(CDCSlot{}, false, readingOf("1", 5000), cdcT0)
	if s.Restarts != 0 {
		t.Fatalf("a first sighting counted as a restart: %d", s.Restarts)
	}
	// The same connection read again is not a restart.
	s = cdcNext(s, true, readingOf("1", 5000), cdcT0.Add(5*time.Minute))
	if s.Restarts != 0 {
		t.Fatalf("the same walsender counted as a restart: %d", s.Restarts)
	}
	s = cdcNext(s, true, readingOf("2", 5000), cdcT0.Add(10*time.Minute))
	if s.Restarts != 1 || s.RestartsSince == nil || !s.RestartsSince.Equal(cdcT0.Add(10*time.Minute)) {
		t.Fatalf("a new walsender that confirmed nothing: restarts %d since %v", s.Restarts, s.RestartsSince)
	}
	if cdcLooping(s) {
		t.Fatal("one reconnect is not a loop")
	}
	// Caught between two connections: no reader, and no reset either.
	idle := readingOf("", 5000)
	idle.Active, idle.ReaderApp, idle.ReaderAddr, idle.ReaderState = false, "", "", ""
	s = cdcNext(s, true, idle, cdcT0.Add(15*time.Minute))
	if s.Restarts != 1 {
		t.Fatalf("a reading between connections changed the count to %d", s.Restarts)
	}
	s = cdcNext(s, true, readingOf("3", 5000), cdcT0.Add(20*time.Minute))
	s = cdcNext(s, true, readingOf("4", 5000), cdcT0.Add(25*time.Minute))
	if s.Restarts != 3 || !cdcLooping(s) {
		t.Fatalf("three reconnects with nothing confirmed: restarts %d, looping %v", s.Restarts, cdcLooping(s))
	}
	if !s.RestartsSince.Equal(cdcT0.Add(10 * time.Minute)) {
		t.Errorf("the loop's start moved to %v", s.RestartsSince)
	}
	// It confirmed: whatever it was, it is making progress now.
	s = cdcNext(s, true, readingOf("5", 9000), cdcT0.Add(30*time.Minute))
	if s.Restarts != 0 || s.RestartsSince != nil || cdcLooping(s) {
		t.Errorf("a reader that confirmed still counts restarts: %d since %v", s.Restarts, s.RestartsSince)
	}
	// An agent too old to send the connection's start counts nothing.
	old := cdcNext(CDCSlot{}, false, readingOf("", -1), cdcT0)
	old = cdcNext(old, true, readingOf("", -1), cdcT0.Add(5*time.Minute))
	if old.Restarts != 0 {
		t.Errorf("an old agent's readings counted %d restarts", old.Restarts)
	}
}

// A walsender with WAL left to read is catching up: how far it is, how fast
// it reads, and when it is done, from this connection alone.
func TestCDCCatchUp(t *testing.T) {
	s := cdcNext(CDCSlot{}, false, tunnel.PGCDCSlot{Name: "class_slot", Type: "logical", Active: true, ReaderState: "catchup",
		SentBehindBytes: 12544 << 20, ReadBytes: 108 << 20, ReaderAgeS: 90, ReaderStart: "1", ConfirmedPos: 1}, cdcT0)
	c := cdcCatchUp(s)
	if c == nil {
		t.Fatal("a walsender 12 GB behind is not catching up")
	}
	if c.LeftBytes != 12544<<20 || c.ReadBytes != 108<<20 || c.RateBPS != (108<<20)/90 {
		t.Errorf("catch-up %+v", *c)
	}
	// 12544 MiB at 1.2 MiB/s is about 2.9 h; twice that, rounded up, is the timeout.
	if c.EtaS < 10400 || c.EtaS > 10500 || c.Timeout != "6h" {
		t.Errorf("eta %d s, timeout %q; want about 10450 s and 6h", c.EtaS, c.Timeout)
	}
	if c.Pct != 0 {
		t.Errorf("0.9%% read rounds to %d%%", c.Pct)
	}

	near := s
	near.SentBehindBytes = 4 << 20
	if cdcCatchUp(near) != nil {
		t.Error("4 MB behind is reading, not catching up")
	}
	gone := s
	gone.Active = false
	if cdcCatchUp(gone) != nil {
		t.Error("a slot with no reader is not catching up")
	}
	// Just connected: no rate yet, so no time, and the timeout falls back.
	fresh := s
	fresh.ReaderAgeS, fresh.ReadBytes = 0, 0
	if c := cdcCatchUp(fresh); c == nil || c.EtaS != 0 || c.Timeout != "6h" {
		t.Errorf("a fresh connection: %+v", c)
	}
	// A short catch-up still gets an hour; a long one is capped at a day.
	quick := s
	quick.SentBehindBytes, quick.ReadBytes, quick.ReaderAgeS = 100<<20, 100<<20, 100
	if c := cdcCatchUp(quick); c == nil || c.Timeout != "1h" || c.Pct != 50 {
		t.Errorf("a short catch-up: %+v", c)
	}
	slow := s
	slow.ReadBytes = 1 << 20
	if c := cdcCatchUp(slow); c == nil || c.Timeout != "24h" {
		t.Errorf("a slow catch-up: %+v", c)
	}
}

func TestCDCWantLoop(t *testing.T) {
	now := cdcT0.Add(time.Hour)
	loop := CDCSlot{Active: true, Restarts: cdcLoopRestarts, RestartsSince: cdcAt(0), RetainedBytes: 12 << 30}
	if got := cdcWant(loop, DefaultCDCSettings, now); got != "loop" {
		t.Errorf("a restart loop wants %q", got)
	}
	// Nobody expects a reader to start over for ever: quiet does not hide it.
	loop.QuietUntil = cdcAt(2 * time.Hour)
	if got := cdcWant(loop, DefaultCDCSettings, now); got != "loop" {
		t.Errorf("a quieted restart loop wants %q", got)
	}
	loop.WalStatus = "lost"
	if got := cdcWant(loop, DefaultCDCSettings, now); got != "lost" {
		t.Errorf("lost and looping wants %q", got)
	}
}

// The words for a reader that starts over say not to restart it, and give
// the timeout both ways: on the role, and in the reader's own connection
// string for when the role cannot be changed (42501).
func TestCDCAlertTextCatchUp(t *testing.T) {
	now := cdcT0.Add(time.Hour)
	s := cdcNext(CDCSlot{}, false, readingOf("1", 5000), cdcT0)
	s.SentBehindBytes, s.ReadBytes, s.ReaderAgeS = 12544<<20, 108<<20, 90
	s.Restarts, s.RestartsSince = 4, cdcAt(0)
	sev, title, detail := cdcAlertText(s, DefaultCDCSettings, "db-01", nil, now)
	if sev != "warning" || title != "Slot class_slot on db-01: its reader keeps starting over" {
		t.Errorf("%s %q", sev, title)
	}
	for _, want := range []string{
		"reconnected 4 times since",
		"Restarting it again does not help",
		`ALTER ROLE osiris SET wal_sender_timeout = '6h'`,
		"options=-c%20wal_sender_timeout%3D6h",
	} {
		if !strings.Contains(detail, want) {
			t.Errorf("detail %q lacks %q", detail, want)
		}
	}
	if strings.Contains(detail, "Bring its reader back") {
		t.Errorf("a looping reader was told to come back: %q", detail)
	}

	s.Restarts, s.RestartsSince = 0, nil
	_, title, detail = cdcAlertText(s, DefaultCDCSettings, "db-01", nil, now)
	if title != "Slot class_slot on db-01 is catching up: 12.2 GiB left" {
		t.Errorf("catching up: %q", title)
	}
	if !strings.Contains(detail, "Leave its reader running") || !strings.Contains(detail, "about 2 h 54 m") ||
		strings.Contains(detail, "Bring its reader back") {
		t.Errorf("catching up: %q", detail)
	}
}

// A role name that needs quoting is quoted.
func TestCDCTimeoutSQL(t *testing.T) {
	if got := cdcTimeoutSQL("osiris", "6h"); got != `ALTER ROLE osiris SET wal_sender_timeout = '6h';` {
		t.Errorf("%q", got)
	}
	if got := cdcTimeoutSQL(`Odd"Role`, "6h"); got != `ALTER ROLE "Odd""Role" SET wal_sender_timeout = '6h';` {
		t.Errorf("%q", got)
	}
}

// What the next reading compares against survives the store: the
// connection's start, the confirmed position, and the count.
func TestCDCStoreKeepsRestarts(t *testing.T) {
	_, s, _, db, _ := dbFixture(t)
	ctx := context.Background()
	k := cdcKey{db.AssetID, db.Port}
	if err := s.ensureCDCServer(ctx, k); err != nil {
		t.Fatal(err)
	}
	slots := cdcMerge(nil, []tunnel.PGCDCSlot{readingOf("1", 5000)}, cdcT0)
	slots = cdcMerge(slots, []tunnel.PGCDCSlot{readingOf("2", 5000)}, cdcT0.Add(5*time.Minute))
	slots[0].Alerted = "loop"
	if err := s.saveCDCReading(ctx, k, &tunnel.PGCDCStatus{KeepLimitBytes: -1}, CDCServer{Slots: slots}, cdcT0.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	got, err := s.cdcServer(ctx, k)
	if err != nil {
		t.Fatal(err)
	}
	sl := got.Slots[0]
	if sl.Restarts != 1 || sl.RestartsSince == nil || sl.readerStart != "2" || sl.confirmedPos != 5000 || sl.Alerted != "loop" {
		t.Fatalf("stored: restarts %d since %v start %q confirmed %d alerted %q", sl.Restarts, sl.RestartsSince, sl.readerStart, sl.confirmedPos, sl.Alerted)
	}
	if sl.CatchUp == nil || sl.CatchUp.LeftBytes != 12<<30 {
		t.Errorf("the catch-up was not worked out for the panel: %+v", sl.CatchUp)
	}
	next := cdcMerge(got.Slots, []tunnel.PGCDCSlot{readingOf("3", 5000)}, cdcT0.Add(10*time.Minute))
	if next[0].Restarts != 2 {
		t.Errorf("after a stored reading, restarts %d, want 2", next[0].Restarts)
	}
}
