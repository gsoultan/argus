package agent

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // OpenPGP v4 fingerprints are SHA-1 by definition.
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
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
)

/*
A third-party source apt will not read because it cannot check the
repository's signature.

A server's check failed with "apt-get update failed (exit 100): The
repository 'https://download.docker.com/linux/ubuntu noble InRelease' is not
signed", and the console went on showing the list from the look before. apt
had read every other source; only Docker's was turned away, because the key
its entry trusts (signed-by) was missing, expired, or no longer accepted.

Now such a source is a warning like a refused one (packages_refused.go): the
check carries on with what the other sources offer, so the operating
system's own updates still show and install. The warning names the
repository, the key apt asked for and what apt said. Where Argus knows where
the vendor publishes its signing key, an apt_sources_fix run downloads it
over HTTPS, refuses it unless it holds the key apt named, installs it under
/etc/apt/keyrings, points the entry's signed-by at it, and runs apt update;
if apt still cannot check the repository, the key and the entry are put
back. Where Argus does not know, the run can only turn the source off.

The operating system's own archive failing its signature is not a warning:
its security fixes come from it, so the check fails as before.
*/

// AptUnsigned is a third-party source apt would not read on its last
// refresh because it could not check the repository's signature.
type AptUnsigned struct {
	// URI is the entry's address as apt names it; Host its server; Suite
	// the suite it named.
	URI   string `json:"uri"`
	Host  string `json:"host"`
	Suite string `json:"suite"`
	// Problem is what was wrong with the key: "missing", "expired",
	// "revoked", "weak" (apt no longer accepts how it was signed) or
	// "unverified".
	Problem string `json:"problem"`
	// Keys are the key ids or fingerprints apt named.
	Keys []string `json:"keys,omitempty"`
	// Why is apt's own words about the signature.
	Why string `json:"why,omitempty"`
	// File is the sources file that lists it, under /etc/apt.
	File string `json:"file,omitempty"`
	// SignedBy is the keyring the entry trusts now, "" when it names none.
	SignedBy string `json:"signed_by,omitempty"`
	// KeyURL is where the vendor publishes its signing key, when Argus
	// knows; KeyFile where a run puts it.
	KeyURL  string `json:"key_url,omitempty"`
	KeyFile string `json:"key_file,omitempty"`
	// Action is what a run does: "key" (installs the vendor's key and
	// points signed-by at it), "off" (moves the file aside), or "" when it
	// is left to a person, for the reason in WhyNot.
	Action string `json:"action,omitempty"`
	WhyNot string `json:"why_not,omitempty"`
}

// reAptNotSigned reads apt's refusal of a repository whose signature it
// could not check:
//
//	E: The repository 'https://download.docker.com/linux/ubuntu noble InRelease' is not signed.
var reAptNotSigned = regexp.MustCompile(`^E: The repository '(\S+) (\S+) InRelease' is (?:not|no longer) signed`)

// reAptSigError reads what apt said about the signature, gpgv's wording
// (apt 2) and sqv's (apt 3):
//
//	W: GPG error: https://download.docker.com/linux/ubuntu noble InRelease: The following signatures couldn't be verified because the public key is not available: NO_PUBKEY 7EA0A9C3F273FCD8
//	W: OpenPGP signature verification failed: https://download.docker.com/linux/ubuntu noble InRelease: Sub-process /usr/bin/sqv returned an error code (1), error message is: Missing key 9DC858229FC7DD38854AE2D88D81803C0EBFCD88, which is needed to verify signature.
var reAptSigError = regexp.MustCompile(`^W: (?:GPG error|OpenPGP signature verification failed): (\S+) (\S+) InRelease: (.*)$`)

// reAptKeyID is a key apt names in what it said.
var reAptKeyID = regexp.MustCompile(`(?:NO_PUBKEY|EXPKEYSIG|REVKEYSIG|BADSIG|EXPSIG|Missing key|Signing key on|key) ([0-9A-Fa-f]{16,64})\b`)

