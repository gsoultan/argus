package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Windows Firewall for one database port (firewall.go's answer on Windows).

The agent runs as Local System, so it asks PowerShell itself. Argus's rules
for a port are named "argus <port>" and go in the rule group "Argus", where
the Firewall tab's reader (hostfw.go) tells them apart. Only those rules
are ever removed.

Windows is not ufw: a Block rule wins over every Allow rule, whatever the
order. So "selected machines" is one Allow rule naming them, and everyone
else is refused by the profile's default inbound action, which Windows sets
to Block. A profile that allows inbound traffic by default lets everyone in
whatever Argus adds, which is reported as a rule that already lets everyone
in. A rule scoped to a program or service with no port is left out: it
opens that program, not the port.
*/

// winPortScript prints the profiles, the network types in use, and every
// inbound rule that is on, with the program and service each is for.
const winPortScript = `$ErrorActionPreference='Stop'
$prof = @(Get-NetFirewallProfile | ForEach-Object { [pscustomobject]@{ name=$_.Name; enabled=$_.Enabled.ToString(); in=$_.DefaultInboundAction.ToString(); out=$_.DefaultOutboundAction.ToString() } })
$cat = @(Get-NetConnectionProfile -ErrorAction SilentlyContinue | ForEach-Object { $_.NetworkCategory.ToString() })
$ports = @{}; Get-NetFirewallPortFilter -All | ForEach-Object { $ports[$_.InstanceID] = $_ }
$addrs = @{}; Get-NetFirewallAddressFilter -All | ForEach-Object { $addrs[$_.InstanceID] = $_ }
$apps = @{}; Get-NetFirewallApplicationFilter -All | ForEach-Object { $apps[$_.InstanceID] = $_ }
$svcs = @{}; Get-NetFirewallServiceFilter -All | ForEach-Object { $svcs[$_.InstanceID] = $_ }
$rules = @(foreach ($r in @(Get-NetFirewallRule -Direction Inbound -Enabled True)) { $p = $ports[$r.InstanceID]; $a = $addrs[$r.InstanceID]
  [pscustomobject]@{ name=[string]$r.DisplayName; group=[string]$r.Group; dir='Inbound'; action=$r.Action.ToString(); profile=$r.Profile.ToString();
    proto=[string]$p.Protocol; port=(@($p.LocalPort) -join ','); remote=@($a.RemoteAddress | ForEach-Object { [string]$_ });
    program=[string]$apps[$r.InstanceID].Program; service=[string]$svcs[$r.InstanceID].Service } })
[pscustomobject]@{ profiles=$prof; categories=$cat; rules=$rules; off=0 } | ConvertTo-Json -Depth 4 -Compress`

// powershell runs one script; a variable's type so a test stands in for it.
type powershell func(ctx context.Context, script string) ([]byte, error)

// winPortFirewall answers firewall requests from Windows Firewall.
func winPortFirewall(ps powershell) firewaller {
	return func(ctx context.Context, req tunnel.FirewallRequest) tunnel.FirewallResult {
		if err := req.Validate(); err != nil {
			return tunnel.FirewallResult{Error: err.Error()}
		}
		cctx, cancel := context.WithTimeout(ctx, firewallTimeout)
		defer cancel()
		return winPortDo(cctx, ps, req)
	}
}

func winPortDo(ctx context.Context, ps powershell, req tunnel.FirewallRequest) tunnel.FirewallResult {
	res := winPortLook(ctx, ps, req.Port)
	if res.Error != "" || req.Check || !res.Active {
		return res
	}
	var ran []string
	do := func(script string) bool {
		ran = append(ran, script)
		out, err := ps(ctx, "$ErrorActionPreference='Stop'; "+script)
		if err != nil {
			res.Error = winPSError(script, out, err)
			return false
		}
		return true
	}
	ok := true
	if len(res.Mine) > 0 {
		ok = do(winPortRemove(req.Port))
	}
	if ok {
		if add := winPortAdd(req); add != "" {
			ok = do(add)
		}
	}
	if !ok {
		res.Ran = ran
		return res
	}
	res = winPortLook(ctx, ps, req.Port)
	res.Ran = ran
	return res
}

// winPortRemove is the PowerShell that removes Argus's rules for port.
func winPortRemove(port int) string {
	return "Remove-NetFirewallRule -DisplayName " + psQuote(tunnel.FirewallComment(port)) + " -ErrorAction SilentlyContinue"
}

// winPortAdd is the PowerShell that adds the rule a request asks for, or ""
// when it asks for none (local: only Argus's rules go).
func winPortAdd(req tunnel.FirewallRequest) string {
	c := "New-NetFirewallRule -DisplayName " + psQuote(tunnel.FirewallComment(req.Port)) + " -Group " + psQuote(tunnel.WinGroup) +
		" -Direction Inbound -Action Allow -Protocol TCP -LocalPort " + strconv.Itoa(req.Port) + " -Profile Any"
	switch req.Reach {
	case tunnel.ReachSelected, tunnel.ReachNetwork:
		if len(req.Sources) == 0 {
			return ""
		}
		q := make([]string, len(req.Sources))
		for i, s := range req.Sources {
			q[i] = psQuote(s)
		}
		return c + " -RemoteAddress " + strings.Join(q, ",") + " | Out-Null"
	case tunnel.ReachAny:
		return c + " | Out-Null"
	}
	return ""
}

// winPortLook reads Windows Firewall as it stands for port.
func winPortLook(ctx context.Context, ps powershell, port int) tunnel.FirewallResult {
	res := tunnel.FirewallResult{Firewall: tunnel.FirewallWindows}
	out, err := ps(ctx, winPortScript)
	if err != nil {
		res.Error = winPSError("reading Windows Firewall", out, err)
		return res
	}
	fw, extra, err := parseWinPort(out)
	if err != nil {
		res.Error = "Windows Firewall's answer could not be read"
		return res
	}
	res.Active = fw.Active
	mark := tunnel.FirewallComment(port)
	for i, r := range fw.Rules {
		x := extra[i]
		if x.Group == tunnel.WinGroup && r.Name == mark {
			res.Mine = append(res.Mine, r.Raw)
			if r.Action == "allow" {
				if len(r.Sources) == 0 {
					res.AllowAll = true
				}
				for _, s := range r.Sources {
					if !slices.Contains(res.Sources, s) {
						res.Sources = append(res.Sources, s)
					}
				}
			}
			continue
		}
		if !winRuleOpensPort(r, x, port) {
			continue
		}
		res.Others = append(res.Others, r.Raw)
		if r.Action == "allow" && len(r.Sources) == 0 {
			res.OpenToAll = true
		}
	}
	for _, p := range fw.Profiles {
		if p.Enabled && p.InUse && p.DefaultIn == "allow" {
			res.Others = append(res.Others, "the "+p.Name+" profile lets in everything no rule blocks")
			res.OpenToAll = true
		}
	}
	return res
}

// winRuleOpensPort says whether a rule that is on decides who reaches port:
// TCP (or any protocol), and either naming the port or every port of every
// program.
func winRuleOpensPort(r tunnel.FirewallRule, x winRuleExtra, port int) bool {
	if r.Direction != "in" || (r.Protocol != "tcp" && r.Protocol != "any") || r.Service != "" {
		return false
	}
	if r.Ports != "" {
		return tunnel.PortsCover(r.Ports, port)
	}
	return winAny(x.Program) && winAny(x.Service)
}

func winAny(s string) bool { return s == "" || strings.EqualFold(s, "Any") }

// winRuleExtra is what the Firewall tab's rule leaves out.
type winRuleExtra struct {
	Group, Program, Service string
}

// parseWinPort reads winPortScript's answer: the rules as the Firewall tab
// reads them, and, by the same index, each rule's group, program and service.
func parseWinPort(b []byte) (tunnel.HostFirewall, []winRuleExtra, error) {
	fw, err := parseWinFirewall(b)
	if err != nil {
		return fw, nil, err
	}
	var doc struct {
		Rules []winRuleExtra `json:"rules"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return fw, nil, err
	}
	if len(doc.Rules) != len(fw.Rules) {
		return fw, nil, errors.New("rules and their filters differ in number")
	}
	for i := range fw.Rules {
		fw.Rules[i].Raw = winPortRaw(fw.Rules[i], doc.Rules[i])
	}
	return fw, doc.Rules, nil
}

// winPortRaw is a rule in one line, as the database page lists it.
func winPortRaw(r tunnel.FirewallRule, x winRuleExtra) string {
	from := "anywhere"
	if len(r.Sources) > 0 {
		from = strings.Join(r.Sources, ", ")
	}
	ports := r.Ports
	if ports == "" {
		ports = "every port"
	}
	s := r.Name + " · " + r.Action + " " + r.Protocol + " " + ports + " from " + from
	if !winAny(x.Program) {
		s += " · " + x.Program
	}
	return s
}

// winPSError is a failed PowerShell step in one sentence.
func winPSError(what string, out []byte, err error) string {
	msg := strings.TrimSpace(tail(out, 300))
	if msg == "" {
		msg = err.Error()
	}
	return what + ": " + msg
}

func psQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
