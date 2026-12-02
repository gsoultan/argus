package control

import (
	"fmt"
	"math"
	"time"

	"github.com/gsoultan/caduceus"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
A reader catching up, and one that keeps starting over.

A logical slot's reader that comes back after a while has the WAL it missed
to read first. Its WAL sender reads that WAL in state catchup, sent_lsn
climbing, and sends nothing while the WAL holds nothing for its publication.
That is progress, not a stopped reader, and restarting the reader throws it
away: decoding starts again from the slot's restart_lsn on every connect.

A reader that takes that silence for a dead connection reconnects, and
starts over, for ever. Hermod did, every 90 s, on a slot keeping 12 GB: the
walsender's backend_start changed at every look while confirmed_flush_lsn
never moved. The watch reads every 5 minutes, so it sees at most one
reconnect a reading; cdcLoopRestarts of them in a row with nothing confirmed
is a loop. The way out is to give the reader time: raise wal_sender_timeout
for its role, or in its connection string where the role cannot be altered,
then leave it running.
*/

const (
	// cdcCatchUpFloor is how far behind a reader's WAL sender must be before
	// it counts as catching up rather than reading.
	cdcCatchUpFloor = 16 << 20
	// cdcLoopRestarts is how many readings in a row must find a new
	// connection, with nothing confirmed, before the reader is looping.
	cdcLoopRestarts = 3
	// cdcTimeoutFallback is the wal_sender_timeout offered when the catch-up
	// has no rate yet.
	cdcTimeoutFallback = "6h"
)

// CDCCatchUp is a reader catching up, as the panel shows it.
type CDCCatchUp struct {
	// LeftBytes is the WAL still to read; ReadBytes what this connection
	// has read; Pct the share read, of the two together.
	LeftBytes int64 `json:"leftBytes"`
	ReadBytes int64 `json:"readBytes"`
	Pct       int   `json:"pct"`
	// RateBPS is this connection's average, bytes a second; EtaS how long
	// the rest takes at that rate. Both 0 before there is a rate.
	RateBPS int64 `json:"rateBps"`
	EtaS    int64 `json:"etaS"`
	// AgeS is how long this connection has been reading.
	AgeS int64 `json:"ageS"`
	// Timeout is the wal_sender_timeout worth giving the reader: twice the
	// time left, a whole number of hours, 1 to 24.
	Timeout string `json:"timeout"`
}

// cdcCatchUp is s's catch-up, or nil when its reader is not catching up.
func cdcCatchUp(s CDCSlot) *CDCCatchUp {
	if !s.Active || s.Type != "logical" || s.SentBehindBytes < cdcCatchUpFloor {
		return nil
	}
	c := &CDCCatchUp{LeftBytes: s.SentBehindBytes, ReadBytes: max(s.ReadBytes, 0), AgeS: s.ReaderAgeS, Timeout: cdcTimeoutFallback}
	c.Pct = int(100 * c.ReadBytes / (c.ReadBytes + c.LeftBytes))
	if s.ReaderAgeS > 0 && c.ReadBytes > 0 {
		c.RateBPS = c.ReadBytes / s.ReaderAgeS
	}
	if c.RateBPS > 0 {
		c.EtaS = c.LeftBytes / c.RateBPS
		h := min(max(math.Ceil(2*float64(c.EtaS)/3600), 1), 24)
		c.Timeout = fmt.Sprintf("%.0fh", h)
	}
	return c
}

// cdcCountRestarts folds one reading's connection into n: a new connection
// while the confirmed position stands still counts, anything confirmed
// resets the count. A reading with no reader changes neither.
func cdcCountRestarts(n *CDCSlot, s tunnel.PGCDCSlot, now time.Time) {
	if s.ConfirmedPos > 0 && n.confirmedPos > 0 && s.ConfirmedPos > n.confirmedPos {
		n.Restarts, n.RestartsSince = 0, nil
	} else if s.Active && s.ReaderStart != "" && n.readerStart != "" && s.ReaderStart != n.readerStart {
		n.Restarts++
		if n.RestartsSince == nil {
			t := now
			n.RestartsSince = &t
		}
	}
	if s.Active && s.ReaderStart != "" {
		n.readerStart = s.ReaderStart
	}
	if s.ConfirmedPos > 0 {
		n.confirmedPos = s.ConfirmedPos
	}
}

// cdcLooping says s's reader keeps reconnecting without confirming
// anything, so it starts its catch-up over every time.
func cdcLooping(s CDCSlot) bool { return s.Restarts >= cdcLoopRestarts }

// cdcTimeoutSQL gives role a wal_sender_timeout of d on its next connect.
func cdcTimeoutSQL(role, d string) string {
	return "ALTER ROLE " + cdcRole(role) + " SET wal_sender_timeout = " + caduceus.QuoteLiteral(d) + ";"
}

// cdcRole is role as an identifier: bare when Postgres would read it back
// unchanged, quoted otherwise.
func cdcRole(role string) string {
	if tunnel.ValidSlotName(role) && (role[0] < '0' || role[0] > '9') {
		return role
	}
	return caduceus.QuoteIdentifier(role)
}

// cdcTimeoutOption is the same setting in a connection string, URL form,
// for a reader whose role cannot be altered.
func cdcTimeoutOption(d string) string { return "options=-c%20wal_sender_timeout%3D" + d }

// cdcCatchUpAlert words the alert of a reader that is catching up or
// starting over; ok is false for any other slot.
func cdcCatchUpAlert(s CDCSlot, host string, now time.Time) (title, detail string, ok bool) {
	c := cdcCatchUp(s)
	timeout := cdcTimeoutFallback
	if c != nil {
		timeout = c.Timeout
	}
	alter := cdcTimeoutSQL(s.ReaderUser, timeout)
	if s.ReaderUser == "" {
		// A placeholder that is not SQL, so it cannot run by mistake.
		alter = "ALTER ROLE <reader role> SET wal_sender_timeout = '" + timeout + "';"
	}
	fix := fmt.Sprintf("Raise wal_sender_timeout for it: %s, or, where that is refused, add %s to the reader's connection string. "+
		"Then restart it once and leave it running until it has caught up.", alter, cdcTimeoutOption(timeout))
	switch {
	case cdcLooping(s):
		since := "the last readings"
		if s.RestartsSince != nil {
			since = s.RestartsSince.UTC().Format("15:04 MST") + " (" + durationWords(now.Sub(*s.RestartsSince)) + ")"
		}
		left := ""
		if c != nil {
			left = fmt.Sprintf(" with %s still to read", bytesWords(c.LeftBytes))
		}
		return fmt.Sprintf("Slot %s on %s: its reader keeps starting over", s.Name, host),
			fmt.Sprintf("Its reader (%s) has reconnected %d times since %s%s and confirmed nothing. "+
				"Each new connection reads the slot's WAL again from the start, so it never catches up while the slot keeps %s. "+
				"Restarting it again does not help. It most likely takes a quiet catch-up for a dead connection. %s",
				cdcReaderWords(s), s.Restarts, since, left, bytesWords(s.RetainedBytes), fix), true
	case c != nil:
		eta := "Its rate is not known yet."
		if c.EtaS > 0 {
			eta = fmt.Sprintf("At %s/s it is done in about %s.", bytesWords(c.RateBPS), durationWords(time.Duration(c.EtaS)*time.Second))
		}
		return fmt.Sprintf("Slot %s on %s is catching up: %s left", s.Name, host, bytesWords(c.LeftBytes)),
			fmt.Sprintf("Its reader (%s) is reading the WAL it missed; the slot keeps %s until it is done. %s "+
				"Leave its reader running: a restart starts the read over from the beginning.", cdcReaderWords(s), bytesWords(s.RetainedBytes), eta), true
	}
	return "", "", false
}
