package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

/*
A third-party source apt refuses because its repository has no Release file
for the suite the entry names.

After a release upgrade to Ubuntu 26.04 a server's Redis entry still named
noble, and the whole check failed with "point those entries at resolute".
That advice was a guess: Argus had not asked the repository what it serves,
and here the entry's address was not the repository at all (https://redis.io,
the website, rather than https://packages.redis.io/deb, which serves noble
and resolute alike). The operating system's own sources had refreshed fine.

Now, when every source apt refused is a third party's and the others were
read, the refusal is a warning like an unreachable source
(packages_unreachable.go), and Argus asks the repository which suite it
serves: this release's first, then the releases before it, newest first. An
apt_sources_fix run then points the entry there (and at the repository's
real address, where Argus knows it), or turns it off when the repository
serves none of them, and puts the file back if apt still refuses it.
*/

// AptRefused is a third-party source apt refused on its last refresh: the
// repository has no Release file for the suite the entry names.
type AptRefused struct {
	// URI is the entry's address as apt names it; Host its server.
	URI  string `json:"uri"`
	Host string `json:"host"`
	// Suites are the suites apt refused: noble, noble-updates.
	Suites []string `json:"suites"`
	// Release is the codename the server runs.
	Release string `json:"release,omitempty"`
	// File is the sources file that lists it, under /etc/apt.
	File string `json:"file,omitempty"`
	// Address is where the repository really is, when the entry names
	// another place: https://packages.redis.io/deb for https://redis.io.
	Address string `json:"address,omitempty"`
	// Want is the suite the repository serves, to point the entry at:
	// this release's when it has it, else the newest before it. "" when
	// it serves none Argus asked about.
	Want string `json:"want,omitempty"`
	// Asked is the repository having answered Argus at all.
	Asked bool `json:"asked"`
	// Action is what a run does: "point" (at Want, and Address if set),
	// "off" (moves the file aside), or "" when it is left to a person, for
	// the reason in WhyNot.
	Action string `json:"action,omitempty"`
	WhyNot string `json:"why_not,omitempty"`
}

// knownRepoAddress is where a vendor keeps its apt repository, for an entry
// that names the vendor's website instead.
var knownRepoAddress = map[string]string{
	"redis.io":     "https://packages.redis.io/deb",
	"www.redis.io": "https://packages.redis.io/deb",
}

// suiteBase is the release a suite names: noble for noble-updates or
// noble/mongodb-org/8.0.
func suiteBase(suite string) string {
	suite, _, _ = strings.Cut(suite, "/")
	suite, _, _ = strings.Cut(suite, "-")
	return suite
}

// aptRefusedRepos reads apt's refusals: each address with the suites it
// refused, in the order apt printed them.
func aptRefusedRepos(out []byte) (uris []string, suites map[string][]string) {
	suites = map[string][]string{}
	for _, line := range strings.Split(string(out), "\n") {
		m := reAptNoRelease.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		u := strings.TrimRight(m[1], "/")
		if _, ok := suites[u]; !ok {
			uris = append(uris, u)
		}
		if !hasString(suites[u], m[2]) {
			suites[u] = append(suites[u], m[2])
		}
	}
	return uris, suites
}

// onlyThirdPartyRefused is apt's failure being nothing but third-party
// sources it refused or could not reach, with the rest read: a warning,
// not a failed check. Anything else apt said was wrong keeps it a failure.
// Sources apt would not read for their signature count the same
// (packages_unsigned.go).
func onlyThirdPartyRefused(out []byte) bool {
	uris, _ := aptRefusedRepos(out)
	for _, u := range aptUnsignedRepos(out) {
		uris = append(uris, u.URI)
	}
	if len(uris) == 0 || !aptRefreshed(out) {
		return false
	}
	for _, u := range uris {
		if osArchive(u) {
			return false
		}
	}
	for _, line := range strings.Split(string(out), "\n") {
		l := strings.TrimSpace(line)
		if !strings.HasPrefix(l, "E:") {
			continue
		}
		if reAptNoRelease.MatchString(l) || reAptNotSigned.MatchString(l) ||
			strings.HasPrefix(l, "E: Some index files failed to download") {
			continue
		}
		if m := reAptFetchFail.FindStringSubmatch(l); m != nil && !osArchive(m[1]) {
			continue
		}
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		if m := reAptFetchFail.FindStringSubmatch(strings.TrimSpace(line)); m != nil && osArchive(m[1]) {
			return false
		}
	}
	return true
}

