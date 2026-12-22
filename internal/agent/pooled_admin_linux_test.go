//go:build linux

package agent

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"

	"github.com/gsoultan/argus/internal/tunnel"
)

// A DBA whose session goes through a PgBouncer or argus-dbproxy on the
// database's own server used to be refused who can connect (pg_hba),
// point-in-time recovery and an extension's preload setup, with "this
// Postgres is on another server": the check asked how the session reached
// Postgres, not where Postgres is. The helpers behind all three sign in to
// Postgres directly as the postgres account, so a pool in front of it changes
// nothing for them. Only a Postgres on another server is out of reach.
func TestAdminThroughALocalPool(t *testing.T) {
	cases := []struct {
		name    string
		host    string
		pooled  bool
		reached bool
	}{
		{"socket directory, straight to Postgres", "/var/run/postgresql", false, true},
		{"socket directory, through a pool here", "/var/run/postgresql", true, true},
		{"loopback, through a pool here", "127.0.0.1", true, true},
		{"Postgres on another server, through PgBouncer here", "db-02.internal", true, false},
	}
	ops := []tunnel.PGAdminOp{
		{Kind: tunnel.AdminNetwork},
		{Kind: tunnel.AdminExtensionSetup, Name: "pg_stat_statements", Schema: "public", Preview: true},
		{Kind: tunnel.AdminPITRStatus},
	}
	prev := testPITR
	testPITR = func(context.Context, PITRRequest) PITRResult { return PITRResult{Error: "reached the helper"} }
	defer func() { testPITR = prev }()

	for _, c := range cases {
		for _, op := range ops {
			t.Run(c.name+"/"+op.Kind, func(t *testing.T) {
				a, b := net.Pipe()
				defer a.Close()
				defer b.Close()
				s := &pgSession{db: tunnel.GrantDB{Host: c.host, Port: 5432, Name: "app"}, pooled: c.pooled, stream: pipeStream{a},
					admin: func(context.Context, PGAdminRequest) PGAdminResult {
						return PGAdminResult{Error: "reached the helper"}
					}}
				done := make(chan tunnel.PGAnswer, 1)
				go func() {
					fr := tunnel.NewFrameReader(b)
					_, p, err := fr.Next()
					var ans tunnel.PGAnswer
					if err == nil {
						_ = json.Unmarshal(p, &ans)
					}
					done <- ans
				}()
				o := op
				req := tunnel.PGRequest{ID: 1, Admin: &o}
				var err error
				switch op.Kind {
				case tunnel.AdminNetwork:
					err = s.network(context.Background(), req)
				case tunnel.AdminExtensionSetup:
					err = s.extensionSetup(context.Background(), req)
				default:
					err = s.pitr(context.Background(), req)
				}
				if err != nil {
					t.Fatal(err)
				}
				ans := <-done
				text := ans.Error + string(ans.Admin)
				if got := strings.Contains(text, "reached the helper"); got != c.reached {
					t.Fatalf("reached the helper = %v, want %v: %s", got, c.reached, text)
				}
			})
		}
	}
}
