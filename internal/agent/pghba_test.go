package agent

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus"
)

const sampleHBA = `# PostgreSQL Client Authentication Configuration File
# (the sample's long header)

# DO NOT DISABLE!
# Database administrative login by Unix domain socket
local   all             postgres                                peer

# TYPE  DATABASE        USER            ADDRESS                 METHOD

# "local" is for Unix domain socket connections only
local   all             all                                     peer
# IPv4 local connections:
host    all             all             127.0.0.1/32            scram-sha-256
host    app             all             10.0.0.0/8 \
        scram-sha-256

# Which machines can connect, set in Argus, which changes only the lines that end with # argus
host all all 10.0.0.61/32 scram-sha-256 # argus
`

func TestHBAFileReadsEntriesWithTheirComments(t *testing.T) {
	f := parseHBAFile(sampleHBA)
	if len(f.entries) != 4 {
		t.Fatalf("entries %+v", f.entries)
	}
	if e := f.entries[0]; e.start+1 != 6 || e.comment(f.lines) != "DO NOT DISABLE!\nDatabase administrative login by Unix domain socket" {
		t.Fatalf("first %+v %q", e, e.comment(f.lines))
	}
	// "# TYPE ..." has a blank line under it: it is nobody's.
	if c := f.entries[1].comment(f.lines); c != `"local" is for Unix domain socket connections only` {
		t.Fatalf("second's comment %q", c)
	}
	if e := f.entries[3]; e.start+1 != 14 || e.end+1 != 15 || e.rule.Method != "scram-sha-256" || e.rule.Address != "10.0.0.0/8" {
		t.Fatalf("a continued line %+v", e)
	}
	// Argus's line is no entry.
	for _, e := range f.entries {
		if strings.Contains(e.text, "10.0.0.61") {
			t.Fatal("Argus's line was read as an entry")
		}
	}
}

func TestHBARebuild(t *testing.T) {
	f := parseHBAFile(sampleHBA)
	same := f.rebuild([]tunnel.PGHBAItem{{From: 6, Text: "local all postgres peer"}, {From: 11, Text: "local all all peer"},
		{From: 13, Text: "host all all 127.0.0.1/32 scram-sha-256"}, {From: 14, Text: "host app all 10.0.0.0/8 scram-sha-256"}})
	if same != sampleHBA {
		t.Fatalf("an unchanged list changed the file:\n%s", same)
	}

	// Moved up with its comment, one removed, one changed, one added: the
	// loose lines and Argus's stay where they were.
	got := f.rebuild([]tunnel.PGHBAItem{
		{From: 6, Text: "local all postgres peer"},
		{From: 13, Text: "host all all 127.0.0.1/32 scram-sha-256"},
		{From: 14, Text: "host app,reports all 10.0.0.0/8 scram-sha-256"},
		{Text: "hostssl all all 192.168.0.0/16 scram-sha-256"},
	})
	want := `# PostgreSQL Client Authentication Configuration File
# (the sample's long header)

# DO NOT DISABLE!
# Database administrative login by Unix domain socket
local   all             postgres                                peer

# TYPE  DATABASE        USER            ADDRESS                 METHOD

# IPv4 local connections:
host    all             all             127.0.0.1/32            scram-sha-256
host app,reports all 10.0.0.0/8 scram-sha-256
hostssl all all 192.168.0.0/16 scram-sha-256

# Which machines can connect, set in Argus, which changes only the lines that end with # argus
host all all 10.0.0.61/32 scram-sha-256 # argus
`
	if got != want {
		t.Fatalf("got:\n%s", got)
	}

	// A file with no rules of its own takes them above Argus's lines.
	bare := parseHBAFile("# nothing yet\n\n# Which machines can connect, set in Argus # argus\nhost all all 10.0.0.61/32 md5 # argus\n")
	got = bare.rebuild([]tunnel.PGHBAItem{{Text: "local all all peer"}})
	if got != "# nothing yet\nlocal all all peer\n\n# Which machines can connect, set in Argus # argus\nhost all all 10.0.0.61/32 md5 # argus\n" {
		t.Fatalf("bare:\n%s", got)
	}
}