// aptUnsignedRepos reads apt's refusals for a signature, with what it said
// about each, in the order apt printed them.
func aptUnsignedRepos(out []byte) []AptUnsigned {
	var res []AptUnsigned
	why := map[string]string{}
	lines := strings.Split(string(out), "\n")
	for _, line := range lines {
		if m := reAptSigError.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			why[strings.TrimRight(m[1], "/")+" "+m[2]] = strings.TrimSpace(m[3])
		}
	}
	seen := map[string]bool{}
	for _, line := range lines {
		m := reAptNotSigned.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		u := strings.TrimRight(m[1], "/")
		if seen[u] {
			continue
		}
		seen[u] = true
		w := why[u+" "+m[2]]
		r := AptUnsigned{URI: u, Host: sourceHost(u), Suite: m[2], Why: tail([]byte(w), 400), Problem: keyProblem(w)}
		for _, k := range reAptKeyID.FindAllStringSubmatch(w, -1) {
			if id := strings.ToUpper(k[1]); !hasString(r.Keys, id) {
				r.Keys = append(r.Keys, id)
			}
		}
		res = append(res, r)
	}
	return res
}

// keyProblem names what apt said was wrong with the key.
func keyProblem(why string) string {
	switch {
	case strings.Contains(why, "EXPKEYSIG") || strings.Contains(why, "EXPSIG") || strings.Contains(why, "expired"):
		return "expired"
	case strings.Contains(why, "REVKEYSIG") || strings.Contains(why, "revoked"):
		return "revoked"
	case strings.Contains(why, "NO_PUBKEY") || strings.Contains(why, "Missing key") ||
		strings.Contains(why, "public key is not available"):
		return "missing"
	case strings.Contains(why, "not bound") || strings.Contains(why, "SHA1") || strings.Contains(why, "Policy rejected"):
		return "weak"
	}
	return "unverified"
}

// aptUnsigned reads the third-party sources apt would not read for their
// signature, and finds what a run can do with each.
func aptUnsigned(out []byte) []AptUnsigned {
	var res []AptUnsigned
	for _, r := range aptUnsignedRepos(out) {
		if osArchive(r.URI) {
			continue
		}
		r.KeyURL = vendorKeyURL(r.URI)
		r.locate()
		res = append(res, r)
	}
	return res
}

// vendorKeyURL is where a vendor publishes the key its apt repository is
// signed with, always over HTTPS; "" when Argus does not know.
func vendorKeyURL(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return ""
	}
	p := strings.Trim(u.Path, "/")
	switch strings.ToLower(u.Hostname()) {
	case "download.docker.com":
		// https://download.docker.com/linux/ubuntu → .../linux/ubuntu/gpg
		parts := strings.Split(p, "/")
		if len(parts) == 2 && parts[0] == "linux" && reDistroName.MatchString(parts[1]) {
			return "https://download.docker.com/linux/" + parts[1] + "/gpg"
		}
	case "packages.redis.io":
		return "https://packages.redis.io/gpg"
	case "apt.postgresql.org", "apt-archive.postgresql.org":
		return "https://www.postgresql.org/media/keys/ACCC4CF8.asc"
	case "packages.microsoft.com":
		return "https://packages.microsoft.com/keys/microsoft.asc"
	case "deb.nodesource.com":
		return "https://deb.nodesource.com/gpgkey/nodesource-repo.gpg.key"
	case "apt.grafana.com":
		return "https://apt.grafana.com/gpg.key"
	case "apt.releases.hashicorp.com":
		return "https://apt.releases.hashicorp.com/gpg"
	case "nginx.org":
		return "https://nginx.org/keys/nginx_signing.key"
	}
	return ""
}

var reDistroName = regexp.MustCompile(`^[a-z]{2,20}$`)

// etcKeyrings is where a run writes a vendor's key.
const etcKeyrings = "/etc/apt/keyrings/"

