package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

/*
A country mirror that answers, but refuses a file an upgrade needs.

Seen 2027-01-02 on an Indonesian server: apt-get update read
id.archive.ubuntu.com without a complaint, and do-release-upgrade then got
"403 Forbidden" for one package of the new release
(pool/main/g/gpgmepp/libgpgmepp7_2.0.0-2_amd64.deb), tried three times within
a second and gave up before changing anything, with "Please check your
Internet connection". packages_mirror.go offered the switch to the main
archive only when apt-get update could not reach the mirror, so the run ended
on the upgrader's words and nothing on the Updates tab could put it right.

Now a fetch the upgrade could not make from the system's country mirror is
checked against the main archive: when archive.ubuntu.com (deb.debian.org)
has that very file, the refusal is kept (mirrorRefusedFile in the state dir),
the run says so in those words, and every report from then on offers the
switch (AptSourcesFix.Mirror, with File set) until apt no longer names the
mirror or mirrorRefusedFor has passed. The switch is the apt_sources_fix run
a person asks for and approves, as for a mirror that stopped answering;
nothing changes on its own. And before the next release upgrade changes
anything, the mirror is asked for the file again: still refused, the run
stops there and says to switch first, rather than installing the current
release's updates and failing at the same file an hour later.
*/

// mirrorRefusal is a file the system's country mirror would not serve
// during an upgrade, while the main archive has it.
type mirrorRefusal struct {
	// Host is the mirror, To the main archive.
	Host string `json:"host"`
	To   string `json:"to"`
	// URL is the file the mirror refused, Why what apt said about it
	// ("403  Forbidden").
	URL string    `json:"url"`
	Why string    `json:"why"`
	At  time.Time `json:"at"`
}

// mirrorRefusedFile keeps the last refusal, in the agent's state dir.
const mirrorRefusedFile = "mirror-refused.json"

// mirrorRefusedFor is how long a refusal is offered for: a mirror that
// refuses a file usually serves it again once it has synced, and then the
// offer would only be a lasting change nobody needs.
var mirrorRefusedFor = 7 * 24 * time.Hour

// reFetchFailed reads a file apt could not fetch, in apt's output or the
// upgrader's log:
//
//	E: Failed to fetch http://id.archive.ubuntu.com/ubuntu/pool/main/g/gpgmepp/libgpgmepp7_2.0.0-2_amd64.deb  403  Forbidden [IP: 202.79.180.254 80]
//	2027-01-02 14:02:35,941 ERROR IOError in cache.commit(): 'Failed to fetch http://… 403  Forbidden [IP: 202.79.180.254 80]
var reFetchFailed = regexp.MustCompile(`Failed to fetch (https?://[^\s'"()]+)\s*([^\[\n']*)`)

// fetchFailure is one file apt could not fetch.
type fetchFailure struct{ url, why string }

// fetchFailures are the files out says apt could not fetch, each once, in
// the order first named.
func fetchFailures(out []byte) []fetchFailure {
	var res []fetchFailure
	seen := map[string]bool{}
	for _, m := range reFetchFailed.FindAllSubmatch(out, -1) {
		u := string(m[1])
		if seen[u] {
			continue
		}
		seen[u] = true
		why := strings.Join(strings.Fields(strings.TrimRight(string(m[2]), " .)")), " ")
		res = append(res, fetchFailure{url: u, why: why})
	}
	return res
}

