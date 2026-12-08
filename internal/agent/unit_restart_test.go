package agent

import (
	"os"
	"strings"
	"testing"
)

// The agent's unit restarted it after a crash, but systemd's default start
// limit (5 starts in 10 seconds) stops doing that after a few fast failures,
// and RestartSec=2s gets there in under ten seconds. An agent that fell over
// a few times in a row at boot -- a full disk, a control plane that refused
// it straight after a release upgrade -- was then left stopped, and every
// login that is not break-glass was refused until someone reached the
// server's console. The limit is off, in [Unit] where systemd reads it.
func TestAgentUnitNeverGivesUpRestarting(t *testing.T) {
	b, err := os.ReadFile("../../packaging/systemd/argus-agent.service")
	if err != nil {
		t.Fatal(err)
	}
	section, found := "", false
	for _, line := range strings.Split(strings.ReplaceAll(string(b), "\r", ""), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			section = line
			continue
		}
		if line == "StartLimitIntervalSec=0" {
			if section != "[Unit]" {
				t.Fatalf("StartLimitIntervalSec=0 is in %s; systemd reads it only in [Unit]", section)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("argus-agent.service has no StartLimitIntervalSec=0: systemd gives up restarting it after five fast failures")
	}
	if !strings.Contains(string(b), "\nRestart=always") {
		t.Fatal("argus-agent.service must restart the agent whenever it stops")
	}
}