func noMembers(string, string) tri { return triNo }

func entriesOf(t *testing.T, rules ...string) []hbaEntry {
	t.Helper()
	return parseHBAFile(strings.Join(rules, "\n") + "\n").entries
}

func TestHBADecide(t *testing.T) {
	helper := hbaConn{local: true, db: "shop", user: "postgres"}
	for _, c := range []struct {
		rules  []string
		line   int
		method string
		known  bool
	}{
		{[]string{"local all postgres peer"}, 1, "peer", true},
		{[]string{"local all all reject", "local all postgres peer"}, 1, "reject", true},
		{[]string{"host all all 127.0.0.1/32 md5", "local shop,other all trust"}, 2, "trust", true},
		{[]string{"local other all peer"}, 0, "", true},
		{[]string{"local @dbs all peer"}, 1, "peer", false},
		{[]string{"local all +admins reject", "local all all peer"}, 2, "peer", true},
		{[]string{"include extra.conf", "local all all peer"}, 1, "", false},
	} {
		v := hbaDecide(entriesOf(t, c.rules...), helper, noMembers)
		if v.Line != c.line || v.Method != c.method || v.Known != c.known {
			t.Errorf("%v: %+v", c.rules, v)
		}
	}
	tcp := hbaConn{addr: netip.MustParseAddr("127.0.0.1"), db: "shop", user: "ana", ssl: true}
	if v := hbaDecide(entriesOf(t, "hostssl all all 127.0.0.1/32 md5"), tcp, noMembers); v.Known {
		t.Errorf("hostssl is judged before knowing TLS: %+v", v)
	}
	if v := hbaDecide(entriesOf(t, "host all all ::1/128 reject", "host all all samehost scram-sha-256"), tcp, noMembers); v.Line != 2 {
		t.Errorf("samehost: %+v", v)
	}
	member := func(user, group string) tri { return boolTri(user == "ana" && group == "argus_shop_dba") }
	if v := hbaDecide(entriesOf(t, "host all +argus_shop_dba 127.0.0.1/32 reject"), tcp, member); v.Method != "reject" || !v.Known {
		t.Errorf("membership: %+v", v)
	}
}

// The change that would lock Argus out is refused before the file is
// touched: the helper needs peer on the socket, sessions a password.
func TestHBALockout(t *testing.T) {
	p := hbaPaths(PGAdminRequest{Socket: "/var/run/postgresql", Database: "shop", Role: "ana"}, false)
	old := entriesOf(t, "local all postgres peer", "local all all peer", "host all all 127.0.0.1/32 scram-sha-256")
	if why := hbaLockout(p, old, old, noMembers); why != "" {
		t.Fatalf("no change locked out: %s", why)
	}
	if why := hbaLockout(p, old, entriesOf(t, "local all all md5", "host all all 127.0.0.1/32 scram-sha-256"), noMembers); !strings.Contains(why, "as postgres") ||
		!strings.Contains(why, "ask for md5") {
		t.Fatalf("the helper's way: %q", why)
	}
	if why := hbaLockout(p, old, entriesOf(t, "local all postgres peer", "host all all 127.0.0.1/32 reject"), noMembers); !strings.Contains(why, "sessions") {
		t.Fatalf("the sessions' way: %q", why)
	}
	// Moving the password line to the socket is still a way in.
	if why := hbaLockout(p, old, entriesOf(t, "local all postgres peer", "local all all scram-sha-256"), noMembers); why != "" {
		t.Fatalf("a socket with a password: %s", why)
	}
	// A line Argus cannot judge first is not called a lockout.
	if why := hbaLockout(p, old, entriesOf(t, "local all @admins reject", "host all all 127.0.0.1/32 scram-sha-256"), noMembers); why != "" {
		t.Fatalf("an unknown line: %s", why)
	}
	// A way that did not work before is not this change's doing.
	broken := entriesOf(t, "local all all reject")
	if why := hbaLockout(p, broken, broken, noMembers); why != "" {
		t.Fatalf("already broken: %s", why)
	}
}

