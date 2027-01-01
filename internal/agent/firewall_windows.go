//go:build windows

package agent

// hostSystemd is false on Windows, which has no systemd.
func hostSystemd() bool { return false }

// hostFirewall asks Windows Firewall in the agent's own process, which runs
// as Local System and may change it.
func hostFirewall(string, string) firewaller { return winPortFirewall(runPowerShell) }
