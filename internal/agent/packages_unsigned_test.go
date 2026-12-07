package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The look that failed on 2026-12-07: Docker's entry trusted a key apt did
// not have, apt read every other source, and Argus failed the whole check
// with "apt-get update failed (exit 100): The repository ... is not
// signed", so the console showed the list from the look before.
const dockerUnsigned = `Hit:1 http://archive.ubuntu.com/ubuntu noble InRelease
Hit:2 http://security.ubuntu.com/ubuntu noble-security InRelease
Get:3 https://download.docker.com/linux/ubuntu noble InRelease [48.8 kB]
Err:3 https://download.docker.com/linux/ubuntu noble InRelease
  The following signatures couldn't be verified because the public key is not available: NO_PUBKEY A8468D64C2FFC519
Reading package lists...
W: GPG error: https://download.docker.com/linux/ubuntu noble InRelease: The following signatures couldn't be verified because the public key is not available: NO_PUBKEY A8468D64C2FFC519
E: The repository 'https://download.docker.com/linux/ubuntu noble InRelease' is not signed.
N: Updating from such a repository can't be done securely, and is therefore disabled by default.
N: See apt-secure(8) manpage for repository creation and user configuration details.
`

// The same on apt 3, which checks with sqv and names the full fingerprint.
const dockerUnsignedSqv = `Hit:1 http://archive.ubuntu.com/ubuntu resolute InRelease
Get:2 https://download.docker.com/linux/ubuntu noble InRelease [48.8 kB]
Err:2 https://download.docker.com/linux/ubuntu noble InRelease
  Sub-process /usr/bin/sqv returned an error code (1), error message is: Missing key 667D4C10C1A7ED9ECA5C32622FD0C4F477550D68, which is needed to verify signature.
W: OpenPGP signature verification failed: https://download.docker.com/linux/ubuntu noble InRelease: Sub-process /usr/bin/sqv returned an error code (1), error message is: Missing key 667D4C10C1A7ED9ECA5C32622FD0C4F477550D68, which is needed to verify signature.
E: The repository 'https://download.docker.com/linux/ubuntu noble InRelease' is not signed.
`

// vendorTestKey is an ed25519 key made with gpg for these tests: primary
// 667D4C10C1A7ED9ECA5C32622FD0C4F477550D68, signing subkey
// 65A8AAFC833CB4B02EA82CF9A8468D64C2FFC519.
const vendorTestKey = `-----BEGIN PGP PUBLIC KEY BLOCK-----

mDMEaxZtSRYJKwYBBAHaRw8BAQdAVU1RUyQotc+bo04XJy2jEojnmDNsHDC3iSBx
6ITbvnS0IUFyZ3VzIFRlc3QgPHRlc3RAZXhhbXBsZS5pbnZhbGlkPoiTBBMWCgA7
FiEEZn1MEMGn7Z7KXDJiL9DE9HdVDWgFAmsWbUkCGwMFCwkIBwICIgIGFQoJCAsC
BBYCAwECHgcCF4AACgkQL9DE9HdVDWg52AD/WfZvnOU2De/whvB8eL9bnS7YFfrx
4OwTatfoOnTwVgwBAPtwFWUE8oPpitre0v4fSoCv4ow173JMGWG8QShmbJ8LuDME
axZtTRYJKwYBBAHaRw8BAQdABkJwYy3zBGCr30SfuF3XPcFryYTvD9pZo6tOGqQL
12CI7wQYFgoAIBYhBGZ9TBDBp+2eylwyYi/QxPR3VQ1oBQJrFm1NAhsCAIEJEC/Q
xPR3VQ1odiAEGRYKAB0WIQRlqKr8gzy0sC6oLPmoRo1kwv/FGQUCaxZtTQAKCRCo
Ro1kwv/FGW0MAQDFKt093B+ZGhsxanbNsotZA89GCKLG/K876rYDD1PfrwD7BR6S
e91MCu04B+c0u0N5CDvGTnIYiLKzu4y6+bTOAwfxfgEAr+LtwWUx04nX5YrXX8EH
MMqoZI7f3W5x5MzjdTtQILYBAMJW/Bks2phwt2qwZkIyyZAi/LTOl25FZ84+r42L
XHoD
=wCGr
-----END PGP PUBLIC KEY BLOCK-----
`

const dockerList = "deb [arch=amd64 signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/ubuntu noble stable\n"