// aptRefused reads the third-party sources apt refused, asks each
// repository which suite it serves, and finds what a run can do.
func aptRefused(ctx context.Context, out []byte, osr map[string]string) []AptRefused {
	uris, suites := aptRefusedRepos(out)
	codename := osr["VERSION_CODENAME"]
	var res []AptRefused
	for _, u := range uris {
		if osArchive(u) {
			continue
		}
		r := AptRefused{URI: u, Host: sourceHost(u), Suites: suites[u], Release: codename}
		if a, ok := knownRepoAddress[r.Host]; ok {
			r.Address = a
		}
		r.Want, r.Asked = servedSuite(ctx, r.repo(), r.Suites[0], releaseCandidates(osr, suiteBase(r.Suites[0])))
		r.locate()
		res = append(res, r)
	}
	return res
}

// repo is where the repository is: Address when Argus knows better.
func (r AptRefused) repo() string {
	if r.Address != "" {
		return r.Address
	}
	return r.URI
}

// releaseCandidates are the releases to ask a repository for, best first:
// the one the server runs, then Ubuntu's before it, newest first, short of
// the one apt already refused. Elsewhere only the one the server runs.
func releaseCandidates(osr map[string]string, refused string) []string {
	codename := osr["VERSION_CODENAME"]
	if codename == "" {
		return nil
	}
	out := []string{codename}
	if osr["ID"] != "ubuntu" {
		return out
	}
	var versions []string
	for v := range ubuntuCodenames {
		if v < osr["VERSION_ID"] {
			versions = append(versions, v)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(versions)))
	for _, v := range versions {
		c := ubuntuCodenames[v]
		if c == refused || len(out) == 5 {
			break
		}
		out = append(out, c)
	}
	return out
}

// servedSuite asks the repository at uri for each candidate release in
// turn, in the shape of the refused suite (noble/mongodb-org/8.0 asks for
// resolute/mongodb-org/8.0), and gives the first it serves. asked is the
// repository having answered at all.
func servedSuite(ctx context.Context, uri, refused string, candidates []string) (want string, asked bool) {
	rest := strings.TrimPrefix(refused, suiteBase(refused))
	for _, c := range candidates {
		suite := c + rest
		_, code, err := pgdgFetch(ctx, strings.TrimRight(uri, "/")+"/dists/"+suite+"/Release")
		if err != nil {
			continue
		}
		asked = true
		if code == http.StatusOK {
			return suite, true
		}
	}
	return "", asked
}

// refusedEntry is one enabled entry naming a refused address.
type refusedEntry struct {
	file string
	// alone is the entry's file listing nothing else that is on; mixed is
	// a .sources stanza that also names other addresses.
	alone, mixed bool
}

// refusedEntries finds the enabled entries that name uri.
func refusedEntries(uri string) []refusedEntry {
	uri = strings.TrimRight(uri, "/")
	var out []refusedEntry
	for _, p := range sourceFiles(aptSourcesRoot) {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var mine, others bool
		mixed := false
		if strings.HasSuffix(p, ".sources") {
			for _, st := range deb822Stanzas(b) {
				if !st.enabled {
					continue
				}
				has := false
				for _, u := range st.uris {
					if strings.TrimRight(u, "/") == uri {
						has = true
					} else {
						others = true
					}
				}
				if has {
					mine = true
					mixed = mixed || len(st.uris) > 1
				}
			}
		} else {
			for _, raw := range strings.Split(string(b), "\n") {
				on, u, _, ok := parseDebLine(raw)
				if !ok || !on {
					continue
				}
				if strings.TrimRight(u, "/") == uri {
					mine = true
				} else {
					others = true
				}
			}
		}
		if mine {
			out = append(out, refusedEntry{file: rel(p), alone: !others, mixed: mixed})
		}
	}
	return out
}

