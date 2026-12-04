package control

import (
	"testing"
	"time"
)

// A zone set for the organization moves every window onto it; before, each
// server's own clock was the only one, so a fleet across zones could not
// share one night.
func TestPackageClockOffset(t *testing.T) {
	jan := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	jul := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	server := &PackageReport{UTCOffsetMinutes: 420}
	cases := []struct {
		name string
		tz   string
		rep  *PackageReport
		at   time.Time
		want int
	}{
		{"server clock", "", server, jan, 420},
		{"no report", "", nil, jan, 0},
		{"utc", "UTC", server, jan, 0},
		{"jakarta", "Asia/Jakarta", nil, jan, 420},
		{"berlin winter", "Europe/Berlin", server, jan, 60},
		{"berlin summer", "Europe/Berlin", server, jul, 120},
	}
	for _, c := range cases {
		if got := (PackagePolicy{TimeZone: c.tz}).clockOffset(c.rep, c.at); got != c.want {
			t.Errorf("%s: offset %d, want %d", c.name, got, c.want)
		}
	}
	// onClock leaves the stored report as the server said it.
	if r := (PackagePolicy{TimeZone: "UTC"}).onClock(server, jan); r.UTCOffsetMinutes != 0 || server.UTCOffsetMinutes != 420 {
		t.Errorf("onClock: copy %d, stored %d", r.UTCOffsetMinutes, server.UTCOffsetMinutes)
	}
}

func TestValidTimeZone(t *testing.T) {
	for _, ok := range []string{"", "UTC", "Asia/Jakarta"} {
		if err := validTimeZone(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"Local", "Mars/Olympus", "+07:00"} {
		if validTimeZone(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
