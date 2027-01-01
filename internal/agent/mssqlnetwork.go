package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Which machines can connect to a SQL Server on Linux on this server (see
tunnel/mssqlnetwork.go). The agent reads which addresses sqlservr listens on
(sys.dm_tcp_listener_states) and network.ipaddress from mssql.conf as the
server's admin login, rewrites that one line for the next start, changes the
firewall, and restarts mssql-server when asked. Opening narrows the firewall
before SQL Server listens anew; closing stops it listening before the
firewall's rules go.

SQL Server on Windows keeps this in the registry, set with SQL Server
Configuration Manager; Argus reads it there but changes nothing.
*/

// mssqlConfPath is SQL Server on Linux's own settings file, which
// mssql-conf writes; a variable so a test can point it elsewhere.
var mssqlConfPath = "/var/opt/mssql/mssql.conf"

// MSSQLNetwork is which machines can connect to this SQL Server, and why.
// Its fields are named as MySQLNetwork's, which the console reads the same way.
type MSSQLNetwork struct {
	// Bind is the addresses sqlservr listens on now ("*" for every one);
	// Next what network.ipaddress gives it at its next start.
	Bind           string `json:"bind"`
	Next           string `json:"next"`
	PendingRestart bool   `json:"pendingRestart"`
	Port           int    `json:"port"`
	Version        string `json:"version"`
	// ListOK is always false: network.ipaddress takes one address.
	ListOK          bool `json:"listOK"`
	SSL             bool `json:"ssl"`
	ForceEncryption bool `json:"forceEncryption"`
	// WindowsOnly is a server that takes Windows (or Active Directory)
	// sign-ins only, so no SQL login can sign in from anywhere.
	WindowsOnly bool `json:"windowsOnly,omitempty"`
	// RemoteUsers are the enabled SQL logins, which may sign in from any
	// machine that reaches the port; NoPassRemote those with no password.
	RemoteUsers  []string `json:"remoteUsers,omitempty"`
	NoPassRemote []string `json:"noPassRemote,omitempty"`
	KeptIn       string   `json:"keptIn,omitempty"`
	Clients      int      `json:"clients"`
	Remote       int      `json:"remote"`
	// Unchangeable is empty where Argus can change this, or says why not.
	Unchangeable string `json:"unchangeable,omitempty"`
	// FirewallOnly says Argus changes only the firewall here, and why: the
	// addresses SQL Server listens on stay as they are (Windows).
	FirewallOnly string `json:"firewallOnly,omitempty"`

	Addresses []RedisAddress `json:"addresses"`
	Reach     string         `json:"reach"`
	Host      string         `json:"host"`

	Firewall          string   `json:"firewall"`
	FirewallActive    bool     `json:"firewallActive"`
	FirewallSources   []string `json:"firewallSources,omitempty"`
	FirewallAllowAll  bool     `json:"firewallAllowAll,omitempty"`
	FirewallOthers    []string `json:"firewallOthers,omitempty"`
	FirewallOpenToAll bool     `json:"firewallOpenToAll,omitempty"`
	FirewallError     string   `json:"firewallError,omitempty"`
	Service           string   `json:"service,omitempty"`

	pid int
}

// MSSQLNetworkResult answers network.set.
type MSSQLNetworkResult struct {
	Network      MSSQLNetwork `json:"network"`
	FirewallRan  []string     `json:"firewallRan,omitempty"`
	Restarted    bool         `json:"restarted,omitempty"`
	RestartError string       `json:"restartError,omitempty"`
}

// msBindKey is an address list as compared: every spelling of "every
// address" is one.
func msBindKey(b string) string {
	switch strings.TrimSpace(b) {
	case "", "*", "0.0.0.0", "::":
		return "*"
	}
	return bindKey(b)
}

// msConfIP is network.ipaddress in mssql.conf's text, or "".
func msConfIP(text string) string {
	section := ""
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok && section == "network" && strings.EqualFold(strings.TrimSpace(k), "ipaddress") {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// msConfFlag is a [network] setting that is 1 or true.
func msConfFlag(text, key string) bool {
	section := ""
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok && section == "network" && strings.EqualFold(strings.TrimSpace(k), key) {
			v = strings.ToLower(strings.TrimSpace(v))
			return v == "1" || v == "true"
		}
	}
	return false
}

// msSetConfIP is mssql.conf's text with network.ipaddress set to ip, or
// taken out when ip is "". Every other line stays as it was.
func msSetConfIP(text, ip string) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if text == "" {
		lines = nil
	}
	var out []string
	section, sawNetwork, done := "", false, false
	addHere := func() {
		if ip != "" && !done {
			out = append(out, "ipaddress = "+ip)
			done = true
		}
	}
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			if section == "network" {
				addHere()
			}
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			if section == "network" {
				sawNetwork = true
			}
			out = append(out, raw)
			continue
		}
		if k, _, ok := strings.Cut(line, "="); ok && section == "network" && strings.EqualFold(strings.TrimSpace(k), "ipaddress") {
			addHere()
			continue
		}
		out = append(out, raw)
	}
	if section == "network" {
		addHere()
	}
	if !sawNetwork && ip != "" {
		out = append(out, "[network]", "ipaddress = "+ip)
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n") + "\n"
}

