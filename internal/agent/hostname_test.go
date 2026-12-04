package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// fakeHostnameHost is a server under a temporary /etc.
type fakeHostnameHost struct {
	kernel   string
	ran      [][]string
	ctlFails bool
	setFails bool
}

func (f *fakeHostnameHost) host(t *testing.T, root string, ctl bool) hostnameHost {
	t.Helper()
	return hostnameHost{
		Root:   root,
		Kernel: func() (string, error) { return f.kernel, nil },
		SetKernel: func(name string) error {
			if f.setFails {
				return errors.New("operation not permitted")
			}
			f.kernel = name
			return nil
		},
		Run: func(_ context.Context, name string, args ...string) (string, error) {
			f.ran = append(f.ran, append([]string{name}, args...))
			if f.ctlFails {
				return "", errors.New("Failed to connect to bus")
			}
			f.kernel = args[len(args)-1]
			return "", nil
		},
		LookPath: func(string) bool { return ctl },
	}
}

func writeEtc(t *testing.T, root, name, content string) {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readEtc(t *testing.T, root, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const debianHosts = "127.0.0.1\tlocalhost\n127.0.1.1\tweb-01.corp.example web-01\n\n" +
	"# The following lines are desirable for IPv6 capable hosts\n::1     localhost ip6-localhost ip6-loopback\n"

func TestRewriteHosts(t *testing.T) {
	cases := []struct {
		name, content, old, new, want string
		changes                       int
	}{
		{
			name: "debian line, full and short", content: debianHosts,
			old: "web-01.corp.example", new: "web-02.corp.example",
			want: "127.0.0.1\tlocalhost\n127.0.1.1\tweb-02.corp.example web-02\n\n" +
				"# The following lines are desirable for IPv6 capable hosts\n::1     localhost ip6-localhost ip6-loopback\n",
			changes: 1,
		},
		{
			// The old short name is not renamed when the new one is short:
			// web-02 alone, the line lists it once.
			name: "short name only", content: "127.0.1.1 web-01 # mine\n10.0.0.5 web-01 db\n",
			old: "web-01", new: "web-02",
			want:    "127.0.1.1\tweb-02 # mine\n10.0.0.5\tweb-02 db\n",
			changes: 2,
		},
		{
			// RHEL keeps no line for the machine's own name; one is added so the
			// new name resolves without DNS.
			name: "no line names it", content: "127.0.0.1   localhost localhost.localdomain\n",
			old: "web-01", new: "web-02.corp.example",
			want:    "127.0.0.1   localhost localhost.localdomain\n127.0.1.1\tweb-02.corp.example web-02\n",
			changes: 1,
		},
		{
			name: "missing trailing newline", content: "127.0.0.1 localhost",
			old: "a", new: "b",
			want:    "127.0.0.1 localhost\n127.0.1.1\tb\n",
			changes: 1,
		},
		{
			// A name that only contains the old one is someone else's.
			name: "not a substring", content: "10.0.0.9 web-01-db web-01.other.example\n127.0.1.1 web-01\n",
			old: "web-01", new: "web-02",
			want:    "10.0.0.9 web-01-db web-01.other.example\n127.0.1.1\tweb-02\n",
			changes: 1,
		},
		{
			name: "localhost is never renamed", content: "127.0.0.1 localhost\n",
			old: "localhost", new: "web-02",
			want:    "127.0.0.1 localhost\n127.0.1.1\tweb-02\n",
			changes: 1,
		},
		{
			name: "new name already listed is not listed twice", content: "127.0.1.1 web-01 web-02\n",
			old: "web-01", new: "web-02",
			want:    "127.0.1.1\tweb-02\n",
			changes: 1,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, changes := rewriteHosts(c.content, c.old, c.new)
			if got != c.want {
				t.Errorf("got\n%q\nwant\n%q", got, c.want)
			}
			if len(changes) != c.changes {
				t.Errorf("changes: %+v", changes)
			}
		})
	}
}

func TestHostnamePlanChangesNothing(t *testing.T) {
	root := t.TempDir()
	writeEtc(t, root, "etc/hostname", "web-01\n")
	writeEtc(t, root, "etc/hosts", debianHosts)
	writeEtc(t, root, "etc/cloud/cloud.cfg", "preserve_hostname: false\n")
	f := &fakeHostnameHost{kernel: "web-01"}
	res := hostnameDo(context.Background(), f.host(t, root, true),
		tunnel.GrantHostname{Op: tunnel.HostnamePlan, Name: "web-02"})
	if !res.OK || res.Before != "web-01" || res.Tool != "hostnamectl" || res.CloudInit != cloudInitDropIn {
		t.Fatalf("%+v", res)
	}
	if len(res.Hosts) != 1 || !strings.Contains(res.Hosts[0].After, "web-02") {
		t.Fatalf("hosts: %+v", res.Hosts)
	}
	if len(f.ran) != 0 || f.kernel != "web-01" || readEtc(t, root, "etc/hosts") != debianHosts {
		t.Fatalf("a plan changed something: ran %v, kernel %s", f.ran, f.kernel)
	}
	if _, err := os.Stat(filepath.Join(root, cloudInitDropIn)); err == nil {
		t.Fatal("a plan wrote the cloud-init drop-in")
	}
}

func TestHostnameSetWithHostnamectl(t *testing.T) {
	root := t.TempDir()
	writeEtc(t, root, "etc/hostname", "web-01.corp.example\n")
	writeEtc(t, root, "etc/hosts", debianHosts)
	writeEtc(t, root, "etc/cloud/cloud.cfg", "preserve_hostname: false\n")
	f := &fakeHostnameHost{kernel: "web-01.corp.example"}
	res := hostnameDo(context.Background(), f.host(t, root, true), tunnel.GrantHostname{
		Op: tunnel.HostnameSet, Name: "pay-01.corp.example", Expect: "web-01.corp.example"})
	if !res.OK || res.After != "pay-01.corp.example" {
		t.Fatalf("%+v", res)
	}
	if len(f.ran) != 1 || strings.Join(f.ran[0], " ") != "hostnamectl set-hostname --static --transient pay-01.corp.example" {
		t.Fatalf("ran %v", f.ran)
	}
	if got := readEtc(t, root, "etc/hosts"); !strings.Contains(got, "127.0.1.1\tpay-01.corp.example pay-01\n") ||
		strings.Contains(got, "web-01") {
		t.Fatalf("/etc/hosts:\n%s", got)
	}
	drop := readEtc(t, root, cloudInitDropIn)
	for _, want := range []string{"preserve_hostname: true", "hostname: pay-01\n", "fqdn: pay-01.corp.example"} {
		if !strings.Contains(drop, want) {
			t.Errorf("cloud-init drop-in lacks %q:\n%s", want, drop)
		}
	}
}

// Without hostnamed (a container with no D-Bus), the name is written where
// hostnamed would have written it and set with sethostname(2).
func TestHostnameSetWithoutHostnamed(t *testing.T) {
	root := t.TempDir()
	writeEtc(t, root, "etc/hostname", "web-01\n")
	writeEtc(t, root, "etc/hosts", "127.0.0.1 localhost\n127.0.1.1 web-01\n")
	f := &fakeHostnameHost{kernel: "web-01", ctlFails: true}
	res := hostnameDo(context.Background(), f.host(t, root, true), tunnel.GrantHostname{
		Op: tunnel.HostnameSet, Name: "web-02", Expect: "web-01"})
	if !res.OK || res.Tool != "/etc/hostname" || f.kernel != "web-02" || res.CloudInit != "" {
		t.Fatalf("%+v kernel %s", res, f.kernel)
	}
	if got := readEtc(t, root, "etc/hostname"); got != "web-02\n" {
		t.Fatalf("/etc/hostname %q", got)
	}
}

// When the name cannot be set, /etc/hosts goes back to what it was: a server
// whose hosts file names a name it does not have is worse than one untouched.
func TestHostnameSetFailurePutsHostsBack(t *testing.T) {
	root := t.TempDir()
	writeEtc(t, root, "etc/hostname", "web-01\n")
	writeEtc(t, root, "etc/hosts", debianHosts)
	f := &fakeHostnameHost{kernel: "web-01", setFails: true}
	res := hostnameDo(context.Background(), f.host(t, root, false), tunnel.GrantHostname{
		Op: tunnel.HostnameSet, Name: "web-02", Expect: "web-01"})
	if res.OK || !strings.Contains(res.Error, "put back") {
		t.Fatalf("%+v", res)
	}
	if got := readEtc(t, root, "etc/hosts"); got != debianHosts {
		t.Fatalf("/etc/hosts not put back:\n%s", got)
	}
}

// Someone renamed the server between the plan and the press: nothing is
// changed, and the person is told what it is called now.
func TestHostnameSetRefusesWhenRenamedSince(t *testing.T) {
	root := t.TempDir()
	writeEtc(t, root, "etc/hostname", "db-07\n")
	writeEtc(t, root, "etc/hosts", "127.0.1.1 db-07\n")
	f := &fakeHostnameHost{kernel: "db-07"}
	res := hostnameDo(context.Background(), f.host(t, root, true), tunnel.GrantHostname{
		Op: tunnel.HostnameSet, Name: "web-02", Expect: "web-01"})
	if res.OK || !strings.Contains(res.Error, "called db-07 now") || len(f.ran) != 0 {
		t.Fatalf("%+v ran %v", res, f.ran)
	}
	if readEtc(t, root, "etc/hosts") != "127.0.1.1 db-07\n" {
		t.Fatal("/etc/hosts changed")
	}
}

func TestHostnameCloudInitDisabledIsLeftAlone(t *testing.T) {
	root := t.TempDir()
	writeEtc(t, root, "etc/hostname", "web-01\n")
	writeEtc(t, root, "etc/cloud/cloud.cfg", "{}\n")
	writeEtc(t, root, "etc/cloud/cloud-init.disabled", "")
	f := &fakeHostnameHost{kernel: "web-01"}
	res := hostnameDo(context.Background(), f.host(t, root, true),
		tunnel.GrantHostname{Op: tunnel.HostnamePlan, Name: "web-02"})
	if !res.OK || res.CloudInit != "" {
		t.Fatalf("%+v", res)
	}
}

func TestIdentityOverridesTheMachineName(t *testing.T) {
	t.Cleanup(func() { SetIdentity("") })
	machine, _ := os.Hostname()
	if Hostname() != machine {
		t.Fatalf("with no identity, Hostname is the machine's: %q", Hostname())
	}
	SetIdentity("enrolled-as")
	if Hostname() != "enrolled-as" || Identity() != "enrolled-as" {
		t.Fatalf("Hostname %q", Hostname())
	}
}
