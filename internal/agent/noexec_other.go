//go:build !linux

package agent

// mountedNoexec is Linux only: release upgrades are.
var mountedNoexec = func(string) bool { return false }