// onHost is a path under /etc/apt as it is on this host: under
// aptSourcesRoot, which tests move.
func onHost(p string) string {
	if strings.HasPrefix(p, "/etc/apt/") {
		return filepath.Join(aptSourcesRoot, strings.TrimPrefix(p, "/etc/apt/"))
	}
	return p
}

// locate finds the file that lists r, the keyring it trusts, and what a
// run can do with it.
func (r *AptUnsigned) locate() {
	r.File, r.SignedBy, r.KeyFile, r.Action, r.WhyNot = "", "", "", "", ""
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
	b, err := os.ReadFile(filepath.Join(aptSourcesRoot, e.file))
	if err != nil {
		r.WhyNot = "/etc/apt/" + e.file + " could not be read"
		return
	}
	signed, inline, several := entrySignedBy(b, strings.HasSuffix(e.file, ".sources"), r.URI)
	r.SignedBy = signed
	if r.KeyURL == "" {
		switch {
		case !strings.HasPrefix(e.file, "sources.list.d/"):
			r.WhyNot = "Argus does not know where " + r.Host + " publishes its signing key, and it is in /etc/apt/" +
				e.file + ", beside the system's own sources; fix it there by hand"
		case !e.alone:
			r.WhyNot = "Argus does not know where " + r.Host + " publishes its signing key, and /etc/apt/" + e.file +
				" lists other sources too, which would go with it; fix it there by hand"
		default:
			r.Action = "off"
		}
		return
	}
	switch {
	case inline:
		r.WhyNot = "its entry in /etc/apt/" + e.file + " carries the key itself; replace it there by hand"
	case several:
		r.WhyNot = "its entry in /etc/apt/" + e.file + " trusts more than one keyring; fix it there by hand"
	case e.mixed:
		r.WhyNot = "its entry in /etc/apt/" + e.file + " names other addresses too, which would trust the new key " +
			"with it; fix it there by hand"
	default:
		r.Action = "key"
		r.KeyFile = r.keyFile()
	}
}

// keyFile is where a run writes the key: the keyring the entry already
// trusts when it is an armored one under /etc/apt/keyrings, else a new one
// there named for the host.
func (r AptUnsigned) keyFile() string {
	if strings.HasPrefix(r.SignedBy, etcKeyrings) && strings.HasSuffix(r.SignedBy, ".asc") &&
		!strings.Contains(strings.TrimPrefix(r.SignedBy, etcKeyrings), "/") {
		return r.SignedBy
	}
	return etcKeyrings + "argus-" + r.Host + ".asc"
}

// entrySignedBy reads the signed-by of the enabled entries naming uri.
// inline is a key written into a .sources stanza; several is more than one
// keyring, or entries that disagree.
func entrySignedBy(b []byte, deb822 bool, uri string) (path string, inline, several bool) {
	var found []string
	note := func(v string) {
		for _, p := range strings.FieldsFunc(v, func(c rune) bool { return c == ',' || c == ' ' }) {
			if !hasString(found, p) {
				found = append(found, p)
			}
		}
	}
	if deb822 {
		for _, st := range reStanzaGap.Split(string(b), -1) {
			if !stanzaNames(st, uri) {
				continue
			}
			lines := strings.Split(st, "\n")
			for i, l := range lines {
				k, v, ok := strings.Cut(l, ":")
				if !ok || strings.HasPrefix(l, "#") || strings.HasPrefix(l, " ") ||
					!strings.EqualFold(strings.TrimSpace(k), "signed-by") {
					continue
				}
				if strings.TrimSpace(v) == "" || (i+1 < len(lines) && strings.HasPrefix(lines[i+1], " ")) {
					inline = true
					continue
				}
				note(strings.TrimSpace(v))
			}
		}
	} else {
		for _, raw := range strings.Split(string(b), "\n") {
			opts, u, ok := debLineOptions(raw)
			if !ok || strings.TrimRight(u, "/") != uri {
				continue
			}
			for _, o := range opts {
				if k, v, ok := strings.Cut(o, "="); ok && strings.EqualFold(k, "signed-by") {
					note(v)
				}
			}
		}
	}
	if len(found) == 1 {
		return found[0], inline, false
	}
	return "", inline, len(found) > 1
}