// msWriteConf replaces mssql.conf, keeping its owner and mode: sqlservr
// runs as mssql and must still read it.
func msWriteConf(text string) error {
	mode := os.FileMode(0o644)
	fi, statErr := os.Stat(mssqlConfPath)
	if statErr == nil {
		mode = fi.Mode().Perm()
	}
	tmp := mssqlConfPath + ".argus-new"
	if err := os.WriteFile(tmp, []byte(text), mode); err != nil {
		return fmt.Errorf("could not write %s: %w", mssqlConfPath, err)
	}
	if statErr == nil {
		if err := chownLike(tmp, fi); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	return os.Rename(tmp, mssqlConfPath)
}

func msLocalClient(addr string) bool {
	switch addr {
	case "", "<local machine>", "<named pipe>", "127.0.0.1", "::1":
		return true
	}
	return false
}

// msState reads what SQL Server says about connections from other machines.
func (s *mssqlSession) msState(ctx context.Context, a *mssqlAdmin) (MSSQLNetwork, error) {
	n := MSSQLNetwork{Version: a.version, Host: s.g.Host, Port: s.db.Port, SSL: true}
	if n.Port == 0 {
		n.Port = 1433
	}
	var windowsOnly int
	if err := a.db.QueryRowContext(ctx, "SELECT CONVERT(int, SERVERPROPERTY('IsIntegratedSecurityOnly')), CONVERT(int, SERVERPROPERTY('ProcessID'))").
		Scan(&windowsOnly, &n.pid); err != nil {
		return n, err
	}
	n.WindowsOnly = windowsOnly == 1
	rows, err := a.db.QueryContext(ctx, "SELECT ip_address FROM sys.dm_tcp_listener_states WHERE type_desc = 'TSQL' AND state_desc = 'ONLINE' AND port = @p1", n.Port)
	if err != nil {
		return n, fmt.Errorf("could not read the addresses SQL Server listens on: %w", err)
	}
	var ips []string
	for rows.Next() {
		var ip string
		if rows.Scan(&ip) == nil {
			ips = append(ips, strings.TrimSpace(ip))
		}
	}
	rows.Close()
	n.Bind = strings.Join(ips, ",")
	for _, ip := range ips {
		if ip == "0.0.0.0" || ip == "::" {
			n.Bind = "*"
		}
	}
	if !n.WindowsOnly {
		rows, err := a.db.QueryContext(ctx, `SELECT name, CONVERT(int, PWDCOMPARE('', password_hash)) FROM sys.sql_logins
 WHERE is_disabled = 0 AND name NOT LIKE '##%' ORDER BY name`)
		if err != nil {
			return n, err
		}
		for rows.Next() {
			var name string
			var empty int
			if rows.Scan(&name, &empty) != nil {
				continue
			}
			n.RemoteUsers = append(n.RemoteUsers, name)
			if empty == 1 {
				n.NoPassRemote = append(n.NoPassRemote, name)
			}
		}
		rows.Close()
	}
	conns, err := a.db.QueryContext(ctx, "SELECT COALESCE(client_net_address, '') FROM sys.dm_exec_connections")
	if err == nil {
		for conns.Next() {
			var addr string
			if conns.Scan(&addr) == nil {
				n.Clients++
				if !msLocalClient(addr) {
					n.Remote++
				}
			}
		}
		conns.Close()
	}

	n.Next = "*"
	switch {
	case runtime.GOOS == "windows":
		// The addresses stay as they are; the firewall still chooses the machines.
		n.FirewallOnly = msWindowsAddresses
		n.Next = msBindKey(n.Bind)
		if n.Next != "*" {
			n.Next = n.Bind
		}
	default:
		n.KeptIn = mssqlConfPath
		b, err := os.ReadFile(mssqlConfPath)
		switch {
		case err == nil:
			if ip := msConfIP(string(b)); ip != "" {
				n.Next = ip
			}
			n.ForceEncryption = msConfFlag(string(b), "forceencryption")
		case errors.Is(err, os.ErrNotExist):
			if _, derr := os.Stat(filepath.Dir(mssqlConfPath)); derr != nil {
				n.Unchangeable = "Argus found no " + filepath.Dir(mssqlConfPath) + " here; SQL Server may run in a container, whose own settings decide this"
			}
		default:
			n.Unchangeable = "could not read " + mssqlConfPath + ": " + err.Error()
		}
	}
	n.PendingRestart = msBindKey(n.Next) != msBindKey(n.Bind)
	return n, nil
}

func (s *mssqlSession) msNetworkView(ctx context.Context, n MSSQLNetwork) MSSQLNetwork {
	n.Addresses = hostAddresses()
	n.Firewall = firewallFound()
	for i := range n.Addresses {
		n.Addresses[i].State, n.Addresses[i].Detail = probePG(ctx, n.Addresses[i].IP, n.Port)
	}
	fw := s.f.cfg.firewall()(ctx, tunnel.FirewallRequest{Port: n.Port, Check: true})
	if fw.Error != "" {
		n.FirewallError = fw.Error
	} else {
		n.Firewall, n.FirewallActive = fw.Firewall, fw.Active
		n.FirewallSources, n.FirewallAllowAll = fw.Sources, fw.AllowAll
		n.FirewallOthers, n.FirewallOpenToAll = fw.Others, fw.OpenToAll
	}
	n.Service = serviceOf(n.pid, "mssql")
	any, lan := listenReach(n.Bind)
	switch {
	case !any && !lan:
		n.Reach = tunnel.ReachLocal
	case n.FirewallActive && len(n.FirewallSources) > 0 && !n.FirewallAllowAll && !n.FirewallOpenToAll:
		n.Reach = tunnel.ReachSelected
	case any:
		n.Reach = tunnel.ReachAny
	default:
		n.Reach = tunnel.ReachNetwork
	}
	return n
}

// network answers network and network.set.
func (s *mssqlSession) network(ctx context.Context, req tunnel.PGRequest) error {
	op := req.Admin
	fail := func(msg string) error { return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: msg}) }
	if s.db.Level != tunnel.LevelDBA {
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Code: "42501",
			Error: "changing which machines can connect is DBA work; this session is at " + s.db.Level})
	}
	if !tunnel.LocalPGHost(s.db.Host) {
		return fail("this SQL Server is on another server; change who can connect there, on its own agent")
	}
	actx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	admin, err := mssqlAdminConn(actx, s.db.Host, s.db.Port, s.db.ConfigPath)
	if err != nil {
		return fail(err.Error())
	}
	defer admin.close()
	st, err := s.msState(actx, admin)
	if err != nil {
		return fail("could not read SQL Server's settings: " + err.Error())
	}
	n := s.msNetworkView(actx, st)
	if op.Kind == tunnel.AdminNetwork {
		b, _ := json.Marshal(n)
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b})
	}

	if err := tunnel.ValidatePGNetwork(op); err != nil {
		return fail(err.Error())
	}
	if op.Preview {
		b, _ := json.Marshal(PGAdminDone{SQL: msNetworkText(n, *op)})
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b})
	}
	if why := msNetworkRefusal(n, *op, s.g.Host, s.db.Host, req.Approval); why != "" {
		return fail(why)
	}
	text := msNetworkText(n, *op)
	// Recorded before anything runs. No record, no change.
	if err := s.rec.write(tunnel.PGRecord{Kind: "admin", Request: req.ID, SQL: text, Approval: req.Approval}); err != nil {
		return fmt.Errorf("the recording failed: %w", err)
	}
	start := time.Now()
	failed := func(msg string) error {
		if rerr := s.rec.write(tunnel.PGRecord{Kind: "error", Request: req.ID, Error: msg, MS: time.Since(start).Milliseconds()}); rerr != nil {
			return rerr
		}
		return fail(msg)
	}
	var out MSSQLNetworkResult
	fwDo := func() error {
		if !n.FirewallActive {
			return nil
		}
		fw := s.f.cfg.firewall()(actx, tunnel.FirewallRequest{Port: n.Port, Reach: op.Reach, Sources: op.Sources})
		out.FirewallRan = fw.Ran
		if fw.Error != "" {
			return errors.New("the firewall change failed: " + fw.Error)
		}
		return nil
	}
	confDo := func() error {
		b, err := os.ReadFile(mssqlConfPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := msWriteConf(msSetConfIP(string(b), tunnel.MSSQLIPFor(*op))); err != nil {
			return err
		}
		if !op.Restart {
			return nil
		}
		unit := n.Service
		if unit == "" {
			unit = "mssql-server.service"
		}
		if err := s.f.cfg.restart()(actx, unit); err != nil {
			out.RestartError = err.Error()
			return nil
		}
		out.Restarted = true
		return nil
	}
	steps := []func() error{fwDo, confDo}
	switch {
	case n.FirewallOnly != "":
		steps = []func() error{fwDo}
	case op.Reach == tunnel.ReachLocal:
		steps = []func() error{confDo, fwDo}
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return failed(err.Error())
		}
	}
	// A restart ended the admin's connection; the view is read again once
	// SQL Server answers, which takes longer than most servers.
	after := st
	for range 60 {
		a2, err := mssqlAdminConn(actx, s.db.Host, s.db.Port, s.db.ConfigPath)
		if err == nil {
			after, err = s.msState(actx, a2)
			a2.close()
			if err == nil {
				break
			}
		}
		time.Sleep(time.Second)
	}
	out.Network = s.msNetworkView(actx, after)
	if rerr := s.rec.write(tunnel.PGRecord{Kind: "done", Request: req.ID, Tag: "NETWORK", MS: time.Since(start).Milliseconds()}); rerr != nil {
		return rerr
	}
	b, _ := json.Marshal(out)
	return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b, Tag: "NETWORK", MS: time.Since(start).Milliseconds()})
}

