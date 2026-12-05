package tunnel

import "strings"

/*
Which machines can connect to a SQL Server on Linux: network.ipaddress in
/var/opt/mssql/mssql.conf (which address sqlservr listens on; read at start,
so a change takes a restart) and the server's firewall. Logins are not tied
to a machine in SQL Server, so who may sign in from where is the firewall's.

network.ipaddress takes one address. Unset, SQL Server listens on every
address, IPv4 and IPv6. A list ("127.0.0.1,10.0.0.5") stops it starting at
all (TDSSNIClient: "No such host is known"), so Argus never writes one: the
loopback alone, or every address with the firewall choosing the machines.
*/

// MSSQLIPFor is network.ipaddress for a change: the loopback, or "" for
// every address.
func MSSQLIPFor(op PGAdminOp) string {
	if op.Reach == ReachLocal {
		return "127.0.0.1"
	}
	return ""
}

// MSSQLNetworkText is a network.set on SQL Server as the lines an approval
// is given for.
func MSSQLNetworkText(op PGAdminOp) string {
	ip := "UNSET network.ipaddress (every address, from the next start)"
	if v := MSSQLIPFor(op); v != "" {
		ip = "SET network.ipaddress = " + v + " (from the next start)"
	}
	lines := []string{ip, FirewallText(op.Reach, op.Sources)}
	if op.Restart {
		lines = append(lines, "RESTART SQL SERVER")
	}
	return strings.Join(lines, "\n")
}