func TestAThirdPartySourceAptCannotCheckIsAWarningNotAFailedLook(t *testing.T) {
	newReleaseHost(t, "ID=ubuntu\nVERSION_ID=\"24.04\"\nVERSION_CODENAME=noble\n")
	writeSources(t, map[string]string{"docker.list": dockerList})
	for name, out := range map[string]string{"gpgv": dockerUnsigned, "sqv": dockerUnsignedSqv} {
		r := (&scriptedRun{}).on("apt-get -o DPkg::Lock::Timeout=120 -q update", out, 100)
		rep, err := PackageChecker{Run: r.run, Look: aptLook}.Check(context.Background())
		if err != nil || rep.Error != "" {
			t.Fatalf("%s: the look failed over a third party's signature: %v %q", name, err, rep.Error)
		}
		if rep.AptSources == nil || len(rep.AptSources.Unsigned) != 1 || rep.AptSources.Fingerprint == "" {
			t.Fatalf("%s: apt sources = %+v", name, rep.AptSources)
		}
		u := rep.AptSources.Unsigned[0]
		if u.URI != "https://download.docker.com/linux/ubuntu" || u.Suite != "noble" || u.Problem != "missing" ||
			len(u.Keys) != 1 || u.File != "sources.list.d/docker.list" ||
			u.SignedBy != "/etc/apt/keyrings/docker.gpg" || u.KeyURL != "https://download.docker.com/linux/ubuntu/gpg" ||
			u.KeyFile != "/etc/apt/keyrings/argus-download.docker.com.asc" || u.Action != "key" {
			t.Fatalf("%s: unsigned = %+v", name, u)
		}
	}
}

// The operating system's own archive failing its signature is still a
// failed look: its security fixes come from it.
func TestTheSystemsOwnArchiveUnsignedStillFails(t *testing.T) {
	out := strings.ReplaceAll(dockerUnsigned, "https://download.docker.com/linux/ubuntu", "http://archive.ubuntu.com/ubuntu")
	if onlyThirdPartyRefused([]byte(out)) {
		t.Fatal("the archive's signature was taken for a warning")
	}
	if !onlyThirdPartyRefused([]byte(dockerUnsigned)) {
		t.Fatal("Docker alone was not a warning")
	}
}

func TestKeyProblem(t *testing.T) {
	for why, want := range map[string]string{
		"The following signatures were invalid: EXPKEYSIG 8D81803C0EBFCD88 Docker Release (CE deb)": "expired",
		"NO_PUBKEY 7EA0A9C3F273FCD8": "missing",
		"Signing key on 9DC858229FC7DD38854AE2D88D81803C0EBFCD88 is not bound: No binding signature at time": "weak",
		"REVKEYSIG 8D81803C0EBFCD88": "revoked",
		"BADSIG 8D81803C0EBFCD88":    "unverified",
	} {
		if got := keyProblem(why); got != want {
			t.Errorf("%q: %s, want %s", why, got, want)
		}
	}
}

// A vendor Argus does not know the key of is offered off when alone in its
// file, and never guessed at.
func TestAnUnsignedSourceOfAnUnknownVendorIsOnlyOfferedOff(t *testing.T) {
	newReleaseHost(t, resoluteOS)
	writeSources(t, map[string]string{"vendor.list": "deb https://apt.example.com/repo noble main\n"})
	out := []byte(strings.ReplaceAll(dockerUnsigned, "https://download.docker.com/linux/ubuntu", "https://apt.example.com/repo"))
	us := aptUnsigned(out)
	if len(us) != 1 || us[0].KeyURL != "" || us[0].Action != "off" {
		t.Fatalf("unsigned = %+v", us)
	}
	writeSources(t, map[string]string{"vendor.list": "deb https://apt.example.com/repo noble main\ndeb https://other.example.com/apt noble main\n"})
	us = aptUnsigned(out)
	if len(us) != 1 || us[0].Action != "" || !strings.Contains(us[0].WhyNot, "other sources too") {
		t.Fatalf("unsigned = %+v", us)
	}
}