// stanzaNames is an enabled .sources stanza naming uri.
func stanzaNames(st, uri string) bool {
	for _, s := range deb822Stanzas([]byte(st)) {
		for _, u := range s.uris {
			if s.enabled && strings.TrimRight(u, "/") == uri {
				return true
			}
		}
	}
	return false
}

// debLineOptions reads an enabled "deb [opts] uri ..." or "deb-src" line:
// its options and address.
func debLineOptions(raw string) (opts []string, uri string, ok bool) {
	line := strings.TrimSpace(raw)
	if c := strings.Index(line, " #"); c > 0 {
		line = line[:c]
	}
	f := strings.Fields(line)
	if len(f) < 3 || (f[0] != "deb" && f[0] != "deb-src") {
		return nil, "", false
	}
	i := 1
	if strings.HasPrefix(f[1], "[") {
		for ; i < len(f); i++ {
			o := strings.Trim(f[i], "[]")
			if o != "" {
				opts = append(opts, o)
			}
			if strings.HasSuffix(f[i], "]") {
				break
			}
		}
		i++
	}
	if i >= len(f) {
		return nil, "", false
	}
	return opts, f[i], true
}

// setSignedBy points the entries naming uri at keyring.
func setSignedBy(b []byte, deb822 bool, uri, keyring string) []byte {
	if deb822 {
		stanzas := reStanzaGap.Split(string(b), -1)
		for si, st := range stanzas {
			if !stanzaNames(st, uri) {
				continue
			}
			lines := strings.Split(strings.TrimRight(st, "\n"), "\n")
			set := false
			for i, l := range lines {
				k, _, ok := strings.Cut(l, ":")
				if ok && !strings.HasPrefix(l, "#") && !strings.HasPrefix(l, " ") &&
					strings.EqualFold(strings.TrimSpace(k), "signed-by") {
					lines[i] = strings.TrimSpace(k) + ": " + keyring
					set = true
				}
			}
			if !set {
				lines = append(lines, "Signed-By: "+keyring)
			}
			stanzas[si] = strings.Join(lines, "\n")
			if strings.HasSuffix(st, "\n") {
				stanzas[si] += "\n"
			}
		}
		return []byte(strings.Join(stanzas, "\n\n"))
	}
	lines := strings.Split(string(b), "\n")
	for i, raw := range lines {
		opts, u, ok := debLineOptions(raw)
		if !ok || strings.TrimRight(u, "/") != uri {
			continue
		}
		var keep []string
		for _, o := range opts {
			if k, _, ok := strings.Cut(o, "="); !ok || !strings.EqualFold(k, "signed-by") {
				keep = append(keep, o)
			}
		}
		keep = append(keep, "signed-by="+keyring)
		f := strings.Fields(strings.TrimSpace(raw))
		rest := f[1:]
		if len(opts) > 0 || (len(rest) > 0 && strings.HasPrefix(rest[0], "[")) {
			for j, w := range rest {
				if strings.HasSuffix(w, "]") {
					rest = rest[j+1:]
					break
				}
			}
		}
		lines[i] = f[0] + " [" + strings.Join(keep, " ") + "] " + strings.Join(rest, " ")
	}
	return []byte(strings.Join(lines, "\n"))
}

// unsignedFingerprint names what a run would change, contents included.
func unsignedFingerprint(h interface{ Write([]byte) (int, error) }, us []AptUnsigned) {
	for _, u := range us {
		if u.Action == "" {
			continue
		}
		b, _ := os.ReadFile(filepath.Join(aptSourcesRoot, u.File))
		s := sha256.Sum256(b)
		k, _ := os.ReadFile(onHost(u.KeyFile))
		ks := sha256.Sum256(k)
		_, _ = h.Write([]byte(u.Action + " " + u.File + " " + u.URI + " " + u.KeyURL + " " + u.KeyFile + " " +
			hex.EncodeToString(s[:]) + " " + hex.EncodeToString(ks[:]) + "\n"))
	}
}

