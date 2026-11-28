package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func vendorsOnHost(t *testing.T, h *releaseHost) {
	t.Helper()
	d := filepath.Join(h.sources, "sources.list.d")
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"mysql.list": "deb [signed-by=/usr/share/keyrings/mysql.gpg] http://repo.mysql.com/apt/ubuntu/ noble mysql-8.4-lts\n",
		"mariadb.sources": "Types: deb\nURIs: https://dlm.mariadb.com/repo/mariadb-server/11.4/repo/ubuntu\n" +
			"Suites: noble\nComponents: main\n",
		"mongodb-org-8.0.list": "deb [ arch=amd64,arm64 ] https://repo.mongodb.org/apt/ubuntu noble/mongodb-org/8.0 multiverse\n",
		"redis.list":           "# deb https://packages.redis.io/deb noble main\n",
		"other.list":           "deb https://download.docker.com/linux/ubuntu noble stable\n",
	} {
		if err := os.WriteFile(filepath.Join(d, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// MySQL's and MariaDB's sources name the release alone, so the upgrader can
// move them; MongoDB's cannot be moved, a turned-off one is not looked at,
// and a source that is not a database vendor's is left to the upgrader.
func TestUbuntuOverrideForVendors(t *testing.T) {
	h := newReleaseHost(t, nobleNamed)
	vendorsOnHost(t, h)
	got := ubuntuOverrideFor("noble")
	want := "[ThirdPartyMirrors]\nargus-db-1=https://dlm.mariadb.com/repo/mariadb-server/11.4/repo/ubuntu\n" +
		"argus-db-2=http://repo.mysql.com/apt/ubuntu\n"
	if !strings.Contains(got, want) || strings.Contains(got, "[Sources]") {
		t.Fatalf("override:\n%s", got)
	}
	for _, not := range []string{"mongodb", "redis", "docker"} {
		if strings.Contains(got, not) {
			t.Errorf("%s kept:\n%s", not, got)
		}
	}
	// With apt.postgresql.org too, both are there.
	pgdgOnHost(t, h, pgdgNoble)
	got = ubuntuOverrideFor("noble")
	if !strings.Contains(got, "[Sources]\nPockets=security,updates,proposed,backports,pgdg\n") ||
		!strings.Contains(got, "argus-pgdg-1=http://apt.postgresql.org/pub/repos/apt\nargus-db-1=") {
		t.Errorf("with PGDG:\n%s", got)
	}
}

func TestVendorRelease(t *testing.T) {
	h := newReleaseHost(t, nobleNamed)
	vendorsOnHost(t, h)
	pgdgServer(t, map[string][]byte{
		"http://repo.mysql.com/apt/ubuntu/dists/resolute/Release":                    {},
		"https://repo.mongodb.org/apt/ubuntu/dists/resolute/mongodb-org/8.0/Release": {},
	}, nil)
	notes := strings.Join(vendorRelease(context.Background(), "noble", "resolute", "Ubuntu 26.04"), "\n")
	for _, want := range []string{
		"MySQL's apt source (http://repo.mysql.com/apt/ubuntu, in /etc/apt/sources.list.d/mysql.list) stays on and moves to resolute",
		"MariaDB does not publish resolute for Ubuntu 26.04 yet",
		"The upgrade turns MongoDB's apt source off (/etc/apt/sources.list.d/mongodb-org-8.0.list, suite " +
			"noble/mongodb-org/8.0), because it cannot move that kind of suite. MongoDB publishes resolute/mongodb-org/8.0",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("missing %q in\n%s", want, notes)
		}
	}
	if strings.Contains(notes, "Redis") || strings.Contains(notes, "docker") {
		t.Errorf("said too much:\n%s", notes)
	}

	// Unreachable: said as unknown, never as a blocker.
	pgdgServer(t, nil, errors.New("no route"))
	notes = strings.Join(vendorRelease(context.Background(), "noble", "resolute", "Ubuntu 26.04"), "\n")
	if !strings.Contains(notes, "Argus could not ask MySQL whether it publishes resolute") {
		t.Errorf("unreachable:\n%s", notes)
	}
}

func TestDBVendor(t *testing.T) {
	for uri, want := range map[string]string{
		"http://repo.mysql.com/apt/ubuntu":                      "MySQL",
		"https://mirror.rackspace.com/mariadb/repo/11.4/ubuntu": "MariaDB",
		"https://packagecloud.io/timescale/timescaledb/ubuntu/": "TimescaleDB",
		"http://repo.percona.com/ppg-17/apt":                    "Percona",
		"https://packages.redis.io/deb":                         "Redis",
		"https://download.docker.com/linux/ubuntu":              "",
		"http://apt.postgresql.org/pub/repos/apt":               "",
	} {
		if got := dbVendor(uri); got != want {
			t.Errorf("%s: %q, want %q", uri, got, want)
		}
	}
}