func TestOpenPGPFingerprints(t *testing.T) {
	fps, err := openpgpPublicKeys([]byte(vendorTestKey))
	if err != nil {
		t.Fatal(err)
	}
	if len(fps) != 2 || fps[0] != "667D4C10C1A7ED9ECA5C32622FD0C4F477550D68" ||
		fps[1] != "65A8AAFC833CB4B02EA82CF9A8468D64C2FFC519" {
		t.Fatalf("fingerprints = %v", fps)
	}
	for _, id := range []string{"A8468D64C2FFC519", "2FD0C4F477550D68", "667d4c10c1a7ed9eca5c32622fd0c4f477550d68"} {
		if !keyListed(fps, id) {
			t.Errorf("%s not found", id)
		}
	}
	if keyListed(fps, "8D81803C0EBFCD88") {
		t.Error("found a key that is not there")
	}
	raw, _ := dearmor([]byte(vendorTestKey))
	again, err := openpgpPublicKeys(armorKey(raw))
	if err != nil || len(again) != 2 || again[0] != fps[0] {
		t.Fatalf("armored again: %v %v", again, err)
	}
	if _, err := openpgpPublicKeys([]byte("<html>Not Found</html>")); err == nil {
		t.Error("read a web page as a key")
	}
	// A secret key packet (tag 5) is never written to a keyring.
	if _, err := openpgpPublicKeys(append([]byte{0xc5, 0x01, 0x04}, raw...)); err == nil {
		t.Error("took a secret key")
	}
}

func TestSetSignedBy(t *testing.T) {
	uri := "https://download.docker.com/linux/ubuntu"
	k := "/etc/apt/keyrings/argus-download.docker.com.asc"
	for in, want := range map[string]string{
		dockerList: "deb [arch=amd64 signed-by=" + k + "] https://download.docker.com/linux/ubuntu noble stable\n",
		"deb https://download.docker.com/linux/ubuntu noble stable\ndeb http://archive.ubuntu.com/ubuntu noble main\n": "deb [signed-by=" + k + "] https://download.docker.com/linux/ubuntu noble stable\ndeb http://archive.ubuntu.com/ubuntu noble main\n",
		"deb [ arch=amd64 ] https://download.docker.com/linux/ubuntu/ noble stable\n":                                  "deb [arch=amd64 signed-by=" + k + "] https://download.docker.com/linux/ubuntu/ noble stable\n",
	} {
		if got := string(setSignedBy([]byte(in), false, uri, k)); got != want {
			t.Errorf("%q:\n got %q\nwant %q", in, got, want)
		}
	}
	src := "Types: deb\nURIs: https://download.docker.com/linux/ubuntu\nSuites: noble\nComponents: stable\nSigned-By: /etc/apt/keyrings/docker.gpg\n"
	want := "Types: deb\nURIs: https://download.docker.com/linux/ubuntu\nSuites: noble\nComponents: stable\nSigned-By: " + k + "\n"
	if got := string(setSignedBy([]byte(src), true, uri, k)); got != want {
		t.Errorf("sources:\n got %q\nwant %q", got, want)
	}
	src = "Types: deb\nURIs: https://download.docker.com/linux/ubuntu\nSuites: noble\nComponents: stable\n"
	if got := string(setSignedBy([]byte(src), true, uri, k)); got != src+"Signed-By: "+k+"\n" {
		t.Errorf("sources without signed-by: %q", got)
	}
}

// A key written into a .sources stanza is not replaced by a run.
func TestAnInlineKeyIsLeftToAPerson(t *testing.T) {
	newReleaseHost(t, resoluteOS)
	writeSources(t, map[string]string{"docker.sources": "Types: deb\nURIs: https://download.docker.com/linux/ubuntu\n" +
		"Suites: noble\nComponents: stable\nSigned-By:\n -----BEGIN PGP PUBLIC KEY BLOCK-----\n .\n abc\n"})
	us := aptUnsigned([]byte(dockerUnsigned))
	if len(us) != 1 || us[0].Action != "" || !strings.Contains(us[0].WhyNot, "carries the key itself") {
		t.Fatalf("unsigned = %+v", us)
	}
}

// fakeKey serves body at Docker's key address; asked counts the calls.
func fakeKey(t *testing.T, body string) *int {
	t.Helper()
	old := pgdgFetch
	n := 0
	pgdgFetch = func(_ context.Context, url string) ([]byte, int, error) {
		n++
		if url != "https://download.docker.com/linux/ubuntu/gpg" {
			return nil, 0, errors.New("asked " + url)
		}
		return []byte(body), http.StatusOK, nil
	}
	t.Cleanup(func() { pgdgFetch = old })
	return &n
}

// dockerFixRun answers apt update as apt would: Docker unsigned until its
// entry trusts a keyring that exists, unless broken.
func dockerFixRun(dir string, broken bool) *scriptRun {
	return &scriptRun{on: map[string]func(io.Writer, []string) int{
		"apt-get -o DPkg::Lock::Timeout=120 -q update": func(w io.Writer, _ []string) int {
			b, _ := os.ReadFile(filepath.Join(dir, "docker.list"))
			_, err := os.Stat(onHost("/etc/apt/keyrings/argus-download.docker.com.asc"))
			if broken || err != nil || !strings.Contains(string(b), "argus-download.docker.com.asc") {
				fmt.Fprint(w, dockerUnsigned)
				return 100
			}
			fmt.Fprint(w, "Hit:1 http://archive.ubuntu.com/ubuntu noble InRelease\nHit:2 https://download.docker.com/linux/ubuntu noble InRelease\n")
			return 0
		},
	}}
}