// msWindowsAddresses is why Argus leaves SQL Server's addresses alone on Windows.
const msWindowsAddresses = "SQL Server on Windows keeps its addresses in the registry; change them with SQL Server Configuration Manager"

// msNetworkRefusal says why a network.set may not run here, or "".
func msNetworkRefusal(n MSSQLNetwork, op tunnel.PGAdminOp, server, dbHost, approval string) string {
	switch {
	case n.Unchangeable != "":
		return n.Unchangeable
	case n.FirewallOnly != "" && msBindKey(tunnel.MSSQLIPFor(op)) != msBindKey(n.Bind):
		return "SQL Server listens on " + n.Bind + ", and this needs it to listen on " + msListenWords(tunnel.MSSQLIPFor(op)) + "; " + n.FirewallOnly
	case tunnel.PGAlwaysApproval(&op) && approval == "":
		return "opening SQL Server to anywhere runs once someone else approves it"
	case op.Reach == tunnel.ReachAny && !strings.EqualFold(strings.TrimSpace(op.Confirm), server):
		return "type the server's name, " + server + ", to open SQL Server to anywhere"
	case op.Reach != tunnel.ReachLocal && len(n.NoPassRemote) > 0:
		return strings.Join(n.NoPassRemote, ", ") + " can sign in with no password; give " +
			oneOr(len(n.NoPassRemote), "it", "each") + " a password, or disable " + oneOr(len(n.NoPassRemote), "it", "them") + ", first"
	case op.Reach == tunnel.ReachNetwork:
		return "SQL Server listens on one address or on every one, so it cannot keep the loopback and add another; choose selected machines, which the firewall decides"
	case op.Reach == tunnel.ReachLocal && dbHost != "127.0.0.1":
		// Listening on 127.0.0.1 alone, a sign-in to "localhost" can try ::1
		// first and wait there; Argus would lose its own way in.
		return "Argus reaches this SQL Server at " + dbHost + ", which would not answer once it listens on 127.0.0.1 alone; register it as 127.0.0.1 first"
	case n.FirewallError != "" && op.Reach != tunnel.ReachLocal:
		return "the firewall could not be read: " + n.FirewallError
	case op.Reach == tunnel.ReachSelected && !n.FirewallActive:
		return "no firewall is on here, so SQL Server cannot be limited to selected machines; turn a firewall on first"
	case op.Reach == tunnel.ReachSelected && n.FirewallOpenToAll:
		return "a firewall rule Argus did not add already lets everyone reach port " + strconv.Itoa(n.Port) + "; remove it on the server first"
	}
	return ""
}

// msNetworkText is what an approval is given for: on Windows, where the
// addresses stay as they are, the firewall alone.
func msNetworkText(n MSSQLNetwork, op tunnel.PGAdminOp) string {
	if n.FirewallOnly != "" {
		return tunnel.FirewallText(op.Reach, op.Sources)
	}
	return tunnel.MSSQLNetworkText(op)
}

// msListenWords is network.ipaddress as a person reads it.
func msListenWords(ip string) string {
	if msBindKey(ip) == "*" {
		return "every address"
	}
	return ip
}
