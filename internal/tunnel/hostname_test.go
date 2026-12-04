package tunnel

import (
	"strings"
	"testing"
)

func TestValidHostname(t *testing.T) {
	good := []string{"web-02", "pay-01.corp.example", "a", "x1", strings.Repeat("a", 63), "db.10x"}
	for _, n := range good {
		if err := ValidHostname(n); err != nil {
			t.Errorf("%q refused: %v", n, err)
		}
	}
	bad := map[string]string{
		"":                             "type",
		"Web-02":                       "lower case",
		"web_02":                       "letters a to z",
		"-web":                         "hyphen",
		"web-":                         "hyphen",
		"web..corp":                    "empty parts",
		".web":                         "empty parts",
		"web.":                         "empty parts",
		strings.Repeat("a", 64) + ".b": "64 characters",
		strings.Repeat("a", 64):        "63 characters",
		"localhost":                    "localhost",
		"localhost.localdomain":        "localhost",
		"10.0.0.1":                     "number-only",
		"web 02":                       "letters a to z",
		"web;reboot":                   "letters a to z",
		"$(id)":                        "letters a to z",
		"web\n02":                      "letters a to z",
	}
	for n, why := range bad {
		err := ValidHostname(n)
		if err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%q: want refused with %q, got %v", n, why, err)
		}
	}
}

func TestGrantHostnameValidate(t *testing.T) {
	if err := (GrantHostname{Op: HostnameSet, Name: "web-02"}).Validate(); err == nil {
		t.Error("a set must say what the server is called now")
	}
	if err := (GrantHostname{Op: "reboot", Name: "web-02"}).Validate(); err == nil {
		t.Error("unknown op accepted")
	}
	if err := (GrantHostname{Op: HostnamePlan, Name: "web-02"}).Validate(); err != nil {
		t.Error(err)
	}
	if err := (GrantHostname{Op: HostnameSet, Name: "web-02", Expect: "web-01"}).Validate(); err != nil {
		t.Error(err)
	}
}