// locate finds the file that lists r and what a run can do with it.
func (r *AptRefused) locate() {
	r.File, r.Action, r.WhyNot = "", "", ""
	es := refusedEntries(r.URI)
	switch {
	case len(es) == 0:
		r.WhyNot = "no file in /etc/apt lists it that Argus can read"
		return
	case len(es) > 1:
		r.File = es[0].file
		r.WhyNot = "it is listed in more than one file (/etc/apt/" + es[0].file + ", /etc/apt/" + es[1].file +
			"); fix it there by hand"
		return
	}
	e := es[0]
	r.File = e.file
	switch {
	case r.Want != "" && e.mixed:
		r.WhyNot = "its entry in /etc/apt/" + e.file + " names other addresses too, which would move with it; " +
			"fix it there by hand"
	case r.Want != "":
		r.Action = "point"
	case !r.Asked:
		r.WhyNot = "the repository did not answer Argus, so which release it serves is not known"
	case !strings.HasPrefix(e.file, "sources.list.d/"):
		r.WhyNot = "it is in /etc/apt/" + e.file + ", beside the system's own sources; turn it off there by hand"
	case !e.alone:
		r.WhyNot = "/etc/apt/" + e.file + " lists other sources too, which would go with it; turn it off there by hand"
	default:
		r.Action = "off"
	}
}

// refusedFingerprint names what a run would change, contents included.
func refusedFingerprint(h interface{ Write([]byte) (int, error) }, rs []AptRefused) {
	for _, r := range rs {
		if r.Action == "" {
			continue
		}
		b, _ := os.ReadFile(filepath.Join(aptSourcesRoot, r.File))
		s := sha256.Sum256(b)
		_, _ = h.Write([]byte(r.Action + " " + r.File + " " + r.URI + " " + r.Address + " " + r.Want + " " +
			hex.EncodeToString(s[:]) + "\n"))
	}
}

// pointRefused rewrites a sources file so r's entries name Want, and
// Address when set. Only the entries naming r's address and a refused
// release change.
func pointRefused(b []byte, deb822 bool, r AptRefused) []byte {
	from := suiteBase(r.Suites[0])
	to := suiteBase(r.Want)
	move := func(s string) string {
		if suiteBase(s) == from {
			return to + strings.TrimPrefix(s, from)
		}
		return s
	}
	addr := func(u string) string {
		if r.Address != "" && strings.TrimRight(u, "/") == r.URI {
			return r.Address
		}
		return u
	}
	if deb822 {
		stanzas := reStanzaGap.Split(string(b), -1)
		for si, st := range stanzas {
			mine := false
			for _, s := range deb822Stanzas([]byte(st)) {
				for _, u := range s.uris {
					mine = mine || (s.enabled && strings.TrimRight(u, "/") == r.URI)
				}
			}
			if !mine {
				continue
			}
			lines := strings.Split(st, "\n")
			for i, l := range lines {
				k, v, ok := strings.Cut(l, ":")
				if !ok || strings.HasPrefix(l, "#") || strings.HasPrefix(l, " ") {
					continue
				}
				f := strings.Fields(v)
				switch strings.ToLower(strings.TrimSpace(k)) {
				case "uris":
					for j := range f {
						f[j] = addr(f[j])
					}
					lines[i] = strings.TrimSpace(k) + ": " + strings.Join(f, " ")
				case "suites":
					for j := range f {
						f[j] = move(f[j])
					}
					lines[i] = strings.TrimSpace(k) + ": " + strings.Join(f, " ")
				}
			}
			stanzas[si] = strings.Join(lines, "\n")
		}
		return []byte(strings.Join(stanzas, "\n\n"))
	}
	lines := strings.Split(string(b), "\n")
	for i, raw := range lines {
		on, u, suite, ok := parseDebLine(raw)
		if !ok || !on || strings.TrimRight(u, "/") != r.URI || suiteBase(suite) != from {
			continue
		}
		f := strings.Fields(raw)
		for j := range f {
			if f[j] == u {
				f[j] = addr(u)
				if j+1 < len(f) && f[j+1] == suite {
					f[j+1] = move(suite)
				}
				break
			}
		}
		lines[i] = strings.Join(f, " ")
	}
	return []byte(strings.Join(lines, "\n"))
}

