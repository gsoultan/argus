package agent

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

const (
	aptSyncOut = `Hit:1 http://ports.ubuntu.com/ubuntu-ports noble InRelease
Get:2 http://ports.ubuntu.com/ubuntu-ports noble-security InRelease [126 kB]
Err:3 http://ports.ubuntu.com/ubuntu-ports noble-security/main arm64 Packages
  File has unexpected size (1385400 != 1385620). Mirror sync in progress? [IP: 185.125.190.39 80]
E: Failed to fetch http://ports.ubuntu.com/ubuntu-ports/dists/noble-security/main/binary-arm64/Packages.xz  File has unexpected size (1385400 != 1385620). Mirror sync in progress? [IP: 185.125.190.39 80]
   Hashes of expected file:
    - Filesize:1385620 [weak]
E: Some index files failed to download. They have been ignored, or old ones used instead.
`
	aptHashOut = `E: Failed to fetch http://archive.ubuntu.com/ubuntu/dists/noble-updates/main/binary-amd64/by-hash/SHA256/abc  Hash Sum mismatch
E: Some index files failed to download. They have been ignored, or old ones used instead.
`
	aptOKOut = `Hit:1 http://ports.ubuntu.com/ubuntu-ports noble InRelease
Reading package lists...
`
	aptUnsignedOut = `Get:1 https://packages.example.com/apt stable InRelease
Err:1 https://packages.example.com/apt stable InRelease
  The following signatures couldn't be verified because the public key is not available: NO_PUBKEY 0123456789ABCDEF
E: The repository 'https://packages.example.com/apt stable InRelease' is not signed.
`
	aptOSDownOut = `Err:1 http://archive.ubuntu.com/ubuntu noble InRelease
  Temporary failure resolving 'archive.ubuntu.com'
W: Failed to fetch http://archive.ubuntu.com/ubuntu/dists/noble/InRelease  Temporary failure resolving 'archive.ubuntu.com'
W: Some index files failed to download. They have been ignored, or old ones used instead.
`
	aptThirdDownOut = `Hit:1 http://archive.ubuntu.com/ubuntu noble InRelease
Err:2 https://packages.example.com/apt stable InRelease
  Could not connect to packages.example.com:443 (203.0.113.9), connection timed out
W: Failed to fetch https://packages.example.com/apt/dists/stable/InRelease  Could not connect to packages.example.com:443 (203.0.113.9), connection timed out
W: Some index files failed to download. They have been ignored, or old ones used instead.
`
	aptOS503Out = `Err:1 http://archive.ubuntu.com/ubuntu noble InRelease
  503  Service Unavailable [IP: 91.189.91.82 80]
E: Failed to fetch http://archive.ubuntu.com/ubuntu/dists/noble/InRelease  503  Service Unavailable [IP: 91.189.91.82 80]
E: Some index files failed to download. They have been ignored, or old ones used instead.
`
)

// scriptedApt answers apt-get update with each of outs in turn, the last one
// for ever after, exiting 100 when the output has an E: line.
type scriptedApt struct {
	outs  []string
	calls int
}

func (s *scriptedApt) run(_ context.Context, w io.Writer, _ []string, name string, _ ...string) (int, error) {
	out := s.outs[min(s.calls, len(s.outs)-1)]
	s.calls++
	if name != "apt-get" {
		return 1, nil
	}
	_, _ = io.WriteString(w, out)
	if strings.Contains(out, "\nE: ") || strings.HasPrefix(out, "E: ") {
		return 100, nil
	}
	return 0, nil
}

func noAptWaits(t *testing.T) {
	t.Helper()
	old := aptRetryWaits
	aptRetryWaits = []time.Duration{0, 0, 0}
	t.Cleanup(func() { aptRetryWaits = old })
}

func TestAptTransient(t *testing.T) {
	for _, tc := range []struct {
		name, out string
		want      string // a part of the reason; "" for none
	}{
		{"mirror sync, size", aptSyncOut, "ports.ubuntu.com was being synced"},
		{"mirror sync, hash", aptHashOut, "Hash Sum mismatch"},
		{"os archive unreachable", aptOSDownOut, "archive.ubuntu.com could not be reached"},
		{"os archive 503", aptOS503Out, "answered HTTP 503"},
		{"third party unreachable", aptThirdDownOut, ""},
		{"unsigned repository", aptUnsignedOut, ""},
		{"clean run", aptOKOut, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := aptTransient([]byte(tc.out))
			if tc.want == "" && got != "" {
				t.Fatalf("aptTransient = %q, want none", got)
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("aptTransient = %q, want it to contain %q", got, tc.want)
			}
		})
	}
}