func removeUnsigned(us []AptUnsigned, uri string) []AptUnsigned {
	out := []AptUnsigned{}
	for _, u := range us {
		if u.URI != uri {
			out = append(out, u)
		}
	}
	return out
}

// stillUnsigned is apt, after a run, still refusing r for its signature.
func stillUnsigned(out []byte, r AptUnsigned) bool {
	for _, u := range aptUnsignedRepos(out) {
		if u.URI == r.URI {
			return true
		}
	}
	return false
}

// maxKeyBytes bounds a vendor's key file; real ones are a few kilobytes.
const maxKeyBytes = 1 << 20

// fixUnsigned installs the vendor's key for r, or turns its file off,
// keeping copies in keep. The key and the entry are put back as they were
// when apt still cannot check the repository.
func (a *PackageApplier) fixUnsigned(ctx context.Context, r AptUnsigned, keep string) (string, error) {
	path := filepath.Join(aptSourcesRoot, r.File)
	name := filepath.Base(r.File)
	if r.Action == "off" {
		a.update(func(s *PackageRunStatus) {
			s.Step, s.Message = "unsigned", "turning off "+r.Host+" in /etc/apt/"+r.File
		})
		if err := moveFile(path, filepath.Join(keep, name)); err != nil {
			return "", fmt.Errorf("could not turn off /etc/apt/%s: %w", r.File, err)
		}
		fmt.Fprintf(a.lw, "argus: turned off %s (its signature could not be checked) by moving %s to %s\n",
			r.Host, r.File, keep)
		return "turned off " + r.Host + " by moving " + name + " aside", nil
	}
	a.update(func(s *PackageRunStatus) {
		s.Step, s.Message = "unsigned", "downloading "+r.Host+"'s signing key from "+r.KeyURL
	})
	body, code, err := pgdgFetch(ctx, r.KeyURL)
	switch {
	case err != nil:
		return "", fmt.Errorf("could not download %s's key from %s (%v); nothing was changed", r.Host, r.KeyURL, err)
	case code != http.StatusOK:
		return "", fmt.Errorf("%s answered %d for %s's key; nothing was changed", r.KeyURL, code, r.Host)
	case len(body) > maxKeyBytes:
		return "", fmt.Errorf("%s is not a signing key (%d bytes); nothing was changed", r.KeyURL, len(body))
	}
	fps, err := openpgpPublicKeys(body)
	if err != nil {
		return "", fmt.Errorf("%s is not a signing key Argus can read (%v); nothing was changed", r.KeyURL, err)
	}
	for _, id := range r.Keys {
		if !keyListed(fps, id) {
			return "", fmt.Errorf("the key at %s does not hold %s, the key apt asked for; nothing was changed",
				r.KeyURL, id)
		}
	}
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
	keyPath := onHost(r.KeyFile)
	oldKey, keyErr := os.ReadFile(keyPath)
	hadKey := keyErr == nil
	if hadKey {
		if err := os.WriteFile(filepath.Join(keep, filepath.Base(keyPath)), oldKey, 0o600); err != nil {
			return "", fmt.Errorf("could not keep a copy of %s: %w", r.KeyFile, err)
		}
	}
	putBack := func() {
		_ = writeFileAtomic(path, orig, mode)
		if hadKey {
			_ = writeFileAtomic(keyPath, oldKey, 0o644)
		} else {
			_ = os.Remove(keyPath)
		}
	}
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o755); err != nil {
		return "", fmt.Errorf("could not make %s: %w", filepath.Dir(r.KeyFile), err)
	}
	if err := writeFileAtomic(keyPath, armorKey(body), 0o644); err != nil {
		putBack()
		return "", fmt.Errorf("could not write %s: %w", r.KeyFile, err)
	}
	if r.SignedBy != r.KeyFile {
		fixed := setSignedBy(orig, strings.HasSuffix(path, ".sources"), r.URI, r.KeyFile)
		if err := writeFileAtomic(path, fixed, mode); err != nil {
			putBack()
			return "", fmt.Errorf("could not write /etc/apt/%s: %w", r.File, err)
		}
	}
	fmt.Fprintf(a.lw, "argus: installed %s's signing key from %s as %s\n", r.Host, r.KeyURL, r.KeyFile)
	a.update(func(s *PackageRunStatus) { s.Message = "asking apt to read " + r.Host + " with its new key" })
	var b strings.Builder
	_, err = a.Run(ctx, io.MultiWriter(&b, a.lw), aptEnv, "apt-get", append(append([]string{}, aptLock...),
		"-q", "update")...)
	if err != nil || stillUnsigned([]byte(b.String()), r) {
		putBack()
		return "", fmt.Errorf("apt still could not check %s's signature with the key from %s, so the key and "+
			"/etc/apt/%s were put back as they were", r.Host, r.KeyURL, r.File)
	}
	fmt.Fprintf(a.lw, "argus: apt reads %s again\n", r.URI)
	return "installed " + r.Host + "'s signing key from " + r.KeyURL + " as " + r.KeyFile, nil
}

