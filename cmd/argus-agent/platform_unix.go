//go:build !windows

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

// shimSupported says whether this platform can record direct SSH logins.
const shimSupported = true

func isPrivileged() bool { return os.Geteuid() == 0 }

const privilegedName = "root"

// stopRequests delivers the request to shut down.
func stopRequests() <-chan struct{} {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	stop := make(chan struct{})
	go func() { <-sig; close(stop) }()
	return stop
}

// runAsService runs the daemon under the platform's service manager when
// it started us; on Unix systemd and launchd run the daemon directly.
func runAsService() (int, bool) { return 0, false }

func runService(args []string) int {
	fmt.Fprintln(os.Stderr, "argus-agent service: the service is managed with "+startHint)
	return 2
}

// systemState asks systemd what the whole system is doing, as
// `systemctl is-system-running` prints it ("running", "degraded",
// "stopping", ...); "" without systemd or an answer. A var for tests.
var systemState = func() string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemctl", "is-system-running")
	cmd.WaitDelay = time.Second
	out, _ := cmd.Output()
	return string(bytes.TrimSpace(out))
}

// systemStopping reports whether the server is shutting down (reboot,
// power-off, halt) rather than only the agent being stopped.
func systemStopping() bool { return systemState() == "stopping" }
