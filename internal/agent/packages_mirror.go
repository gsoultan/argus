package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

/*
A country mirror that stopped answering. Ubuntu installs point apt at the
installer's country mirror (id.archive.ubuntu.com, de.archive.ubuntu.com),
which is a volunteer's server: when it goes away, every look for updates
fails with "Could not connect to id.archive.ubuntu.com:80 ... connection
timed out" until someone edits sources.list. Debian's ftp.<cc>.debian.org
mirrors are the same.

apt-get update already runs again on such a failure (packages_apt_retry.go).
When it still fails, and only that one country mirror failed, the check asks
the main archive (archive.ubuntu.com, deb.debian.org) whether it answers. If
it does, the report offers to point apt there (AptSourcesFix.Mirror), and an
apt_sources_fix run does it when a person asks: every entry naming the
mirror is pointed at the main archive, the files as they were kept in
/var/backups/argus-apt-sources, and put back if apt still cannot read the
archive. Nothing changes on its own: a mirror outage is often short, and
sources are a lasting change.
*/

// AptMirror is the system archive's country mirror apt could not reach,
// and the main archive a run can point apt at instead.
type AptMirror struct {
	// Host is the mirror (id.archive.ubuntu.com), To the main archive
	// (archive.ubuntu.com), Why what apt said (for a refused file, the
	// mirror's answer: "403 Forbidden").
	Host string `json:"host"`
	To   string `json:"to"`
	Why  string `json:"why"`
	// Files are the sources files naming Host, under /etc/apt.
	Files []string `json:"files"`
	// File is, when the mirror answered but refused a file an upgrade
	// needed, that file's name, and RefusedAt when
	// (packages_mirror_refused.go); both absent for a mirror that stopped
	// answering.
	File      string     `json:"file,omitempty"`
	RefusedAt *time.Time `json:"refused_at,omitempty"`
}

var (
	reUbuntuCountryMirror = regexp.MustCompile(`^[a-z]{2,3}\.archive\.ubuntu\.com$`)
	reDebianCountryMirror = regexp.MustCompile(`^ftp\d?\.[a-z]{2,3}\.debian\.org$`)
)

// mainArchive is the distribution's own archive for a country mirror, ""
// when host is not one.
func mainArchive(host string) string {
	switch h := strings.ToLower(host); {
	case reUbuntuCountryMirror.MatchString(h):
		return "archive.ubuntu.com"
	case reDebianCountryMirror.MatchString(h):
		return "deb.debian.org"
	}
	return ""
}

// mirrorDownError is a look for updates that failed because the system's
// country mirror did not answer while the main archive does.
type mirrorDownError struct {
	msg    string
	mirror AptMirror
}

func (e *mirrorDownError) Error() string { return e.msg }

// aptMirrorDown reads apt-get update's output for the one country mirror
// of the system's archive that could not be reached, when it is the only
// part of the system's archive that failed. nil otherwise: a server that
// cannot reach security.ubuntu.com either has a network problem a mirror
// switch does not fix.
func aptMirrorDown(out []byte) *AptMirror {
	var m *AptMirror
	for _, line := range strings.Split(string(out), "\n") {
		f := reAptFetchFail.FindStringSubmatch(strings.TrimSpace(line))
		if f == nil || !osArchive(f[1]) {
			continue
		}
		host := sourceHost(f[1])
		to := mainArchive(host)
		if to == "" || !mirrorUnanswered(line, f[2]) || (m != nil && m.Host != host) {
			return nil
		}
		if m == nil {
			m = &AptMirror{Host: host, To: to, Why: strings.TrimSpace(f[2])}
		}
	}
	return m
}

// mirrorUnanswered is apt not reaching the mirror, or the mirror failing
// with a server error.
func mirrorUnanswered(line, why string) bool {
	for _, s := range aptNetMarks {
		if strings.Contains(why, s) {
			return true
		}
	}
	hm := reAptHTTPFail.FindStringSubmatch(line)
	return hm != nil && hm[2][0] == '5'
}