/* ── OpenPGP, as far as checking a key file goes ─────────────────────────── */

// openpgpPublicKeys reads a key file, armored or not, and gives the
// fingerprints of its keys and subkeys, upper-case hex. It refuses a file
// with a secret key in it, or none at all.
func openpgpPublicKeys(b []byte) ([]string, error) {
	raw, err := dearmor(b)
	if err != nil {
		return nil, err
	}
	var fps []string
	primary := false
	for len(raw) > 0 {
		tag, body, rest, err := openpgpPacket(raw)
		if err != nil {
			return nil, err
		}
		raw = rest
		switch tag {
		case 5, 7:
			return nil, errors.New("it holds a secret key")
		case 6, 14:
			primary = primary || tag == 6
			if fp := openpgpFingerprint(body); fp != "" {
				fps = append(fps, fp)
			}
		}
	}
	if !primary || len(fps) == 0 {
		return nil, errors.New("it holds no public key")
	}
	return fps, nil
}

// keyListed is id, a key id or fingerprint as apt names it, among fps.
func keyListed(fps []string, id string) bool {
	id = strings.ToUpper(id)
	for _, fp := range fps {
		// v4 key ids are a fingerprint's last 16 digits, v6 its first.
		if fp == id || strings.HasSuffix(fp, id) || strings.HasPrefix(fp, id) {
			return true
		}
	}
	return false
}

// dearmor gives the binary packets of an armored key, or b itself.
func dearmor(b []byte) ([]byte, error) {
	s := string(bytes.TrimSpace(b))
	if !strings.HasPrefix(s, "-----BEGIN PGP PUBLIC KEY BLOCK-----") {
		if len(b) > 0 && b[0]&0x80 != 0 {
			return b, nil
		}
		return nil, errors.New("not an OpenPGP key")
	}
	lines := strings.Split(strings.ReplaceAll(s, "\r", ""), "\n")
	var data strings.Builder
	inBody := false
	for _, l := range lines[1:] {
		l = strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "-----END"):
			out, err := base64.StdEncoding.DecodeString(data.String())
			if err != nil {
				return nil, fmt.Errorf("its armor does not decode: %w", err)
			}
			return out, nil
		case !inBody:
			// Headers ("Version: ...") end at the first blank line; some
			// keys have none and start at once.
			if l == "" {
				inBody = true
			} else if !strings.Contains(l, ": ") {
				inBody = true
				data.WriteString(l)
			}
		case strings.HasPrefix(l, "="):
			// The checksum line.
		default:
			data.WriteString(l)
		}
	}
	return nil, errors.New("its armor has no end")
}

