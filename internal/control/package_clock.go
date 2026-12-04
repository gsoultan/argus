package control

import (
	"fmt"
	"strings"
	"time"
	// The zone database in the binary, so a zone resolves on a host
	// without one installed.
	_ "time/tzdata"
)

// validTimeZone accepts "" (each server's own clock) or an IANA zone name.
func validTimeZone(tz string) error {
	if tz == "" {
		return nil
	}
	if _, err := time.LoadLocation(tz); err != nil || strings.EqualFold(tz, "local") {
		return fmt.Errorf("%q is not a time zone; pick one like UTC or Asia/Jakarta", tz)
	}
	return nil
}

// clockOffset is the UTC offset, in minutes, that update windows run on at
// now: the organization's time zone when it has one, else the server's own
// clock as its agent reported it.
func (p PackagePolicy) clockOffset(report *PackageReport, now time.Time) int {
	if p.TimeZone != "" {
		if loc, err := time.LoadLocation(p.TimeZone); err == nil {
			_, off := now.In(loc).Zone()
			return off / 60
		}
	}
	if report == nil {
		return 0
	}
	return report.UTCOffsetMinutes
}

// onClock is report with its offset set to the one windows run on, a copy
// so the stored report keeps the server's own.
func (p PackagePolicy) onClock(report *PackageReport, now time.Time) *PackageReport {
	if report == nil || p.TimeZone == "" {
		return report
	}
	r := *report
	r.UTCOffsetMinutes = p.clockOffset(report, now)
	return &r
}
