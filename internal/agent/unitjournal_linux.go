//go:build linux

package agent

import (
	"context"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

// unitJournalLines bounds what is read of a failing unit's journal, and
// unitJournalKeep what of it goes into an error.
const (
	unitJournalLines = 60
	unitJournalKeep  = 3
)

// unitJournal is why unit failed since then, from its journal: what the
// program itself wrote, else what systemd said about it. "" when the
// journal cannot be read or holds nothing.
func unitJournal(ctx context.Context, unit string, since time.Time) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "journalctl", "--unit", unit, "--since", "@"+strconv.FormatInt(since.Unix(), 10),
		"--lines", strconv.Itoa(unitJournalLines), "--output", "cat", "--no-pager", "--quiet").Output()
	if err != nil {
		return ""
	}
	return journalReason(unit, string(out))
}

// journalReason is the last few distinct lines the program wrote, in order:
// a unit that restarts on failure repeats the same complaint each time.
// systemd's own lines (started, exited with status 1) are kept only when
// the program said nothing.
func journalReason(unit, journal string) string {
	var own, systemd []string
	for line := range strings.Lines(journal) {
		line = strings.TrimSpace(line)
		switch {
		case line == "":
		case isSystemdLine(unit, line):
			systemd = appendDistinct(systemd, line)
		default:
			own = appendDistinct(own, line)
		}
	}
	lines := own
	if len(lines) == 0 {
		lines = systemd
	}
	lines = lines[max(0, len(lines)-unitJournalKeep):]
	return tail([]byte(strings.Join(lines, "; ")), 600)
}

// isSystemdLine says systemd wrote line about unit, not the program.
func isSystemdLine(unit, line string) bool {
	if strings.HasPrefix(line, unit+":") {
		return true
	}
	for _, p := range []string{"Started ", "Starting ", "Stopped ", "Stopping ", "Scheduled restart job"} {
		if strings.HasPrefix(line, p) {
			return true
		}
	}
	return false
}

// appendDistinct appends line unless it is already there, moving it last.
func appendDistinct(lines []string, line string) []string {
	lines = slices.DeleteFunc(lines, func(l string) bool { return l == line })
	return append(lines, line)
}