// armorKey is what is written to an .asc keyring: the vendor's armored key
// as published, or a binary one armored.
func armorKey(b []byte) []byte {
	if bytes.HasPrefix(bytes.TrimSpace(b), []byte("-----BEGIN PGP PUBLIC KEY BLOCK-----")) {
		return append(bytes.TrimSpace(b), '\n')
	}
	enc := base64.StdEncoding.EncodeToString(b)
	var out strings.Builder
	out.WriteString("-----BEGIN PGP PUBLIC KEY BLOCK-----\n\n")
	for len(enc) > 64 {
		out.WriteString(enc[:64] + "\n")
		enc = enc[64:]
	}
	out.WriteString(enc + "\n")
	c := crc24(b)
	out.WriteString("=" + base64.StdEncoding.EncodeToString([]byte{byte(c >> 16), byte(c >> 8), byte(c)}) + "\n")
	out.WriteString("-----END PGP PUBLIC KEY BLOCK-----\n")
	return []byte(out.String())
}

// crc24 is the armor checksum of RFC 4880 6.1.
func crc24(b []byte) uint32 {
	crc := uint32(0xB704CE)
	for _, c := range b {
		crc ^= uint32(c) << 16
		for range 8 {
			crc <<= 1
			if crc&0x1000000 != 0 {
				crc ^= 0x1864CFB
			}
		}
	}
	return crc & 0xFFFFFF
}

// openpgpPacket reads one packet: its tag, body and what follows it.
func openpgpPacket(b []byte) (tag int, body, rest []byte, err error) {
	if len(b) < 2 || b[0]&0x80 == 0 {
		return 0, nil, nil, errors.New("not an OpenPGP packet")
	}
	var n, hdr int
	if b[0]&0x40 != 0 { // new format
		tag = int(b[0] & 0x3f)
		switch l := int(b[1]); {
		case l < 192:
			n, hdr = l, 2
		case l < 224:
			if len(b) < 3 {
				return 0, nil, nil, errors.New("short packet")
			}
			n, hdr = (l-192)<<8+int(b[2])+192, 3
		case l == 255:
			if len(b) < 6 {
				return 0, nil, nil, errors.New("short packet")
			}
			n, hdr = int(binary.BigEndian.Uint32(b[2:6])), 6
		default:
			return 0, nil, nil, errors.New("partial-length packets are not a key")
		}
	} else { // old format
		tag = int(b[0]>>2) & 0x0f
		switch b[0] & 3 {
		case 0:
			n, hdr = int(b[1]), 2
		case 1:
			if len(b) < 3 {
				return 0, nil, nil, errors.New("short packet")
			}
			n, hdr = int(binary.BigEndian.Uint16(b[1:3])), 3
		case 2:
			if len(b) < 5 {
				return 0, nil, nil, errors.New("short packet")
			}
			n, hdr = int(binary.BigEndian.Uint32(b[1:5])), 5
		default:
			return 0, nil, nil, errors.New("indeterminate-length packets are not a key")
		}
	}
	if n < 0 || hdr+n > len(b) {
		return 0, nil, nil, errors.New("short packet")
	}
	return tag, b[hdr : hdr+n], b[hdr+n:], nil
}

// openpgpFingerprint is a public key packet's fingerprint: SHA-1 for v4
// (RFC 4880 12.2), SHA-256 for v6 (RFC 9580 5.5.4). "" for other versions.
func openpgpFingerprint(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	switch body[0] {
	case 4:
		h := sha1.New() //nolint:gosec // the v4 fingerprint is defined as SHA-1.
		h.Write([]byte{0x99, byte(len(body) >> 8), byte(len(body))})
		h.Write(body)
		return strings.ToUpper(hex.EncodeToString(h.Sum(nil)))
	case 6:
		h := sha256.New()
		var n [4]byte
		binary.BigEndian.PutUint32(n[:], uint32(len(body)))
		h.Write(append([]byte{0x9B}, n[:]...))
		h.Write(body)
		return strings.ToUpper(hex.EncodeToString(h.Sum(nil)))
	}
	return ""
}
