package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

/*
A source apt cannot reach.

One third-party repository that has gone away (download.keydb.dev timing
out) used to fail the whole check: apt says "W: Failed to fetch" and keeps
the old list for that source only, but the check took any failure as "what
is waiting is not known", and every update, install and release upgrade
stopped with it. The rest of apt's sources were refreshed all the same.

Now a source apt could not reach is a warning that names it and the file
that lists it, the check and the runs carry on with what the other sources
offer, and an apt_sources_fix run can turn it off: the file is moved out of
sources.list.d into /var/backups/argus-apt-sources, the same way the
leftovers of a release upgrade are, so copying it back undoes it. Only a
file in sources.list.d that names nothing but that host is offered: turning
off sources.list, or a file that also lists a source that works, would take
more than the dead source with it.

When apt could reach none of its sources the check fails as before: then
nothing about what is waiting is known.
*/

// AptUnreachable is a source apt could not reach on its last refresh.
type AptUnreachable struct {
	// URL is what apt could not fetch; Host its server.
	URL  string `json:"url"`
	Host string `json:"host"`
	// Why is apt's own words: "Could not connect to download.keydb.dev:443
	// (18.221.162.228), connection timed out".
	Why string `json:"why"`
	// File is the sources file that lists it, under /etc/apt; "" when none
	// does that the agent can read.
	File string `json:"file,omitempty"`
	// Movable is an apt_sources_fix run being able to turn it off; WhyNot
	// says why not.
	Movable bool   `json:"movable"`
	WhyNot  string `json:"why_not,omitempty"`
}

// unreachableError is a refresh that reached some of apt's sources and not
// others: a warning, not a failure.
// refused are the third-party sources it refused (packages_refused.go),
// unsigned those it would not read for their signature
// (packages_unsigned.go).
type unreachableError struct {
	sources  []AptUnreachable
	refused  []AptRefused
	unsigned []AptUnsigned
}

func (e *unreachableError) Error() string {
	hosts := make([]string, 0, len(e.sources))
	for _, s := range e.sources {
		if !hasString(hosts, s.Host) {
			hosts = append(hosts, s.Host)
		}
	}
	var said []string
	if len(hosts) > 0 {
		said = append(said, "could not reach "+strings.Join(hosts, ", "))
	}
	var refused []string
	for _, r := range e.refused {
		refused = append(refused, r.URI+" "+strings.Join(r.Suites, ", "))
	}
	if len(refused) > 0 {
		said = append(said, "refused "+strings.Join(refused, "; ")+" (no Release file there)")
	}
	var unsigned []string
	for _, u := range e.unsigned {
		w := u.URI + " " + u.Suite
		if len(u.Keys) > 0 {
			w += " (key " + strings.Join(u.Keys, ", ") + " " + u.Problem + ")"
		}
		unsigned = append(unsigned, w)
	}
	if len(unsigned) > 0 {
		said = append(said, "could not check the signature of "+strings.Join(unsigned, "; "))
	}
	return fmt.Sprintf("apt %s; the other sources were refreshed", strings.Join(said, " and "))
}

// reAptFetchFail reads "W: Failed to fetch <url>  <why>".
var reAptFetchFail = regexp.MustCompile(`^[WE]: Failed to fetch (\S+)\s*(.*)$`)

// aptRefreshed is whether apt reached any source at all: it prints Hit or
// Get for each one it did (Ign is also printed for one it then fails on).
func aptRefreshed(out []byte) bool {
	for _, line := range strings.Split(string(out), "\n") {
		if l := strings.TrimSpace(line); strings.HasPrefix(l, "Hit:") || strings.HasPrefix(l, "Get:") {
			return true
		}
	}
	return false
}

// osArchive is the operating system's own archive or a mirror of it:
// failing to reach that is not a warning, as the system's own updates and
// security fixes come from it.
func osArchive(uri string) bool {
	if debianArchive(uri) {
		return true
	}
	u, err := url.Parse(uri)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	if h == "ubuntu.com" || strings.HasSuffix(h, ".ubuntu.com") {
		return true
	}
	p := strings.TrimSuffix(u.Path, "/")
	return strings.HasPrefix(p+"/", "/ubuntu/") || strings.HasPrefix(p+"/", "/ubuntu-ports/")
}