// Against a real Postgres whose pg_hba.conf this test can reach: rules are
// read, reordered and written, a file Postgres would not load and a change
// from a stale read are refused with the file untouched, and a reload after
// which Argus cannot sign in again puts the old file back. Skipped where
// Postgres runs in a container.
func TestHBAHelperOnARealPostgres(t *testing.T) {
	dsn := os.Getenv("ARGUS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ARGUS_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	conn, err := pgConnect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	hba, err := showText(ctx, conn, "SHOW hba_file")
	if err != nil {
		t.Skip("cannot read hba_file: " + err.Error())
	}
	before, err := os.ReadFile(hba)
	if err != nil {
		t.Skip("pg_hba.conf is not on this machine: " + err.Error())
	}
	t.Cleanup(func() {
		_ = os.WriteFile(hba, before, 0o600)
		_ = os.Remove(hba + hbaPreviousSuffix)
		_, _ = pgExec(ctx, conn, "SELECT pg_reload_conf()")
	})
	hbaReloadWait = 100 * time.Millisecond
	dials := 0
	dialOK := func(ctx context.Context) error {
		dials++
		return redial(func(ctx context.Context) (*caduceus.Conn, error) { return pgConnect(ctx, dsn) })(ctx)
	}
	dctx := withAdminDial(ctx, dialOK)
	read := func() PGHBAView {
		t.Helper()
		res := pgHBAHelper(dctx, conn, PGAdminRequest{Admin: &tunnel.PGAdminOp{Kind: tunnel.AdminHBA}})
		if !res.OK {
			t.Fatal(res.Error)
		}
		var v PGHBAView
		_ = json.Unmarshal(res.Data, &v)
		return v
	}
	set := func(c context.Context, base string, items []tunnel.PGHBAItem) PGAdminResult {
		return pgHBAHelper(c, conn, PGAdminRequest{Admin: &tunnel.PGAdminOp{Kind: tunnel.AdminHBASet,
			HBA: &tunnel.PGHBAChange{Base: base, Rules: items}}})
	}
	v := read()
	if len(v.Entries) == 0 || v.Base != hbaHash(string(before)) || v.File != hba {
		t.Fatalf("read %+v", v)
	}
	keep := func(extra ...tunnel.PGHBAItem) []tunnel.PGHBAItem {
		var out []tunnel.PGHBAItem
		for _, e := range v.Entries {
			out = append(out, tunnel.PGHBAItem{From: e.Line, Text: e.Text})
		}
		return append(extra, out...)
	}

	// A new rule first: written, loaded, and the old file kept beside it.
	res := set(dctx, v.Base, keep(tunnel.PGHBAItem{Text: "host all argus_nobody 10.254.0.0/16 reject"}))
	if !res.OK {
		t.Fatal(res.Error)
	}
	var after PGHBAView
	_ = json.Unmarshal(res.Data, &after)
	if !after.Changed || after.Entries[0].Rule.Address != "10.254.0.0/16" || dials != 1 {
		t.Fatalf("after %+v (dials %d)", after.Entries, dials)
	}
	if kept, _ := os.ReadFile(hba + hbaPreviousSuffix); string(kept) != string(before) {
		t.Fatal("the old file was not kept")
	}
	got, _ := showText(ctx, conn, "SELECT count(*) FROM pg_hba_file_rules WHERE address = '10.254.0.0' AND error IS NULL")
	if got != "1" {
		t.Fatalf("Postgres does not list the new rule: %s", got)
	}

	// From the stale read: refused, file untouched.
	now, _ := os.ReadFile(hba)
	if res := set(dctx, v.Base, keep()); res.OK || !strings.Contains(res.Error, "changed since it was read") {
		t.Fatalf("a stale change: %+v", res)
	}
	// A rule Postgres would not load (cert needs hostssl): put back.
	v = read()
	if res := set(dctx, v.Base, keep(tunnel.PGHBAItem{Text: "host all all 10.253.0.0/16 cert"})); res.OK || !strings.Contains(res.Error, "put back") {
		t.Fatalf("a file Postgres refuses: %+v", res)
	}
	if again, _ := os.ReadFile(hba); string(again) != string(now) {
		t.Fatal("the refused file was left in place")
	}
	// A reload after which Argus cannot sign in: put back and reloaded.
	failing := withAdminDial(ctx, func(context.Context) error { return os.ErrPermission })
	if res := set(failing, v.Base, keep(tunnel.PGHBAItem{Text: "host all argus_nobody 10.252.0.0/16 reject"})); res.OK ||
		!strings.Contains(res.Error, "put back as it was and Postgres reloaded") {
		t.Fatalf("a reload that locks out: %+v", res)
	}
	if again, _ := os.ReadFile(hba); string(again) != string(now) {
		t.Fatal("the file that locked Argus out was left in place")
	}
	// Back as it was: the list as first read.
	v = read()
	var first []tunnel.PGHBAItem
	for _, e := range v.Entries[1:] {
		first = append(first, tunnel.PGHBAItem{From: e.Line, Text: e.Text})
	}
	if res := set(dctx, v.Base, first); !res.OK {
		t.Fatal(res.Error)
	}
	if back, _ := os.ReadFile(hba); string(back) != string(before) {
		t.Fatalf("not as it was:\n%s", back)
	}
}

// A change is recorded, with its approval, before the helper sees it; one
// that lets machines off the server in with no password does not run
// without an approval, and nothing of it is recorded or run.
func TestHBASetRecordsFirstAndRefusesTrustUnapproved(t *testing.T) {
	var ran []string
	var log, restarted []string
	f := &pgNetFake{log: &log}
	s, st := pgNetSession(t, f, nil, &restarted)
	s.admin = func(_ context.Context, req PGAdminRequest) PGAdminResult {
		ran = append(ran, req.Admin.Kind)
		return PGAdminResult{OK: true, Data: []byte(`{"file":"/etc/postgresql/16/main/pg_hba.conf","changed":true}`)}
	}
	base := strings.Repeat("c", 64)
	op := &tunnel.PGAdminOp{Kind: tunnel.AdminHBASet, HBA: &tunnel.PGHBAChange{Base: base, Rules: []tunnel.PGHBAItem{
		{Text: "local all postgres peer"}, {Text: "host all all 0.0.0.0/0 trust"}}}}
	if err := s.hba(context.Background(), tunnel.PGRequest{ID: 1, Op: "admin", Admin: op}); err != nil {
		t.Fatal(err)
	}
	ans, recs := answers(t, st)
	if len(ans) != 1 || ans[0].Type != "error" || !strings.Contains(ans[0].Error, "someone else approves") || len(recs) != 0 || len(ran) != 0 {
		t.Fatalf("unapproved trust: answers %+v records %+v ran %v", ans, recs, ran)
	}
	if err := s.hba(context.Background(), tunnel.PGRequest{ID: 2, Op: "admin", Admin: op, Approval: "ap-9"}); err != nil {
		t.Fatal(err)
	}
	ans, recs = answers(t, st)
	if len(ans) != 1 || ans[0].Type != "admin" || ans[0].Tag != "PG_HBA" || !slices.Equal(ran, []string{tunnel.AdminHBASet}) {
		t.Fatalf("approved: answers %+v ran %v", ans, ran)
	}
	if len(recs) != 2 || recs[0].Kind != "admin" || recs[0].Approval != "ap-9" || recs[0].SQL != tunnel.PGHBAText(*op) || recs[1].Kind != "done" {
		t.Fatalf("records %+v", recs)
	}

	// Another server's Postgres is that server's agent's to change.
	s.db.Host = "10.0.0.9"
	if err := s.hba(context.Background(), tunnel.PGRequest{ID: 3, Op: "admin", Admin: &tunnel.PGAdminOp{Kind: tunnel.AdminHBA}}); err != nil {
		t.Fatal(err)
	}
	if ans, _ := answers(t, st); len(ans) != 1 || !strings.Contains(ans[0].Error, "another server") {
		t.Fatalf("remote: %+v", ans)
	}
}
