package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

/*
Database vendors' own apt sources through an Ubuntu release upgrade.

What do-release-upgrade does to apt.postgresql.org it does to every source
it does not know: MySQL's, MariaDB's, Redis's, Percona's, TimescaleDB's
and MongoDB's are turned off, and the database server installed from them
is left with no source for the new release. It keeps running (argus.cfg
says RemoveObsoletes=no), but gets no updates, and if its dependencies
change apt may remove it to finish the upgrade.

Those that name the release on its own (noble) are kept like
apt.postgresql.org: argus.cfg names them in [ThirdPartyMirrors], the
upgrader moves noble to resolute itself and keeps the entry only if the
vendor serves resolute. MongoDB's suite (noble/mongodb-org/8.0) is not one
the upgrader can move, so it is turned off; the check says so, and whether
MongoDB serves the new release, so a person can point it there afterwards.
*/

// dbVendor names the database vendor an apt source belongs to, "" for
// any other source.
func dbVendor(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return ""
	}
	h, path := strings.ToLower(u.Hostname()), strings.ToLower(u.Path)
	switch {
	case h == "repo.mysql.com":
		return "MySQL"
	case strings.HasSuffix(h, "mariadb.org") || strings.HasSuffix(h, "mariadb.com") ||
		strings.Contains(path, "/mariadb/"):
		return "MariaDB"
	case h == "packages.redis.io":
		return "Redis"
	case h == "repo.percona.com":
		return "Percona"
	case h == "packagecloud.io" && strings.HasPrefix(path, "/timescale/"):
		return "TimescaleDB"
	case h == "repo.mongodb.org" || h == "repo.mongodb.com":
		return "MongoDB"
	}
	return ""
}

// vendorEntry is one enabled entry of a database vendor's apt source.
type vendorEntry struct {
	vendor, file, uri, suite string
}

// vendorEntries are the enabled database vendors' entries that name the
// release the server is on, by suite: "noble", or MongoDB's
// "noble/mongodb-org/8.0".
func vendorEntries(from string) []vendorEntry {
	if from == "" {
		return nil
	}
	dir := filepath.Join(aptSourcesRoot, "sources.list.d")
	var out []vendorEntry
	keep := func(file, uri string, suites []string) {
		v := dbVendor(uri)
		if v == "" {
			return
		}
		for _, s := range suites {
			if s == from || strings.HasPrefix(s, from+"/") {
				out = append(out, vendorEntry{vendor: v, file: file, uri: strings.TrimRight(uri, "/"), suite: s})
			}
		}
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.sources"))
	sort.Strings(files)
	for _, p := range files {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, st := range deb822Stanzas(b) {
			if st.enabled {
				for _, u := range st.uris {
					keep(rel(p), u, st.suites)
				}
			}
		}
	}
	lists, _ := filepath.Glob(filepath.Join(dir, "*.list"))
	sort.Strings(lists)
	for _, p := range append(lists, filepath.Join(aptSourcesRoot, "sources.list")) {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, raw := range strings.Split(string(b), "\n") {
			if on, uri, suite, ok := parseDebLine(raw); ok && on {
				keep(rel(p), uri, []string{suite})
			}
		}
	}
	return out
}

// vendorMirrors are the vendor addresses the upgrader can move to the new
// release itself: their suite is the release's codename alone.
func vendorMirrors(from string) []string {
	var uris []string
	for _, e := range vendorEntries(from) {
		if e.suite == from && !hasString(uris, e.uri) {
			uris = append(uris, e.uri)
		}
	}
	return uris
}

// vendorRelease says, for each database vendor's source, what the upgrade
// does with it: notes, none of them stopping it. A vendor that does not
// answer is said as unknown.
func vendorRelease(ctx context.Context, from, to, toName string) []string {
	if to == "" {
		return nil
	}
	var notes []string
	seen := map[string]bool{}
	for _, e := range vendorEntries(from) {
		suite := to + strings.TrimPrefix(e.suite, from)
		key := e.uri + " " + suite
		if seen[key] {
			continue
		}
		seen[key] = true
		_, code, err := pgdgFetch(ctx, e.uri+"/dists/"+suite+"/Release")
		served := err == nil && code == http.StatusOK
		known := err == nil && (code == http.StatusOK || code == http.StatusNotFound)
		moved := e.suite == from
		switch {
		case moved && served:
			notes = append(notes, fmt.Sprintf("%s's apt source (%s, in /etc/apt/%s) stays on and moves to %s with "+
				"the upgrade", e.vendor, e.uri, e.file, suite))
		case moved && known:
			notes = append(notes, fmt.Sprintf("%s does not publish %s for %s yet (%s), so the upgrade turns its "+
				"source off. What is installed from it stays and keeps running, without updates, until %s ships "+
				"for %s", e.vendor, suite, toName, e.uri, e.vendor, toName))
		case moved:
			notes = append(notes, fmt.Sprintf("Argus could not ask %s whether it publishes %s (%s). The upgrade "+
				"keeps its source on only if it does", e.vendor, suite, e.uri))
		case served:
			notes = append(notes, fmt.Sprintf("The upgrade turns %s's apt source off (/etc/apt/%s, suite %s), "+
				"because it cannot move that kind of suite. %s publishes %s, so afterwards point the entry there "+
				"and run `sudo apt update`. Until then what is installed from it keeps running, without updates",
				e.vendor, e.file, e.suite, e.vendor, suite))
		default:
			notes = append(notes, fmt.Sprintf("The upgrade turns %s's apt source off (/etc/apt/%s, suite %s), and "+
				"%s does not publish %s yet. What is installed from it keeps running, without updates, until it does",
				e.vendor, e.file, e.suite, e.vendor, suite))
		}
	}
	return notes
}

// deb822Stanza is the part of a .sources stanza the checks read.
type deb822Stanza struct {
	uris, suites, comps []string
	enabled             bool
}

func deb822Stanzas(b []byte) []deb822Stanza {
	var out []deb822Stanza
	for _, st := range reStanzaGap.Split(string(b), -1) {
		s := deb822Stanza{enabled: true}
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
				s.uris = strings.Fields(v)
			case "suites":
				s.suites = strings.Fields(v)
			case "components":
				s.comps = strings.Fields(v)
			case "enabled":
				s.enabled = !strings.EqualFold(strings.TrimSpace(v), "no")
			}
		}
		if len(s.uris) > 0 {
			out = append(out, s)
		}
	}
	return out
}
