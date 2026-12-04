//go:build linux

package agent

import "golang.org/x/sys/unix"

// setKernelHostname sets the running hostname, as hostname(1) does.
func setKernelHostname(name string) error { return unix.Sethostname([]byte(name)) }
