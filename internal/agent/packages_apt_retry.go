package agent

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"
)

// aptRetryWaits are the pauses before each further apt-get update when the
// last one failed in a way that passes by itself: one run, then one more per
// entry. A mirror mid-sync is usually whole again within a minute or two.
var aptRetryWaits = []time.Duration{10 * time.Second, 30 * time.Second, 60 * time.Second}

// aptUpdate runs apt-get update with args, and runs it again, after a pause,
// while it fails only in ways that pass by themselves (aptTransient): a
// mirror caught mid-sync, or the system's own archive briefly out of reach.
// Each run's output goes to log as it comes; what is returned is the last
// run's alone, so whatever reads it sees only what is still wrong. Anything
// else apt refuses, such as an unsigned repository or a missing release, is
// returned from the first run as it was.
func aptUpdate(ctx context.Context, run cmdRunner, log io.Writer, args ...string) ([]byte, int, error) {
	for attempt := 0; ; attempt++ {
		var b bytes.Buffer
		w := io.Writer(&b)
		if log != nil {
			w = io.MultiWriter(&b, log)
		}
		code, err := run(ctx, w, aptEnv, "apt-get", args...)
		why := aptTransient(b.Bytes())
		if err != nil || why == "" || attempt >= len(aptRetryWaits) {
			return b.Bytes(), code, err
		}
		wait := aptRetryWaits[attempt]
		if log != nil {
			fmt.Fprintf(log, "argus: %s; running apt-get update again in %s (attempt %d of %d)\n",
				why, wait, attempt+2, len(aptRetryWaits)+1)
		}
		if !sleepCtx(ctx, wait) {
			return b.Bytes(), code, err
		}
	}
}

// aptSyncMarks are what apt says of a list that changed under it while it
// downloaded: the mirror was being synced, and the next run finds it whole.
//
//	E: Failed to fetch http://ports.ubuntu.com/ubuntu-ports/dists/noble-security/main/binary-arm64/Packages.xz  File has unexpected size (1385400 != 1385620). Mirror sync in progress? [IP: 185.125.190.39 80]
//	E: Failed to fetch http://archive.ubuntu.com/ubuntu/dists/noble-updates/main/binary-amd64/by-hash/SHA256/…  Hash Sum mismatch
var aptSyncMarks = []string{"File has unexpected size", "Mirror sync in progress", "Hash Sum mismatch",
	"Hashes of expected file"}

// aptNetMarks are what apt says when it could not reach a source at all.
// They pass by themselves often enough to be worth another try, but only for
// the system's own archive: a third party's source that is gone for good
// would otherwise make every check wait out every pause.
var aptNetMarks = []string{"Temporary failure resolving", "Could not connect to", "Connection timed out",
	"Connection failed", "Could not resolve", "Unable to connect to"}

// aptTransient says why apt-get update's output is worth running again, in
// words for the log, and "" when nothing in it passes by itself.
func aptTransient(out []byte) string {
	for _, line := range strings.Split(string(out), "\n") {
		m := reAptFetchFail.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		host := m[1]
		if u, err := url.Parse(m[1]); err == nil && u.Host != "" {
			host = u.Host
		}
		for _, s := range aptSyncMarks {
			if strings.Contains(m[2], s) {
				return host + " was being synced while apt read it (" + s + ")"
			}
		}
		if !osArchive(m[1]) {
			continue
		}
		for _, s := range aptNetMarks {
			if strings.Contains(m[2], s) {
				return host + " could not be reached (" + s + ")"
			}
		}
		if hm := reAptHTTPFail.FindStringSubmatch(line); hm != nil && hm[2][0] == '5' {
			return host + " answered HTTP " + hm[2]
		}
	}
	return ""
}

// aptStillSyncing says, in words, that a mirror was still mid-sync after
// every run aptUpdate gave it, and "" when apt failed some other way.
func aptStillSyncing(out []byte) string {
	why := aptTransient(out)
	for _, s := range aptSyncMarks {
		if strings.HasSuffix(why, "("+s+")") {
			return fmt.Sprintf("apt could not refresh its lists: %s, and still was after %d tries over %s. "+
				"Mirrors finish syncing by themselves, usually within minutes; look for updates again later, and "+
				"if it keeps happening, point apt at another mirror", why, len(aptRetryWaits)+1, aptRetryTotal())
		}
	}
	return ""
}

// aptRetryTotal is how long aptUpdate waits between runs, in all.
func aptRetryTotal() time.Duration {
	var d time.Duration
	for _, w := range aptRetryWaits {
		d += w
	}
	return d
}
