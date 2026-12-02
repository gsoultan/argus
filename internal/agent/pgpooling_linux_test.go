//go:build linux

package agent

import (
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// A session through a PgBouncer on the database's own server used to be
// refused with "this session does not reach Postgres there directly", so
// Pooling was unavailable to anyone who had added the database by its
// PgBouncer port. A pool never uses the session's connection: it signs in to
// Postgres over 127.0.0.1 itself. Only a Postgres on another server is out of
// reach.
func TestPoolingElsewhere(t *testing.T) {
	cases := []struct {
		name   string
		host   string
		pooled bool
		refuse bool
	}{
		{"loopback, straight to Postgres", "127.0.0.1", false, false},
		{"loopback, through PgBouncer here", "127.0.0.1", true, false},
		{"localhost, through PgBouncer here", "localhost", true, false},
		{"socket directory, through PgBouncer here", "/var/run/postgresql", true, false},
		{"Postgres on another server, through PgBouncer here", "db-02.internal", true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := &pgSession{db: tunnel.GrantDB{Host: c.host, Port: 5432, Name: "app"}, pooled: c.pooled}
			r := s.poolingElsewhere()
			if (r.why != "") != c.refuse {
				t.Fatalf("poolingElsewhere() = %q, want refused=%v", r.why, c.refuse)
			}
			if c.refuse && !strings.Contains(r.why, c.host) {
				t.Fatalf("the reason %q does not say where Postgres is", r.why)
			}
			// The console names the fix from the code, not the words.
			if want := map[bool]string{true: tunnel.PoolingElsewhere, false: ""}[c.refuse]; r.reason != want {
				t.Fatalf("reason = %q, want %q", r.reason, want)
			}
		})
	}
}
