package control

import (
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

func TestDependentsOf(t *testing.T) {
	apps := []ServerApp{
		{Kind: "postgres", Name: "PostgreSQL", Package: "postgresql-16", Listen: []ServerAppListen{{Port: 5432}}},
		{Kind: "postgres", Name: "PostgreSQL", Package: "postgresql-17", Listen: []ServerAppListen{{Port: 5433}}},
		{Kind: "pgbouncer", Name: "PgBouncer", Package: "pgbouncer", Listen: []ServerAppListen{{Port: 6432}}},
		// A container's Postgres is not what a package removal takes.
		{Kind: "postgres", Name: "PostgreSQL", Package: "postgresql-16", Container: "pg", Listen: []ServerAppListen{{Port: 15432}}},
	}
	dbs := []Database{
		{ID: "a", Name: "app", Engine: "postgres", Port: 5432},
		{ID: "b", Name: "other", Engine: "postgres", Port: 5433},
		{ID: "c", Name: "pooled", Engine: "postgres", Port: 5433, PoolerPort: 6432},
		{ID: "d", Name: "cache", Engine: "redis", Port: 6379},
		{ID: "e", Name: "boxed", Engine: "postgres", Port: 15432},
	}
	cases := []struct {
		removed []string
		want    []string
	}{
		// Removing 16 leaves 17's entries alone: matched on the port it listens on.
		{[]string{"postgresql-16", "postgresql"}, []string{"a"}},
		{[]string{"pgbouncer"}, []string{"c"}},
		{[]string{"memcached"}, nil},
	}
	for _, c := range cases {
		removed := map[string]bool{}
		for _, n := range c.removed {
			removed[n] = true
		}
		got := dependentsOf(removed, apps, dbs)
		if len(got) != len(c.want) {
			t.Errorf("%v: %+v, want %v", c.removed, got, c.want)
			continue
		}
		for i, d := range got {
			if d.ID != c.want[i] || d.Why == "" {
				t.Errorf("%v: %+v, want %v", c.removed, got, c.want)
			}
		}
	}
	// Not listening when last seen: every entry of its engine may use it.
	idle := []ServerApp{{Kind: "redis", Name: "Redis", Package: "redis-server"}}
	if got := dependentsOf(map[string]bool{"redis-server": true}, idle, dbs); len(got) != 1 || got[0].ID != "d" {
		t.Errorf("idle redis: %+v", got)
	}
}

func TestRemovedNames(t *testing.T) {
	got := removedNames([]tunnel.SoftwareChange{{Kind: "remove", Name: "postgresql-16:amd64"}, {Kind: "upgrade", Name: "x"}})
	if !got["postgresql-16"] || got["x"] {
		t.Errorf("removed = %v", got)
	}
}

// A run must not be able to take out entries that do not depend on what it
// removes: the picked list is checked against the dependents read again.
func TestRetirePicked(t *testing.T) {
	deps := []RemovalDependent{{ID: "a", Name: "app"}}
	if got, err := retirePicked([]string{"a", "a"}, deps); err != nil || len(got) != 1 || got[0].Name != "app" {
		t.Errorf("got %+v, %v", got, err)
	}
	if _, err := retirePicked([]string{"z"}, deps); err == nil {
		t.Error("an unrelated entry was accepted")
	}
}

func TestRemovalNeedsApproval(t *testing.T) {
	cases := []struct {
		rule, del bool
		tags      []string
		want      bool
	}{
		{false, false, []string{"production"}, false},
		{false, true, []string{"production"}, true},
		{false, true, []string{"env:prod"}, true},
		{false, true, []string{"staging"}, false},
		{true, false, nil, true},
	}
	for _, c := range cases {
		if got := removalNeedsApproval(c.rule, c.del, c.tags); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}
