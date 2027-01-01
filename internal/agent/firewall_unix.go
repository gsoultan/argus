//go:build !windows

package agent

// hostSystemd says the server runs systemd, which the firewall helper runs under.
func hostSystemd() bool { return systemdRunning() }

// hostFirewall asks ufw or firewalld through the root helper.
func hostFirewall(executable, stateDir string) firewaller {
	return helperFirewall(executable, stateDir)
}