func TestApplyAptSourcesFixInstallsTheVendorsKey(t *testing.T) {
	newReleaseHost(t, "ID=ubuntu\nVERSION_ID=\"24.04\"\nVERSION_CODENAME=noble\n")
	dir := writeSources(t, map[string]string{"docker.list": dockerList})
	fakeKey(t, vendorTestKey)
	a := aptFixApplier(t, dockerFixRun(dir, false), "")
	f := aptSourcesFix(osRelease(), false, nil, nil, aptUnsigned([]byte(dockerUnsigned)))
	a.Plan.Expect = f.Fingerprint
	st := a.Apply(context.Background())
	if st.State != RunDone || !strings.Contains(st.Message, "download.docker.com's signing key from https://download.docker.com/linux/ubuntu/gpg") {
		t.Fatalf("run = %+v", st)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "docker.list"))
	if !strings.Contains(string(b), "signed-by=/etc/apt/keyrings/argus-download.docker.com.asc") {
		t.Errorf("docker.list = %q", b)
	}
	if k, _ := os.ReadFile(onHost("/etc/apt/keyrings/argus-download.docker.com.asc")); !strings.HasPrefix(string(k), "-----BEGIN PGP PUBLIC KEY BLOCK-----") {
		t.Errorf("key = %q", k)
	}
	if m, _ := filepath.Glob(filepath.Join(aptBackupDir, "*", "docker.list")); len(m) != 1 {
		t.Errorf("no copy kept: %v", m)
	}
}

// A key that does not hold the one apt asked for is never installed: the
// download is the vendor's, but the check is apt's.
func TestApplyAptSourcesFixRefusesAKeyAptDidNotAskFor(t *testing.T) {
	newReleaseHost(t, "ID=ubuntu\nVERSION_ID=\"24.04\"\nVERSION_CODENAME=noble\n")
	dir := writeSources(t, map[string]string{"docker.list": dockerList})
	fakeKey(t, vendorTestKey)
	out := strings.ReplaceAll(dockerUnsigned, "A8468D64C2FFC519", "8D81803C0EBFCD88")
	a := aptFixApplier(t, &scriptRun{on: map[string]func(io.Writer, []string) int{
		"apt-get -o DPkg::Lock::Timeout=120 -q update": func(w io.Writer, _ []string) int {
			fmt.Fprint(w, out)
			return 100
		},
	}}, "")
	f := aptSourcesFix(osRelease(), false, nil, nil, aptUnsigned([]byte(out)))
	a.Plan.Expect = f.Fingerprint
	st := a.Apply(context.Background())
	if st.State == RunDone || !strings.Contains(st.Message, "does not hold 8D81803C0EBFCD88") {
		t.Fatalf("run = %+v", st)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "docker.list")); string(b) != dockerList {
		t.Errorf("docker.list = %q", b)
	}
	if _, err := os.Stat(onHost("/etc/apt/keyrings/argus-download.docker.com.asc")); err == nil {
		t.Error("the key was written")
	}
}

// apt still refusing the repository with the new key puts both back.
func TestApplyAptSourcesFixPutsBackAKeyAptStillRefuses(t *testing.T) {
	newReleaseHost(t, "ID=ubuntu\nVERSION_ID=\"24.04\"\nVERSION_CODENAME=noble\n")
	dir := writeSources(t, map[string]string{"docker.list": dockerList})
	fakeKey(t, vendorTestKey)
	a := aptFixApplier(t, dockerFixRun(dir, true), "")
	f := aptSourcesFix(osRelease(), false, nil, nil, aptUnsigned([]byte(dockerUnsigned)))
	a.Plan.Expect = f.Fingerprint
	st := a.Apply(context.Background())
	if st.State == RunDone || !strings.Contains(st.Message, "put back as they were") {
		t.Fatalf("run = %+v", st)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "docker.list")); string(b) != dockerList {
		t.Errorf("docker.list = %q", b)
	}
	if _, err := os.Stat(onHost("/etc/apt/keyrings/argus-download.docker.com.asc")); err == nil {
		t.Error("the key was left behind")
	}
}
