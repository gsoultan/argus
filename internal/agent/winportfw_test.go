package agent

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// fakeWinFW is Windows Firewall in memory, answering winPortScript and the
// two commands winPortDo runs.
type fakeWinFW struct {
	enabled   bool
	defaultIn string // Block or Allow
	rules     []fakeWinRule
	ran       []string
	fail      string // a command that starts with it fails
}

type fakeWinRule struct {
	Name    string   `json:"name"`
	Group   string   `json:"group"`
	Dir     string   `json:"dir"`
	Action  string   `json:"action"`
	Profile string   `json:"profile"`
	Proto   string   `json:"proto"`
	Port    string   `json:"port"`
	Remote  []string `json:"remote"`
	Program string   `json:"program"`
	Service string   `json:"service"`
}

var (
	reDisplayName = regexp.MustCompile(`-DisplayName '([^']*)'`)
	reRemote      = regexp.MustCompile(`-RemoteAddress (\S+)`)
	reLocalPort   = regexp.MustCompile(`-LocalPort (\d+)`)
)

func (f *fakeWinFW) ps(_ context.Context, script string) ([]byte, error) {
	if script == winPortScript {
		en := "False"
		if f.enabled {
			en = "True"
		}
		doc := map[string]any{
			"profiles":   []map[string]string{{"name": "Domain", "enabled": en, "in": f.defaultIn, "out": "Allow"}, {"name": "Private", "enabled": en, "in": f.defaultIn, "out": "Allow"}, {"name": "Public", "enabled": en, "in": f.defaultIn, "out": "Allow"}},
			"categories": []string{"Private"},
			"rules":      f.rules,
			"off":        0,
		}
		b, _ := json.Marshal(doc)
		return b, nil
	}
	cmd := strings.TrimPrefix(script, "$ErrorActionPreference='Stop'; ")
	f.ran = append(f.ran, cmd)
	if f.fail != "" && strings.HasPrefix(cmd, f.fail) {
		return []byte("Access is denied."), errors.New("exit status 1")
	}
	name := reDisplayName.FindStringSubmatch(cmd)[1]
	switch {
	case strings.HasPrefix(cmd, "Remove-NetFirewallRule"):
		f.rules = slices.DeleteFunc(f.rules, func(r fakeWinRule) bool { return r.Name == name })
	case strings.HasPrefix(cmd, "New-NetFirewallRule"):
		r := fakeWinRule{Name: name, Group: "Argus", Dir: "Inbound", Action: "Allow", Profile: "Any", Proto: "TCP",
			Port: reLocalPort.FindStringSubmatch(cmd)[1], Remote: []string{"Any"}}
		if m := reRemote.FindStringSubmatch(cmd); m != nil {
			r.Remote = strings.Split(strings.ReplaceAll(m[1], "'", ""), ",")
		}
		f.rules = append(f.rules, r)
	}
	return nil, nil
}