// archiveAnswers asks the main archive for this release's InRelease, the
// file apt fetches first. A var so tests do not reach the network.
var archiveAnswers = func(ctx context.Context, to, codename string) bool {
	path := "/ubuntu/dists/"
	if to == "deb.debian.org" {
		path = "/debian/dists/"
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "http://"+to+path+url.PathEscape(codename)+"/InRelease", nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// mirrorFix is the mirror apt could not reach as something a run can put
// right: the files that name it, when the main archive answers. nil when
// there is nothing to offer.
func mirrorFix(ctx context.Context, out []byte, codename string) *AptMirror {
	m := aptMirrorDown(out)
	if m == nil || codename == "" {
		return nil
	}
	m.Files = mirrorFiles(m.Host)
	if len(m.Files) == 0 || !archiveAnswers(ctx, m.To, codename) {
		return nil
	}
	return m
}

// mirrorDown turns a failed refresh into a mirrorDownError when a mirror
// switch would fix it, and returns err as it was otherwise.
func mirrorDown(ctx context.Context, out []byte, err error) error {
	m := mirrorFix(ctx, out, osRelease()["VERSION_CODENAME"])
	if m == nil {
		return err
	}
	return &mirrorDownError{mirror: *m, msg: fmt.Sprintf("apt could not reach the mirror %s (%s), so what is "+
		"waiting is not known. %s answers; Argus can point apt at it instead", m.Host, inSentence(m.Why), m.To)}
}

func inSentence(s string) string { return strings.TrimRight(strings.TrimSpace(s), ". ") }

// mirrorFingerprint names the files a mirror switch would change, contents
// included.
func mirrorFingerprint(h io.Writer, m *AptMirror) {
	if m == nil {
		return
	}
	for _, f := range m.Files {
		b, _ := os.ReadFile(filepath.Join(aptSourcesRoot, f))
		s := sha256.Sum256(b)
		fmt.Fprintf(h, "mirror %s %s %s %s\n", m.Host, m.To, f, hex.EncodeToString(s[:]))
	}
}

// reMirrorURI matches an address on a host, in a .list line or a
// .sources URIs field.
func reMirrorURI(host string) *regexp.Regexp {
	return regexp.MustCompile(`(https?://)` + regexp.QuoteMeta(host) + `(/|\s|$)`)
}

// pointAtArchive rewrites every address on m.Host to m.To.
func pointAtArchive(b []byte, m AptMirror) []byte {
	return reMirrorURI(m.Host).ReplaceAll(b, []byte("${1}"+m.To+"${2}"))
}

// switchMirror points apt at the main archive, keeping each file as it was
// in keep, runs apt-get update, and puts the files back if the system's
// archive still fails. It says what it did.
func (a *PackageApplier) switchMirror(ctx context.Context, m AptMirror, keep string) (string, error) {
	a.update(func(s *PackageRunStatus) {
		s.Step, s.Message = "mirror", "pointing apt at "+m.To+" instead of "+m.Host
	})
	type was struct {
		path string
		b    []byte
		mode os.FileMode
	}
	var changed []was
	restore := func() {
		for _, w := range changed {
			_ = writeFileAtomic(w.path, w.b, w.mode)
		}
	}
	for _, f := range m.Files {
		path := filepath.Join(aptSourcesRoot, f)
		orig, err := os.ReadFile(path)
		if err != nil {
			restore()
			return "", fmt.Errorf("could not read /etc/apt/%s: %v", f, err)
		}
		mode := os.FileMode(0o644)
		if st, err := os.Stat(path); err == nil {
			mode = st.Mode().Perm()
		}
		if err := os.WriteFile(filepath.Join(keep, strings.ReplaceAll(f, "/", "_")), orig, 0o600); err != nil {
			restore()
			return "", fmt.Errorf("could not keep a copy of /etc/apt/%s: %v", f, err)
		}
		if err := writeFileAtomic(path, pointAtArchive(orig, m), mode); err != nil {
			restore()
			return "", fmt.Errorf("could not write /etc/apt/%s: %v", f, err)
		}
		changed = append(changed, was{path, orig, mode})
		fmt.Fprintf(a.lw, "argus: /etc/apt/%s now names %s instead of %s\n", f, m.To, m.Host)
	}
	out, code, err := aptUpdate(ctx, a.Run, a.lw, append(append([]string{}, aptLock...), "-q", "update")...)
	if err == nil && code == 0 {
		err = aptFetchFailed(out)
	}
	var ue *unreachableError
	if err != nil && !errors.As(err, &ue) || code != 0 {
		restore()
		why := "apt still could not read " + m.To
		if err != nil {
			why += ": " + err.Error()
		}
		return "", errors.New(why + "; the files were put back as they were")
	}
	// A file the mirror refused is no longer asked of it.
	forgetMirrorRefusal(a.Plan.StateDir)
	return "pointed apt at " + m.To + " instead of " + m.Host, nil
}