// aptUnreachable reads the sources apt could not fetch, one per host and
// file, and finds the file that lists each.
func aptUnreachable(out []byte) []AptUnreachable {
	var res []AptUnreachable
	seen := map[string]bool{}
	entries := aptSourceEntries()
	for _, line := range strings.Split(string(out), "\n") {
		m := reAptFetchFail.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		u, err := url.Parse(m[1])
		if err != nil || u.Host == "" || osArchive(m[1]) {
			continue
		}
		host := u.Hostname()
		if seen[host] {
			continue
		}
		seen[host] = true
		s := AptUnreachable{URL: m[1], Host: host, Why: strings.TrimSpace(m[2])}
		s.locate(entries)
		res = append(res, s)
	}
	return res
}

// aptEntry is one source a sources file lists, on or off.
type aptEntry struct {
	file string
	host string
	on   bool
}

// aptSourceEntries is every entry of apt's sources, files named under
// /etc/apt.
func aptSourceEntries() []aptEntry {
	var out []aptEntry
	for _, p := range sourceFiles(aptSourcesRoot) {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		file := rel(p)
		if strings.HasSuffix(p, ".sources") {
			for _, st := range reStanzaGap.Split(string(b), -1) {
				on := true
				var uris []string
				for _, l := range strings.Split(st, "\n") {
					if strings.HasPrefix(l, "#") || strings.HasPrefix(l, " ") {
						continue
					}
					k, v, ok := strings.Cut(l, ":")
					if !ok {
						continue
					}
					switch strings.ToLower(strings.TrimSpace(k)) {
					case "uris":
						uris = strings.Fields(v)
					case "enabled":
						on = !strings.EqualFold(strings.TrimSpace(v), "no")
					}
				}
				for _, u := range uris {
					out = append(out, aptEntry{file: file, host: sourceHost(u), on: on})
				}
			}
			continue
		}
		for _, raw := range strings.Split(string(b), "\n") {
			if on, uri, _, ok := parseDebLine(raw); ok {
				out = append(out, aptEntry{file: file, host: sourceHost(uri), on: on})
			}
		}
	}
	return out
}

func sourceHost(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// locate finds the file that lists s, and whether turning that file off
// turns off s alone.
func (s *AptUnreachable) locate(entries []aptEntry) {
	host := strings.ToLower(s.Host)
	for _, e := range entries {
		if e.on && e.host == host {
			s.File = e.file
			break
		}
	}
	switch {
	case s.File == "":
		s.WhyNot = "no file in /etc/apt lists it that Argus can read"
		return
	case !strings.HasPrefix(s.File, "sources.list.d/"):
		s.WhyNot = "it is in /etc/apt/" + s.File + ", beside the system's own sources; turn it off there by hand"
		return
	}
	for _, e := range entries {
		if e.file == s.File && e.on && e.host != host {
			s.WhyNot = "/etc/apt/" + s.File + " lists " + e.host + " too, which would go with it; turn it off there by hand"
			return
		}
	}
	s.Movable = true
}

// unreachableFingerprint names the files a run would move, contents
// included, so a file edited since it was shown is not moved.
func unreachableFingerprint(h interface{ Write([]byte) (int, error) }, us []AptUnreachable) {
	for _, u := range us {
		if !u.Movable {
			continue
		}
		b, _ := os.ReadFile(filepath.Join(aptSourcesRoot, u.File))
		s := sha256.Sum256(b)
		_, _ = h.Write([]byte("off " + u.File + " " + hex.EncodeToString(s[:]) + "\n"))
	}
}

func removeUnreachable(us []AptUnreachable, host string) []AptUnreachable {
	out := []AptUnreachable{}
	for _, u := range us {
		if u.Host != host {
			out = append(out, u)
		}
	}
	return out
}
