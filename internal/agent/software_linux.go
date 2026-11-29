//go:build linux

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/gsoultan/argus/internal/tunnel"
)

// hostSoftwareAsk runs `argus-agent software-query` as root outside the
// agent's sandbox, which cannot read every package manager's cache nor
// refresh the lists, in a unit of its own, the question on stdin.
func hostSoftwareAsk(executable string) func(context.Context, tunnel.GrantSoftware) tunnel.SoftwareResult {
	return func(ctx context.Context, q tunnel.GrantSoftware) tunnel.SoftwareResult {
		switch {
		case os.Geteuid() != 0:
			return tunnel.SoftwareResult{Error: "the agent is not running as root, so it cannot install software"}
		case !systemdRunning():
			return tunnel.SoftwareResult{Error: "this server does not run systemd, which installing software from the console needs"}
		case executable == "":
			return tunnel.SoftwareResult{Error: "the agent does not know where its own program is"}
		}
		in, err := json.Marshal(q)
		if err != nil {
			return tunnel.SoftwareResult{Error: err.Error()}
		}
		cmd := exec.CommandContext(ctx, "systemd-run", "--pipe", "--wait", "--quiet", "--collect",
			"--service-type=exec", "--description=Argus software question", executable, "software-query")
		var stdout, stderr bytes.Buffer
		cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(in), &stdout, &stderr
		if err := cmd.Run(); err != nil && stdout.Len() == 0 {
			msg := strings.TrimSpace(stderr.String())
			if msg == "" {
				msg = err.Error()
			}
			return tunnel.SoftwareResult{Error: fmt.Sprintf("the package manager could not be asked: %s", tail([]byte(msg), 400))}
		}
		var res tunnel.SoftwareResult
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			return tunnel.SoftwareResult{Error: "the package manager's answer could not be read"}
		}
		return res
	}
}

func init() { runningFrom = procRunningFrom("/proc") }

// procRunningFrom reads every process's program from proc: one whose
// program was deleted shows it as "<path> (deleted)".
func procRunningFrom(proc string) func(map[string]bool) []leftoverProc {
	return func(files map[string]bool) []leftoverProc {
		entries, err := os.ReadDir(proc)
		if err != nil {
			return nil
		}
		var out []leftoverProc
		for _, e := range entries {
			pid, err := strconv.Atoi(e.Name())
			if err != nil || pid <= 1 {
				continue
			}
			exe, err := os.Readlink(filepath.Join(proc, e.Name(), "exe"))
			if err != nil || !strings.HasSuffix(exe, " (deleted)") {
				continue
			}
			path := strings.TrimSuffix(exe, " (deleted)")
			if !files[path] {
				continue
			}
			if _, err := os.Stat(path); err == nil {
				continue // put back since, by a reinstall: not a leftover
			}
			out = append(out, leftoverProc{PID: pid, Path: path, Unit: processUnit(proc, pid)})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
		return out
	}
}