// mirrorProbe asks for a file with HEAD and says the HTTP status, 0 when
// nothing answered. A var so tests do not reach the network.
var mirrorProbe = func(ctx context.Context, u string) int {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u, nil)
	if err != nil {
		return 0
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// refusedByMirror is the file the system's country mirror would not serve,
// when every failed fetch in out was from that one mirror and the main
// archive has the first of them. nil otherwise: a server that could not
// fetch from security.ubuntu.com either has a problem a switch does not fix.
func refusedByMirror(ctx context.Context, out []byte, now time.Time) *mirrorRefusal {
	fails := fetchFailures(out)
	if len(fails) == 0 {
		return nil
	}
	host := sourceHost(fails[0].url)
	to := mainArchive(host)
	if to == "" || !osArchive(fails[0].url) {
		return nil
	}
	for _, f := range fails[1:] {
		if sourceHost(f.url) != host {
			return nil
		}
	}
	u, err := url.Parse(fails[0].url)
	if err != nil || u.Path == "" {
		return nil
	}
	if mirrorProbe(ctx, "http://"+to+u.EscapedPath()) != http.StatusOK {
		return nil
	}
	return &mirrorRefusal{Host: host, To: to, URL: fails[0].url, Why: fails[0].why, At: now.UTC()}
}

// file is the name of the file refused.
func (r *mirrorRefusal) file() string {
	u, err := url.Parse(r.URL)
	if err != nil {
		return r.URL
	}
	return path.Base(u.Path)
}

// said is what the mirror answered, in words: "403 Forbidden".
func (r *mirrorRefusal) said() string {
	if r.Why == "" {
		return "an error"
	}
	return inSentence(strings.Join(strings.Fields(r.Why), " "))
}

func keepMirrorRefusal(stateDir string, r *mirrorRefusal) {
	if stateDir == "" || r == nil {
		return
	}
	_ = writeFileAtomic(filepath.Join(stateDir, mirrorRefusedFile), mustJSON(r), 0o600)
}

func forgetMirrorRefusal(stateDir string) {
	if stateDir != "" {
		_ = os.Remove(filepath.Join(stateDir, mirrorRefusedFile))
	}
}

// readMirrorRefusal is the refusal kept, nil when there is none, it is
// older than mirrorRefusedFor, or apt no longer names the mirror.
func readMirrorRefusal(stateDir string, now time.Time) *mirrorRefusal {
	if stateDir == "" {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(stateDir, mirrorRefusedFile))
	if err != nil {
		return nil
	}
	var r mirrorRefusal
	if json.Unmarshal(b, &r) != nil || r.Host == "" || r.To == "" || now.Sub(r.At) > mirrorRefusedFor ||
		len(mirrorFiles(r.Host)) == 0 {
		forgetMirrorRefusal(stateDir)
		return nil
	}
	return &r
}

// mirrorFiles are the sources files, under /etc/apt, with an entry on host
// that apt reads.
func mirrorFiles(host string) []string {
	var files []string
	seen := map[string]bool{}
	for _, e := range aptSourceEntries() {
		if e.on && e.host == host && !seen[e.file] {
			seen[e.file] = true
			files = append(files, e.file)
		}
	}
	sort.Strings(files)
	return files
}

// withRefusedMirror adds the kept refusal to a report's offer, so the
// switch is offered on a check that itself went fine. f is returned as it
// was when it already offers a switch or there is nothing kept.
func withRefusedMirror(stateDir string, now time.Time, f *AptSourcesFix) *AptSourcesFix {
	if f != nil && f.Mirror != nil {
		return f
	}
	r := readMirrorRefusal(stateDir, now)
	if r == nil {
		return f
	}
	if f == nil {
		f = &AptSourcesFix{}
	}
	// Why is the mirror's answer alone; File and Host say the rest.
	f.Mirror = &AptMirror{Host: r.Host, To: r.To, Files: mirrorFiles(r.Host), File: r.file(), RefusedAt: &r.At,
		Why: r.said()}
	f.Fingerprint = f.fingerprint()
	return f
}

// mirrorRefusedSteps are what to do after a mirror refused a file.
func mirrorRefusedSteps(r *mirrorRefusal, again string) []string {
	return []string{
		"On the Updates tab, press Use " + r.To + "… and approve it: Argus points apt at " + r.To + " instead of " +
			r.Host + ", keeps a copy of each file it changes in " + aptBackupDir + ", and puts them back if apt " +
			"cannot read " + r.To + ".",
		again,
	}
}

// mirrorRefused is the outcome of an upgrade step (tool) that failed
// because the system's country mirror refused a file while the main
// archive has it, and no package changed since since. The refusal is kept
// either way, so the next reports offer the switch. nil when out shows no
// such refusal, or dpkg changed something: then the usual part-way outcome
// is the one to give.
func (a *PackageApplier) mirrorRefused(ctx context.Context, tool string, out []byte, since time.Time,
	info *ReleaseInfo, log string) *outcomeError {
	r := refusedByMirror(ctx, out, a.Now())
	if r == nil {
		return nil
	}
	keepMirrorRefusal(a.Plan.StateDir, r)
	fmt.Fprintf(a.lw, "argus: the mirror %s refused %s (%s); %s has it\n", r.Host, r.URL, r.said(), r.To)
	a.lw.Flush()
	if dpkgChangedSince(since) != ChangedNo {
		return nil
	}
	why := fmt.Sprintf("the mirror %s answered %s for %s", r.Host, r.said(), r.file())
	msg := fmt.Sprintf("%s could not download %s from the mirror %s, which answered %s, so it stopped before "+
		"changing any package: nothing was changed and the server is still on %s. This is the mirror, not the "+
		"server's Internet connection: the main archive %s has that file. Argus can point apt at %s instead "+
		"(Use %s… on the Updates tab, which you approve), then ask for the upgrade again", tool, r.file(), r.Host,
		r.said(), info.Current, r.To, r.To, r.To)
	if log != "" {
		msg += ". Its log is " + log
	}
	return &outcomeError{msg: msg,
		outcome: RunOutcome{Changed: ChangedNo, Why: why,
			Next: mirrorRefusedSteps(r, "Ask for the upgrade to "+info.NextName+" again.")}}
}

// mirrorStillRefuses is, before a release upgrade changes anything, the
// kept refusal asked again: nil when the mirror serves the file now (and
// the refusal is forgotten) or nothing is kept, the reason to stop
// otherwise. A mirror that does not answer at all is left to the upgrade,
// which says so in its own words.
func (a *PackageApplier) mirrorStillRefuses(ctx context.Context, info *ReleaseInfo) *outcomeError {
	r := readMirrorRefusal(a.Plan.StateDir, a.Now())
	if r == nil {
		return nil
	}
	a.update(func(s *PackageRunStatus) { s.Message = "asking " + r.Host + " again for the file it refused" })
	code := mirrorProbe(ctx, r.URL)
	if code == http.StatusOK || code == 0 {
		if code == http.StatusOK {
			fmt.Fprintf(a.lw, "argus: the mirror %s serves %s again\n", r.Host, r.file())
			forgetMirrorRefusal(a.Plan.StateDir)
		}
		return nil
	}
	said := fmt.Sprintf("%d %s", code, http.StatusText(code))
	why := fmt.Sprintf("the mirror %s still answers %s for %s", r.Host, said, r.file())
	msg := fmt.Sprintf("not upgraded, nothing was changed: %s, a file the upgrade to %s needs and that it "+
		"refused on %s too. %s has it: point apt at %s first (Use %s… on the Updates tab), then ask for the "+
		"upgrade again", why, info.NextName, r.At.Format("2 January"), r.To, r.To, r.To)
	fmt.Fprintln(a.lw, "argus: "+why)
	return &outcomeError{msg: msg, outcome: RunOutcome{Changed: ChangedNo, Why: why,
		Next: mirrorRefusedSteps(r, "Ask for the upgrade to "+info.NextName+" again.")}}
}