// stillRefused is apt, after a run, still refusing the address r now names.
func stillRefused(out []byte, r AptRefused) bool {
	uris, _ := aptRefusedRepos(out)
	return hasString(uris, strings.TrimRight(r.repo(), "/"))
}

// withoutPGDG leaves out apt.postgresql.org, which the PGDG fix covers.
func withoutPGDG(rs []AptRefused) []AptRefused {
	out := []AptRefused{}
	for _, r := range rs {
		if !pgdgHost(r.URI) {
			out = append(out, r)
		}
	}
	return out
}

func removeRefused(rs []AptRefused, uri string) []AptRefused {
	out := []AptRefused{}
	for _, r := range rs {
		if r.URI != uri {
			out = append(out, r)
		}
	}
	return out
}

// fixRefused points r's entry at the suite its repository serves, or turns
// its file off, keeping a copy in keep. A file pointed elsewhere is put
// back as it was when apt still refuses it.
func (a *PackageApplier) fixRefused(ctx context.Context, r AptRefused, keep string) (string, error) {
	path := filepath.Join(aptSourcesRoot, r.File)
	name := filepath.Base(r.File)
	if r.Action == "off" {
		a.update(func(s *PackageRunStatus) {
			s.Step, s.Message = "refused", "turning off "+r.Host+" in /etc/apt/"+r.File
		})
		if err := moveFile(path, filepath.Join(keep, name)); err != nil {
			return "", fmt.Errorf("could not turn off /etc/apt/%s: %w", r.File, err)
		}
		fmt.Fprintf(a.lw, "argus: turned off %s (it serves no release Argus asked for) by moving %s to %s\n",
			r.Host, r.File, keep)
		return "turned off " + r.Host + " by moving " + name + " aside", nil
	}
	where := r.Want
	if r.Address != "" {
		where = r.Address + " " + r.Want
	}
	a.update(func(s *PackageRunStatus) {
		s.Step, s.Message = "refused", "pointing "+r.URI+" at "+where+" in /etc/apt/"+r.File
	})
	orig, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("could not read /etc/apt/%s: %w", r.File, err)
	}
	if err := os.WriteFile(filepath.Join(keep, name), orig, 0o600); err != nil {
		return "", fmt.Errorf("could not keep a copy of /etc/apt/%s: %w", r.File, err)
	}
	mode := os.FileMode(0o644)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	if err := writeFileAtomic(path, pointRefused(orig, strings.HasSuffix(path, ".sources"), r), mode); err != nil {
		return "", fmt.Errorf("could not write /etc/apt/%s: %w", r.File, err)
	}
	var b strings.Builder
	_, err = a.Run(ctx, io.MultiWriter(&b, a.lw), aptEnv, "apt-get", append(append([]string{}, aptLock...),
		"-q", "update")...)
	if err != nil || stillRefused([]byte(b.String()), r) {
		_ = writeFileAtomic(path, orig, mode)
		return "", fmt.Errorf("apt still refused %s, so /etc/apt/%s was put back as it was", where, r.File)
	}
	fmt.Fprintf(a.lw, "argus: pointed %s at %s in /etc/apt/%s\n", r.URI, where, r.File)
	if r.Address != "" {
		return "pointed " + r.Host + " at " + where, nil
	}
	return "pointed " + r.Host + " at " + r.Want, nil
}
