package agent

import (
	"strings"
	"testing"
)

func TestAptMirrorFailedSaysWhoAnswered(t *testing.T) {
	out := []byte(`Hit:5 http://archive.ubuntu.com/ubuntu resolute-backports InRelease
Hit:3 http://archive.ubuntu.com/ubuntu resolute InRelease
Reading package lists...
E: Failed to fetch http://archive.ubuntu.com/ubuntu/dists/resolute-updates/InRelease  521  <none> [IP: 104.20.28.246 80]
E: The repository 'http://archive.ubuntu.com/ubuntu resolute-updates InRelease' is no longer signed.
`)
	got := aptMirrorFailed(out)
	for _, want := range []string{"archive.ubuntu.com answered HTTP 521 from 104.20.28.246", "proxy", "resolves archive.ubuntu.com"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q lacks %q", got, want)
		}
	}
	if strings.HasSuffix(got, ".") {
		t.Errorf("ends with a full stop the page adds itself: %q", got)
	}
	if aptMirrorFailed([]byte("E: Could not get lock /var/lib/dpkg/lock-frontend")) != "" {
		t.Error("a lock is not a mirror failing")
	}
}

func TestAptErrorPrefersDpkgsReason(t *testing.T) {
	out := []byte(`Purging configuration files for cloudflared (2022.12.1)…
rm: cannot remove '/usr/local/bin/cloudflared': No such file or directory
dpkg: error processing package cloudflared (--purge):
 old cloudflared package postrm maintainer script subprocess failed with exit status 1
Errors were encountered while processing:
 cloudflared
E: Sub-process /usr/bin/dpkg returned an error code (1)
`)
	got := aptError(out)
	want := "cloudflared (--purge): old cloudflared package postrm maintainer script subprocess failed with exit status 1"
	if got != want {
		t.Fatalf("aptError = %q, want %q", got, want)
	}
}
