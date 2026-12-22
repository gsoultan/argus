package tunnel

import (
	"strings"
	"testing"
)

func TestParseHBARule(t *testing.T) {
	for _, c := range []struct {
		line string
		want HBARule
	}{
		{"local   all   postgres   peer", HBARule{Type: "local", Database: "all", User: "postgres", Method: "peer", Options: []string{}}},
		{"host all all 10.0.0.0/8 scram-sha-256 # office", HBARule{Type: "host", Database: "all", User: "all", Address: "10.0.0.0/8", Method: "scram-sha-256", Options: []string{}}},
		{"hostssl app,reports +readers 192.168.1.0 255.255.255.0 cert clientcert=verify-full",
			HBARule{Type: "hostssl", Database: "app,reports", User: "+readers", Address: "192.168.1.0", Mask: "255.255.255.0", Method: "cert", Options: []string{"clientcert=verify-full"}}},
		{`host "my db" "all" .example.com md5`, HBARule{Type: "host", Database: `"my db"`, User: `"all"`, Address: ".example.com", Method: "md5", Options: []string{}}},
		{"include_dir conf.d", HBARule{Type: "include_dir", Target: "conf.d"}},
	} {
		r, ok, err := ParseHBARule(c.line)
		if err != nil || !ok {
			t.Fatalf("%q: %v %v", c.line, ok, err)
		}
		if r.Type != c.want.Type || r.Database != c.want.Database || r.User != c.want.User || r.Address != c.want.Address ||
			r.Mask != c.want.Mask || r.Method != c.want.Method || r.Target != c.want.Target || strings.Join(r.Options, " ") != strings.Join(c.want.Options, " ") {
			t.Errorf("%q read as %+v", c.line, r)
		}
	}
	for _, blank := range []string{"", "   ", "# a comment"} {
		if _, ok, err := ParseHBARule(blank); ok || err != nil {
			t.Errorf("%q: %v %v", blank, ok, err)
		}
	}
	for _, bad := range []string{
		"hots all all 10.0.0.0/8 md5",                // no such type
		"host all all 10.0.0.0/8",                    // no method
		"host all all 10.0.0.1/8 md5",                // bits past the mask
		"host all all 10.0.0.1 md5",                  // an address with no mask
		"host all all 10.0.0.1 255.0.255.0 md5",      // not a netmask
		"host all all 10.0.0.0/8 passwd",             // no such method
		"host all all 10.0.0.0/8 peer",               // peer is local only
		"local all all md5 bogus",                    // not an option
		`host "all all 10.0.0.0/8 md5`,               // quote not closed
		"host all ,x 10.0.0.0/8 md5",                 // an empty name
		"local all all peer\nhost all all all trust", // two lines
	} {
		if _, _, err := ParseHBARule(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestHBARuleText(t *testing.T) {
	r, _, _ := ParseHBARule("host all all 10.0.0.0/8 scram-sha-256")
	if got := r.Text(); got != "host    all             all             10.0.0.0/8              scram-sha-256" {
		t.Fatalf("%q", got)
	}
	again, ok, err := ParseHBARule(r.Text())
	if !ok || err != nil || again.Address != "10.0.0.0/8" {
		t.Fatalf("%+v %v", again, err)
	}
	l, _, _ := ParseHBARule("local all postgres peer map=x")
	if got := l.Text(); got != "local   all             postgres                                peer map=x" {
		t.Fatalf("%q", got)
	}
}

func TestValidatePGHBA(t *testing.T) {
	base := strings.Repeat("a", 64)
	ok := &PGAdminOp{Kind: AdminHBASet, HBA: &PGHBAChange{Base: base, Rules: []PGHBAItem{
		{From: 3, Text: "  local all postgres peer  "}, {Text: "host all all 10.0.0.0/8 scram-sha-256"}}}}
	if err := ValidatePGHBA(ok); err != nil {
		t.Fatal(err)
	}
	if ok.HBA.Rules[0].Text != "local all postgres peer" {
		t.Fatalf("not trimmed: %q", ok.HBA.Rules[0].Text)
	}
	for name, c := range map[string]*PGHBAChange{
		"no base":       {Rules: []PGHBAItem{{Text: "local all all peer"}}},
		"argus's line":  {Base: base, Rules: []PGHBAItem{{Text: "host all all 10.0.0.0/8 md5 # argus"}}},
		"bad rule":      {Base: base, Rules: []PGHBAItem{{Text: "host all all 10.0.0.0/8"}}},
		"empty":         {Base: base, Rules: []PGHBAItem{{Text: "# just a comment"}}},
		"same line two": {Base: base, Rules: []PGHBAItem{{From: 4, Text: "local all all peer"}, {From: 4, Text: "local all all peer"}}},
		"too long":      {Base: base, Rules: []PGHBAItem{{Text: "local all all peer map=" + strings.Repeat("x", MaxHBARuleText)}}},
	} {
		if ValidatePGHBA(&PGAdminOp{Kind: AdminHBASet, HBA: c}) == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if ValidatePGHBA(&PGAdminOp{Kind: AdminHBASet}) == nil {
		t.Error("no change was accepted")
	}
}

func TestPGHBATextAndApproval(t *testing.T) {
	base := strings.Repeat("b", 64)
	op := PGAdminOp{Kind: AdminHBASet, HBA: &PGHBAChange{Base: base, Rules: []PGHBAItem{
		{From: 2, Text: "local   all   postgres   peer   # keep"},
		{Text: "host all all 127.0.0.1/32 trust"},
		{Text: "host all all 10.0.0.0/8 scram-sha-256"},
	}}}
	text := PGHBAText(op)
	want := "PG_HBA FROM sha256:" + base + "\nPG_HBA 1 local all postgres peer\nPG_HBA 2 host all all 127.0.0.1/32 trust\n" +
		"PG_HBA 3 host all all 10.0.0.0/8 scram-sha-256\nRELOAD POSTGRES"
	if text != want {
		t.Fatalf("text:\n%s", text)
	}
	// trust from this server alone is not a second person's business.
	if PGHBAAlwaysApproval(&op) || PGHBATextTrustsOffServer(text) {
		t.Fatal("trust on the loopback waits for approval")
	}
	op.HBA.Rules = append(op.HBA.Rules, PGHBAItem{Text: "host all all 0.0.0.0/0 trust"})
	if !PGHBAAlwaysApproval(&op) || !PGHBATextTrustsOffServer(PGHBAText(op)) || !IsPGHBAText(PGHBAText(op)) {
		t.Fatal("trust from anywhere does not wait for approval")
	}
	for _, r := range []string{"host all all samehost trust", "host all all ::1/128 trust", "local all all trust"} {
		if len(HBATrustOffServer([]PGHBAItem{{Text: r}})) != 0 {
			t.Errorf("%q counted as off the server", r)
		}
	}
	for _, r := range []string{"host all all samenet trust", "host all all db.example.com trust", "hostssl all all all trust"} {
		if len(HBATrustOffServer([]PGHBAItem{{Text: r}})) != 1 {
			t.Errorf("%q not counted as off the server", r)
		}
	}
	op.Preview = true
	if PGHBAAlwaysApproval(&op) {
		t.Fatal("a preview waits")
	}
	if PGHBATextTrustsOffServer("ALTER SYSTEM SET work_mem = '4MB'") {
		t.Fatal("another text read as pg_hba")
	}
}
