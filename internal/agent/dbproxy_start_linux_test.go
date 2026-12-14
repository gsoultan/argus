//go:build linux

package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A proxy's unit runs as a DynamicUser, and the package installs
// /etc/argus 0750 root:argus: the proxy could not open its own config in
// /etc/argus/dbproxy, exited, and Replace PgBouncer failed with "dial unix
// /run/argus-dbproxy-16432/stats.sock: no such file or directory". Making
// the directory lets every account pass through /etc/argus, and nothing more.
func TestDBProxyDirLetsTheProxyThroughEtcArgus(t *testing.T) {
	argus := filepath.Join(t.TempDir(), "etc", "argus")
	if err := os.MkdirAll(argus, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(argus, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := applyDBProxyFileOp(dbproxyFileOp{Op: "mkdir", Path: filepath.Join(argus, "dbproxy")}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(argus)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o751 {
		t.Errorf("/etc/argus is %o after making the proxies' directory, want 0751: pass through, not list", got)
	}
}

// The agent is root without CAP_DAC_OVERRIDE, so it was refused a 0600
// socket that the proxy's DynamicUser owns. The 0700 runtime directory
// around it is what keeps others out.
func TestStatsSocketIsOpenInsideItsPrivateDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.sock")
	ln, err := listenStats(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o666 {
		t.Errorf("stats socket is %o, want 0666", got)
	}
}

// "did not start" used to send the user to the server for the reason. It
// now carries what the proxy itself wrote to its journal.
func TestAwaitHubSaysWhatTheProxySaid(t *testing.T) {
	var asked string
	h := dbproxyHost{Runtime: t.TempDir(), Journal: func(_ context.Context, unit string, since time.Time) string {
		asked = unit
		if time.Since(since) < 0 {
			t.Errorf("since %v is in the future", since)
		}
		return "open /etc/argus/dbproxy/16432.json: permission denied"
	}}
	err := h.awaitHub(t.Context(), 16432)
	if err == nil || !strings.Contains(err.Error(), "16432.json: permission denied") {
		t.Fatalf("error = %v, want the proxy's own reason", err)
	}
	if asked != "argus-dbproxy-16432.service" {
		t.Errorf("read the journal of %q", asked)
	}

	h.Journal = func(context.Context, string, time.Time) string { return "" }
	if err := h.awaitHub(t.Context(), 16432); err == nil || !strings.Contains(err.Error(), "journalctl -u argus-dbproxy-16432.service") {
		t.Errorf("with an empty journal, error = %v, want where to look", err)
	}
}

func TestJournalReason(t *testing.T) {
	const unit = "argus-dbproxy-16432.service"
	for _, tc := range []struct{ name, journal, want string }{
		{"the program's words, once each, systemd's dropped",
			"Started argus-dbproxy: database proxy on port 16432.\n" +
				"argus-dbproxy: open /etc/argus/dbproxy/16432.json: permission denied\n" +
				unit + ": Main process exited, code=exited, status=1/FAILURE\n" +
				unit + ": Failed with result 'exit-code'.\n" +
				"Scheduled restart job, restart counter is at 3.\n" +
				"argus-dbproxy: open /etc/argus/dbproxy/16432.json: permission denied\n",
			"argus-dbproxy: open /etc/argus/dbproxy/16432.json: permission denied"},
		{"only systemd spoke",
			unit + ": Failed to set up credentials: No such file or directory\n" +
				unit + ": Failed with result 'exit-code'.\n",
			unit + ": Failed to set up credentials: No such file or directory; " + unit + ": Failed with result 'exit-code'."},
		{"empty", "\n", ""},
		{"the last three",
			"one\ntwo\nthree\nfour\n", "two; three; four"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := journalReason(unit, tc.journal); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}