// A check on an arm64 Ubuntu server failed with "File has unexpected size
// (1385400 != 1385620). Mirror sync in progress?": ports.ubuntu.com was being
// synced while apt read it, and the next run would have found it whole. The
// failure used to be reported at once, as the server's own.
func TestAptRefreshRetriesMirrorSync(t *testing.T) {
	noAptWaits(t)
	s := &scriptedApt{outs: []string{aptSyncOut, aptHashOut, aptOKOut}}
	var log bytes.Buffer
	if err := (aptManager{}).refresh(t.Context(), s.run, &log); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if s.calls != 3 {
		t.Fatalf("apt-get update ran %d times, want 3", s.calls)
	}
	if !strings.Contains(log.String(), "running apt-get update again") {
		t.Fatalf("the log does not say why apt-get update ran again:\n%s", log.String())
	}
}

// A mirror that never finishes syncing is reported after the last try, in
// words that say it is the mirror's and passes, not as apt's raw output.
func TestAptRefreshGivesUpOnEndlessSync(t *testing.T) {
	noAptWaits(t)
	s := &scriptedApt{outs: []string{aptSyncOut}}
	err := (aptManager{}).refresh(t.Context(), s.run, nil)
	if err == nil {
		t.Fatal("refresh succeeded on a mirror that never finished syncing")
	}
	if s.calls != len(aptRetryWaits)+1 {
		t.Fatalf("apt-get update ran %d times, want %d", s.calls, len(aptRetryWaits)+1)
	}
	if !strings.Contains(err.Error(), "still was after 4 tries") {
		t.Fatalf("refresh error = %q, want it to say the mirror was still syncing", err)
	}
}

// What is not transient is not run again: an unsigned repository is the
// server's sources to fix, and a third party's source that is down would make
// every check wait out every pause.
func TestAptUpdateDoesNotRetryLastingFailures(t *testing.T) {
	noAptWaits(t)
	for _, out := range []string{aptUnsignedOut, aptThirdDownOut, aptOKOut} {
		s := &scriptedApt{outs: []string{out, aptOKOut}}
		got, _, _ := aptUpdate(t.Context(), s.run, nil, "-q", "update")
		if s.calls != 1 {
			t.Errorf("apt-get update ran %d times for %.40q, want 1", s.calls, out)
		}
		if string(got) != out {
			t.Errorf("aptUpdate returned %.40q, want the run's own output", got)
		}
	}
}

// Only the last run's output is returned: an earlier run's mirror-sync error
// read beside a later clean run would fail a check that passed.
func TestAptUpdateReturnsLastRunOnly(t *testing.T) {
	noAptWaits(t)
	s := &scriptedApt{outs: []string{aptSyncOut, aptOKOut}}
	var log bytes.Buffer
	got, code, err := aptUpdate(t.Context(), s.run, &log, "-q", "update")
	if err != nil || code != 0 || string(got) != aptOKOut {
		t.Fatalf("aptUpdate = %q, %d, %v; want the clean run alone", got, code, err)
	}
	if !strings.Contains(log.String(), "Mirror sync in progress") {
		t.Fatal("the log lost the failed run's output")
	}
}

// A cancelled run stops waiting at once rather than sitting out the pause.
func TestAptUpdateStopsWhenCancelled(t *testing.T) {
	old := aptRetryWaits
	aptRetryWaits = []time.Duration{time.Hour}
	t.Cleanup(func() { aptRetryWaits = old })
	ctx, cancel := context.WithCancel(t.Context())
	s := &scriptedApt{outs: []string{aptSyncOut}}
	time.AfterFunc(10*time.Millisecond, cancel)
	start := time.Now()
	_, code, _ := aptUpdate(ctx, s.run, nil, "-q", "update")
	if time.Since(start) > 10*time.Second || s.calls != 1 || code != 100 {
		t.Fatalf("aptUpdate ran %d times in %s (exit %d); want one run, returned on cancel", s.calls,
			time.Since(start), code)
	}
}