func TestWinPortFirewall(t *testing.T) {
	sqlRule := fakeWinRule{Name: "SQL Server", Dir: "Inbound", Action: "Allow", Profile: "Any", Proto: "TCP", Port: "1433", Remote: []string{"Any"}}
	appRule := fakeWinRule{Name: "Some app", Dir: "Inbound", Action: "Allow", Profile: "Any", Proto: "Any", Port: "Any", Remote: []string{"Any"}, Program: `C:\app\app.exe`}
	rdp := fakeWinRule{Name: "Remote Desktop", Dir: "Inbound", Action: "Allow", Profile: "Any", Proto: "TCP", Port: "3389", Remote: []string{"Any"}}
	mine := fakeWinRule{Name: "argus 1433", Group: "Argus", Dir: "Inbound", Action: "Allow", Profile: "Any", Proto: "TCP", Port: "1433", Remote: []string{"10.0.0.5"}}

	t.Run("selected machines is one Allow rule naming them, never a Block rule", func(t *testing.T) {
		// Windows lets a Block rule win over every Allow rule: a ufw-style
		// "deny the rest" would shut the selected machines out too.
		f := &fakeWinFW{enabled: true, defaultIn: "Block", rules: []fakeWinRule{rdp, mine}}
		res := winPortFirewall(f.ps)(t.Context(), tunnel.FirewallRequest{Port: 1433, Reach: tunnel.ReachSelected, Sources: []string{"10.0.0.61", "10.0.1.0/24"}})
		if res.Error != "" {
			t.Fatal(res.Error)
		}
		want := []string{
			"Remove-NetFirewallRule -DisplayName 'argus 1433' -ErrorAction SilentlyContinue",
			"New-NetFirewallRule -DisplayName 'argus 1433' -Group 'Argus' -Direction Inbound -Action Allow -Protocol TCP -LocalPort 1433 -Profile Any -RemoteAddress '10.0.0.61','10.0.1.0/24' | Out-Null",
		}
		if !slices.Equal(f.ran, want) || !slices.Equal(res.Ran, want) {
			t.Fatalf("ran %q\nwant %q", f.ran, want)
		}
		if !res.Active || res.Firewall != "windows" || !slices.Equal(res.Sources, []string{"10.0.0.61", "10.0.1.0/24"}) || res.AllowAll || res.OpenToAll || len(res.Others) != 0 {
			t.Errorf("after: %+v", res)
		}
		for _, c := range f.ran {
			if strings.Contains(c, "-Action Block") {
				t.Errorf("a Block rule: %s", c)
			}
		}
	})

	t.Run("anywhere and then the loopback", func(t *testing.T) {
		f := &fakeWinFW{enabled: true, defaultIn: "Block", rules: []fakeWinRule{mine}}
		res := winPortFirewall(f.ps)(t.Context(), tunnel.FirewallRequest{Port: 1433, Reach: tunnel.ReachAny})
		if !res.AllowAll || len(res.Sources) != 0 || res.Error != "" {
			t.Fatalf("any: %+v", res)
		}
		f.ran = nil
		res = winPortFirewall(f.ps)(t.Context(), tunnel.FirewallRequest{Port: 1433, Reach: tunnel.ReachLocal})
		if len(f.ran) != 1 || !strings.HasPrefix(f.ran[0], "Remove-NetFirewallRule") || len(res.Mine) != 0 || res.AllowAll {
			t.Fatalf("local: ran %q, %+v", f.ran, res)
		}
	})

	t.Run("a check changes nothing and reports rules Argus did not add", func(t *testing.T) {
		f := &fakeWinFW{enabled: true, defaultIn: "Block", rules: []fakeWinRule{sqlRule, appRule, rdp, mine}}
		res := winPortFirewall(f.ps)(t.Context(), tunnel.FirewallRequest{Port: 1433, Check: true})
		if len(f.ran) != 0 {
			t.Fatalf("ran %q", f.ran)
		}
		// The program rule opens that program, not the port; RDP is another port.
		if len(res.Others) != 1 || !strings.HasPrefix(res.Others[0], "SQL Server") || !res.OpenToAll {
			t.Errorf("others: %q open %v", res.Others, res.OpenToAll)
		}
		if len(res.Mine) != 1 || !slices.Equal(res.Sources, []string{"10.0.0.5"}) {
			t.Errorf("mine: %q %q", res.Mine, res.Sources)
		}
	})

	t.Run("a profile that lets everything in is a rule that lets everyone in", func(t *testing.T) {
		f := &fakeWinFW{enabled: true, defaultIn: "Allow"}
		res := winPortFirewall(f.ps)(t.Context(), tunnel.FirewallRequest{Port: 5432, Check: true})
		if !res.OpenToAll || len(res.Others) != 1 || !strings.Contains(res.Others[0], "Private profile lets in everything") {
			t.Errorf("%+v", res)
		}
	})

	t.Run("a firewall that is off stays off", func(t *testing.T) {
		f := &fakeWinFW{enabled: false, defaultIn: "Block"}
		res := winPortFirewall(f.ps)(t.Context(), tunnel.FirewallRequest{Port: 1433, Reach: tunnel.ReachAny})
		if res.Active || len(f.ran) != 0 {
			t.Errorf("ran %q, %+v", f.ran, res)
		}
	})

	t.Run("a failed step says which, and what ran", func(t *testing.T) {
		f := &fakeWinFW{enabled: true, defaultIn: "Block", fail: "New-NetFirewallRule"}
		res := winPortFirewall(f.ps)(t.Context(), tunnel.FirewallRequest{Port: 1433, Reach: tunnel.ReachAny})
		if !strings.Contains(res.Error, "Access is denied") || len(res.Ran) != 1 {
			t.Errorf("%+v", res)
		}
	})

	t.Run("a request the agent would not run is refused before PowerShell", func(t *testing.T) {
		f := &fakeWinFW{enabled: true}
		res := winPortFirewall(f.ps)(t.Context(), tunnel.FirewallRequest{Port: 1433, Reach: tunnel.ReachSelected, Sources: []string{"10.0.0.1'; Remove-NetFirewallRule -All; '"}})
		if res.Error == "" || len(f.ran) != 0 {
			t.Errorf("%+v ran %q", res, f.ran)
		}
	})
}

// The Firewall tab shows a database page's rule as the database's.
func TestParseWinFirewallDatabaseRule(t *testing.T) {
	b, _ := json.Marshal(map[string]any{"profiles": []any{}, "rules": []fakeWinRule{
		{Name: "argus 1433", Group: "Argus", Dir: "Inbound", Action: "Allow", Proto: "TCP", Port: "1433"},
		{Name: "argus 1433", Group: "Other", Dir: "Inbound", Action: "Allow", Proto: "TCP", Port: "1433"},
	}})
	fw, err := parseWinFirewall(b)
	if err != nil {
		t.Fatal(err)
	}
	if !fw.Rules[0].Argus || fw.Rules[0].ArgusPort != 1433 || fw.Rules[1].Argus || fw.Rules[1].ArgusPort != 0 {
		t.Errorf("%+v", fw.Rules)
	}
}
