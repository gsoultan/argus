//go:build !windows

package agent

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gsoultan/caduceus/clickhouse"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Against a real ClickHouse, when ARGUS_TEST_CLICKHOUSE_PORT names the native
port of one whose default user signs in with no password and has access
management, as the official image started with CLICKHOUSE_SKIP_USER_SETUP=1
does:

	docker run -d --network host -e CLICKHOUSE_SKIP_USER_SETUP=1 clickhouse/clickhouse-server:24.8
	ARGUS_TEST_CLICKHOUSE_PORT=9000 go test ./internal/agent -run ClickHouse

The test makes its own databases (argus_t_*) and drops them after.
*/

func chTest(t *testing.T) int {
	t.Helper()
	p := os.Getenv("ARGUS_TEST_CLICKHOUSE_PORT")
	if p == "" {
		t.Skip("ARGUS_TEST_CLICKHOUSE_PORT is not set")
	}
	port, _ := strconv.Atoi(p)
	return port
}

// chRoot is the test's own administrator connection.
func chRoot(t *testing.T, port int) *clickhouse.Conn {
	t.Helper()
	c, err := chConnect(context.Background(), "127.0.0.1", port, "default", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func chExec(t *testing.T, c *clickhouse.Conn, stmts ...string) {
	t.Helper()
	for _, q := range stmts {
		if _, err := c.Exec(context.Background(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// chDB makes a scratch database with a table of three rows.
func chDB(t *testing.T, root *clickhouse.Conn, name string) {
	t.Helper()
	n := tunnel.ClickHouseIdent(name)
	chExec(t, root, "DROP DATABASE IF EXISTS "+n, "CREATE DATABASE "+n,
		"CREATE TABLE "+n+".items (id UInt64, name String, note Nullable(String), tags Array(String)) ENGINE = MergeTree ORDER BY id",
		"INSERT INTO "+n+".items VALUES (1,'one',NULL,['a']),(2,'two','b',[]),(3,'three','c',['x','y'])")
	t.Cleanup(func() { _, _ = root.Exec(context.Background(), "DROP DATABASE IF EXISTS "+n) })
}

type chService struct {
	svc  TunnelService
	dir  string
	port int
}

func newCHService(t *testing.T) chService {
	port := chTest(t)
	dir := t.TempDir()
	svc := ClickHouse(ClickHouseConfig{StoreConfig: StoreConfig{Verifier: &tunnel.GrantVerifier{Host: "db-01"}, RecordDir: dir},
		AdminFile: filepath.Join(t.TempDir(), "none.conf")})
	return chService{svc: svc, dir: dir, port: port}
}

func (m chService) open(t *testing.T, role, dbname, level string, extra func(*tunnel.GrantDB)) (*pgHarness, error) {
	t.Helper()
	key, _ := tunnel.GrantKeyFromSecret(strings.Repeat("s", 32))
	pub := key.Public().(ed25519.PublicKey)
	g := tunnel.NewGrant("ana.sari@corp.example", "db-01", role, "")
	g.Service = tunnel.ClickHouseService
	g.DB = &tunnel.GrantDB{ID: "c1", Engine: tunnel.EngineClickHouse, Name: dbname, Host: "127.0.0.1", Port: m.port, Level: level}
	if extra != nil {
		extra(g.DB)
	}
	tok, err := tunnel.SignGrant(key, g)
	if err != nil {
		t.Fatal(err)
	}
	a, b := net.Pipe()
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	closeOnce := sync.OnceFunc(func() { cancel(); _ = a.Close(); _ = b.Close(); <-done })
	t.Cleanup(closeOnce)
	go func() {
		defer close(done)
		m.svc(ctx, &Call{Header: tunnel.Header{Service: tunnel.ClickHouseService, Grant: tok}, Stream: pipeStream{a}, GrantKey: pub})
	}()
	h := &pgHarness{t: t, stream: pipeStream{b}, fr: tunnel.NewFrameReader(b), dir: m.dir, done: done, close: closeOnce}
	var ans tunnel.Answer
	if err := tunnel.ReadJSON(b, &ans); err != nil {
		t.Fatal(err)
	}
	if !ans.OK {
		closeOnce()
		return nil, &refusal{ans.Error}
	}
	if h.ready = h.answer(); h.ready.Type != "ready" || h.ready.Level != level {
		t.Fatalf("expected ready at %s, got %+v", level, h.ready)
	}
	return h, nil
}

func (m chService) mustOpen(t *testing.T, dbname, level string) *pgHarness {
	t.Helper()
	h, err := m.open(t, "ana_sari", dbname, level, nil)
	if err != nil {
		t.Fatalf("clickhouse session refused: %v", err)
	}
	return h
}

// chShut reports whether a user may sign in from nowhere.
func chShut(t *testing.T, root *clickhouse.Conn, user string) bool {
	t.Helper()
	var n uint64
	if err := root.QueryRow(context.Background(), `SELECT count() FROM system.users WHERE name = {u:String}
	  AND length(host_ip) = 0 AND length(host_names) = 0 AND length(host_names_regexp) = 0 AND length(host_names_like) = 0`,
		clickhouse.Named("u", user)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func TestClickHouseLevelsAreGrants(t *testing.T) {
	m := newCHService(t)
	root := chRoot(t, m.port)
	chDB(t, root, "argus_t_levels")

	read := m.mustOpen(t, "argus_t_levels", tunnel.LevelRead)
	if read.ready.Role != "argus-ana_sari-read" || read.ready.Version == "" {
		t.Fatalf("ready: %+v", read.ready)
	}
	cols, rows, a := read.run(1, "SELECT id, name, note, tags FROM items ORDER BY id", 0)
	if a.Type != "done" || a.Tag != "SELECT 3" || len(rows) != 3 || len(cols) != 4 {
		t.Fatalf("select: %+v %v", a, rows)
	}
	if cols[0].Type != "UInt64" || cell(rows, 0, 2) != "<null>" || cell(rows, 2, 1) != "three" || cell(rows, 2, 3) != "['x','y']" {
		t.Fatalf("values: %+v %q %q %q", cols, cell(rows, 0, 2), cell(rows, 2, 1), cell(rows, 2, 3))
	}
	if _, _, a := read.run(2, "INSERT INTO items VALUES (4,'four',NULL,[])", 0); a.Type != "error" {
		t.Fatalf("read inserted: %+v", a)
	}
	// Table functions that reach outside the database need grants on *.*.
	if _, _, a := read.run(3, "SELECT * FROM url('http://127.0.0.1:1/', CSV, 'a String')", 0); a.Type != "error" {
		t.Fatalf("read reached a URL: %+v", a)
	}
	read.close()

	write := m.mustOpen(t, "argus_t_levels", tunnel.LevelWrite)
	if _, _, a := write.run(1, "INSERT INTO items VALUES (4,'four',NULL,[]),(5,'five','e',[])", 0); a.Type != "done" || a.Tag != "INSERT 2" || a.Rows != 2 {
		t.Fatalf("insert: %+v", a)
	}
	if _, _, a := write.run(2, "CREATE TABLE t2 (id UInt8) ENGINE = Memory", 0); a.Type != "error" || !strings.Contains(a.Error, "Not enough privileges") || a.Detail != "ClickHouse error 497" {
		t.Fatalf("write created a table: %+v", a)
	}
	if !recordedAs(write.rec, "CREATE TABLE t2 (id UInt8) ENGINE = Memory", "error") {
		t.Fatalf("the refused statement is not recorded: %+v", write.rec)
	}
	write.close()

	owner := m.mustOpen(t, "argus_t_levels", tunnel.LevelOwner)
	if _, _, a := owner.run(1, "CREATE TABLE t2 (id UInt8) ENGINE = Memory", 0); a.Type != "done" {
		t.Fatalf("owner create: %+v", a)
	}
	owner.close()

	// Nothing on any other database, at any level.
	chDB(t, root, "argus_t_other")
	dba := m.mustOpen(t, "argus_t_levels", tunnel.LevelDBA)
	if _, _, a := dba.run(1, "SELECT * FROM argus_t_other.items", 0); a.Type != "error" {
		t.Fatalf("dba read another database: %+v", a)
	}
	if _, _, a := dba.run(2, "SELECT count() FROM system.query_log", 0); a.Type != "error" {
		t.Fatalf("dba read the server's query log: %+v", a)
	}
	dba.close()

	// Closed: every user is shut again.
	for _, lvl := range []string{"read", "write", "owner", "dba"} {
		if u := tunnel.ClickHouseUser("ana_sari", lvl); !chShut(t, root, u) {
			t.Fatalf("%s may still sign in after its session", u)
		}
	}
}

func TestClickHouseRecordingGuardAndParams(t *testing.T) {
	m := newCHService(t)
	root := chRoot(t, m.port)
	chDB(t, root, "argus_t_rec")
	h := m.mustOpen(t, "argus_t_rec", tunnel.LevelDBA)

	_, _, a := h.run(1, "TRUNCATE TABLE items", 0)
	if a.Type != "error" || a.Guard == nil {
		t.Fatalf("a TRUNCATE was not stopped: %+v", a)
	}
	var n uint64
	_ = root.QueryRow(context.Background(), "SELECT count() FROM argus_t_rec.items").Scan(&n)
	if n != 3 {
		t.Fatalf("the guarded TRUNCATE ran: %d rows left", n)
	}
	// Values from the console's :name, as $n, bound by the server; a $1 in
	// quotes is text; a number column compares with a value given as text.
	_, rows, a := h.do(tunnel.PGRequest{ID: 2, Op: "run",
		SQL:    "SELECT $1 AS a, '$1' AS b, $2 AS c, name FROM items WHERE id = $3",
		Params: []*string{ptr("it's"), nil, ptr("2")}})
	if a.Type != "done" || cell(rows, 0, 0) != "it's" || cell(rows, 0, 1) != "$1" || cell(rows, 0, 2) != "<null>" || cell(rows, 0, 3) != "two" {
		t.Fatalf("params: %+v %v", a, rows)
	}
	if _, _, a := h.do(tunnel.PGRequest{ID: 3, Op: "run", SQL: "SELECT $2", Params: []*string{ptr("x")}}); a.Type != "error" {
		t.Fatalf("a $2 with one value ran: %+v", a)
	}
	// One statement per request.
	if _, _, a := h.run(4, "SELECT 1; SELECT 2", 0); a.Type != "error" {
		t.Fatalf("two statements ran: %+v", a)
	}
	h.close()

	b, err := os.ReadFile(m.dir + "/" + recordingName(m.dir, t))
	if err != nil {
		t.Fatal(err)
	}
	if v, err := tunnel.VerifyPGRecording(strings.NewReader(string(b)), ""); err != nil || !v.OK {
		t.Fatalf("the recording does not verify: %+v %v", v, err)
	}
	if !recordedAs(h.rec, "TRUNCATE TABLE items", "error") {
		t.Fatalf("recording: %+v", h.rec)
	}
}

// A cancel stops the statement; the session goes on, on a new connection.
func TestClickHouseCancel(t *testing.T) {
	m := newCHService(t)
	root := chRoot(t, m.port)
	chDB(t, root, "argus_t_cancel")
	h := m.mustOpen(t, "argus_t_cancel", tunnel.LevelRead)
	h.send(tunnel.PGRequest{ID: 1, Op: "run", SQL: "SELECT sleepEachRow(1) FROM numbers(20) SETTINGS max_block_size = 1"})
	// The pipe holds the agent until its recording line is read.
	for !h.stmtSeen(1) {
		typ, p, err := h.fr.Next()
		if err != nil {
			t.Fatal(err)
		}
		if typ == tunnel.FramePGRecord {
			var r tunnel.PGRecord
			_ = json.Unmarshal(p, &r)
			h.rec = append(h.rec, r)
		}
	}
	time.Sleep(700 * time.Millisecond)
	start := time.Now()
	h.send(tunnel.PGRequest{ID: 1, Op: "cancel"})
	_, _, a := h.collect(1)
	if a.Type != "error" || !strings.Contains(a.Error, "cancelled") || a.Code != "57014" {
		t.Fatalf("cancel: %+v", a)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("the cancel took %s", time.Since(start))
	}
	if _, rows, a := h.run(2, "SELECT count() FROM items", 0); a.Type != "done" || cell(rows, 0, 0) != "3" {
		t.Fatalf("after the cancel: %+v %v", a, rows)
	}
	// The server's own timeout.
	h.close()
	h2, err := m.open(t, "ana_sari", "argus_t_cancel", tunnel.LevelRead, func(db *tunnel.GrantDB) { db.StatementTimeoutMS = 1000 })
	if err != nil {
		t.Fatal(err)
	}
	if _, _, a := h2.run(1, "SELECT sleepEachRow(1) FROM numbers(5) SETTINGS max_block_size = 1", 0); a.Type != "error" || a.Code != "57014" {
		t.Fatalf("timeout: %+v", a)
	}
}

func TestClickHouseRowLimitAndSchema(t *testing.T) {
	m := newCHService(t)
	root := chRoot(t, m.port)
	chDB(t, root, "argus_t_tree")
	chExec(t, root, "CREATE VIEW argus_t_tree.v AS SELECT id FROM argus_t_tree.items")
	h := m.mustOpen(t, "argus_t_tree", tunnel.LevelRead)
	_, rows, a := h.run(1, "SELECT number FROM numbers(1000000)", 10)
	if a.Type != "done" || !a.Truncated || len(rows) != 10 || a.Tag != "SELECT 10" {
		t.Fatalf("row limit: %+v %d", a, len(rows))
	}
	if _, rows, a := h.run(2, "SELECT 1", 0); a.Type != "done" || cell(rows, 0, 0) != "1" {
		t.Fatalf("after the limit: %+v %v", a, rows)
	}
	objs := schemaOf(t, h, 3, "objects", "")
	kinds := map[string]string{}
	for _, o := range objs {
		kinds[o.Name] = o.Kind
	}
	if kinds["items"] != "table" || kinds["v"] != "view" {
		t.Fatalf("objects: %+v", objs)
	}
	cols := schemaOf(t, h, 4, "columns", "items")
	if len(cols) != 4 || cols[0].Name != "id" || !strings.Contains(cols[0].Detail, "UInt64") || !strings.Contains(cols[0].Detail, "key") {
		t.Fatalf("columns: %+v", cols)
	}
	if s := schemaOf(t, h, 5, "schemas", ""); len(s) != 1 || s[0].Count != 2 {
		t.Fatalf("schemas: %+v", s)
	}
}

// schemaOf asks for a schema list and joins its parts.
func schemaOf(t *testing.T, h *pgHarness, id uint32, kind, object string) []tunnel.PGObject {
	t.Helper()
	h.send(tunnel.PGRequest{ID: id, Op: "schema", Kind: kind, Object: object})
	var out []tunnel.PGObject
	for {
		a := h.answer()
		if a.Type == "error" {
			t.Fatalf("%s: %s", kind, a.Error)
		}
		out = append(out, a.Objects...)
		if !a.More {
			return out
		}
	}
}

func TestClickHousePerfIsDBAOnly(t *testing.T) {
	m := newCHService(t)
	root := chRoot(t, m.port)
	chDB(t, root, "argus_t_perf")
	h := m.mustOpen(t, "argus_t_perf", tunnel.LevelOwner)
	if a := h.admin(1, tunnel.PGAdminOp{Kind: tunnel.AdminClickHousePerf}); a.Type != "error" || a.Code != "42501" {
		t.Fatalf("owner read the server's statistics: %+v", a)
	}
	h.close()
	// Something worth analysing: a table of many small parts, from one insert
	// per row, and a statement that reads the whole table each time.
	chExec(t, root, "SYSTEM STOP MERGES argus_t_perf.items")
	for i := range 40 {
		chExec(t, root, fmt.Sprintf("INSERT INTO argus_t_perf.items VALUES (%d, 'n%d', NULL, [])", 10+i, i))
	}
	d := m.mustOpen(t, "argus_t_perf", tunnel.LevelDBA)
	for range 5 {
		_, _, _ = d.run(1, "SELECT name, count() FROM items WHERE note IS NULL GROUP BY name", 0)
	}
	chExec(t, root, "SYSTEM FLUSH LOGS")
	a := d.admin(2, tunnel.PGAdminOp{Kind: tunnel.AdminClickHousePerf})
	if a.Type != "admin" {
		t.Fatalf("perf: %+v", a)
	}
	var p tunnel.ClickHousePerf
	if err := json.Unmarshal(a.Admin, &p); err != nil {
		t.Fatal(err)
	}
	if p.Version == "" || p.Uptime <= 0 || p.Tables == nil || len(p.Tables.Rows) != 1 || p.Tables.Rows[0][0] != "items" ||
		p.Metrics["Query"] == "" || p.Disks == nil {
		t.Fatalf("perf answer: %+v", p)
	}
	for _, miss := range p.Missing {
		if !strings.HasPrefix(miss, "query_log") && !strings.HasPrefix(miss, "replicas") {
			t.Fatalf("missing: %v", p.Missing)
		}
	}
	// The console's analysis is tested against this answer
	// (web/src/lib/clickhousePerformance.fixture.json); this writes it again.
	if out := os.Getenv("ARGUS_CH_PERF_FIXTURE"); out != "" {
		b, _ := json.MarshalIndent(p, "", "  ")
		if err := os.WriteFile(out, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestClickHouseDiscoverAndCreate(t *testing.T) {
	port := chTest(t)
	root := chRoot(t, port)
	chDB(t, root, "argus_t_found")
	none := filepath.Join(t.TempDir(), "none.conf")
	ctx := context.Background()
	res := discoverClickHouse(ctx, tunnel.GrantDiscover{Engine: tunnel.EngineClickHouse, Host: "127.0.0.1", Port: port}, none)
	if !res.OK || res.Version == "" {
		t.Fatalf("%+v", res)
	}
	found := false
	for _, d := range res.Databases {
		if tunnel.IsClickHouseSystemDB(d.Name) {
			t.Fatalf("listed ClickHouse's own %s", d.Name)
		}
		found = found || (d.Name == "argus_t_found" && d.Bytes > 0)
	}
	if !found {
		t.Fatalf("argus_t_found is not listed with its size: %+v", res.Databases)
	}

	_, _ = root.Exec(ctx, "DROP DATABASE IF EXISTS argus_t_made")
	_, _ = root.Exec(ctx, "DROP USER IF EXISTS app_owner")
	t.Cleanup(func() {
		_, _ = root.Exec(ctx, "DROP DATABASE IF EXISTS argus_t_made")
		_, _ = root.Exec(ctx, "DROP USER IF EXISTS app_owner")
	})
	c := tunnel.GrantCreate{Op: tunnel.CreateOpCreate, Engine: tunnel.EngineClickHouse, Host: "127.0.0.1", Port: port,
		Name: "argus_t_made", Owner: &tunnel.CreateOwner{Kind: tunnel.OwnerNew, Name: "app_owner"}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	const pw = "a-long-app-password-1"
	r := createClickHouse(ctx, none, c, pw)
	if !r.OK {
		t.Fatalf("create: %+v", r)
	}
	for _, s := range r.Statements {
		if strings.Contains(s, pw) {
			t.Fatalf("a statement holds the password: %s", s)
		}
	}
	app, err := chConnect(ctx, "127.0.0.1", port, "app_owner", pw, "argus_t_made", nil)
	if err != nil {
		t.Fatalf("the owner cannot sign in: %v", err)
	}
	if _, err := app.Exec(ctx, "CREATE TABLE t (id UInt8) ENGINE = Memory"); err != nil {
		t.Fatalf("the owner cannot make a table: %v", err)
	}
	_ = app.Close(ctx)
	if r := createClickHouse(ctx, none, c, pw); r.OK || !r.Exists {
		t.Fatalf("made over a taken name: %+v", r)
	}
	// A new password for the owner.
	sp := tunnel.GrantCreate{Op: tunnel.CreateOpSetPassword, Engine: tunnel.EngineClickHouse, Host: "127.0.0.1", Port: port,
		Name: "argus_t_made", Owner: &tunnel.CreateOwner{Kind: tunnel.OwnerExisting, Name: "app_owner"}}
	if err := sp.Validate(); err != nil {
		t.Fatal(err)
	}
	if r := ownClickHouse(ctx, none, sp, "another-long-password-2"); !r.OK {
		t.Fatalf("set password: %+v", r)
	}
	if _, err := chConnect(ctx, "127.0.0.1", port, "app_owner", pw, "argus_t_made", nil); err == nil {
		t.Fatal("the old password still signs in")
	}
	// Options list the owner with what it reaches.
	o := createClickHouse(ctx, none, tunnel.GrantCreate{Op: tunnel.CreateOpOptions, Engine: tunnel.EngineClickHouse,
		Host: "127.0.0.1", Port: port}, "")
	ok := false
	for _, u := range o.Options.Users {
		ok = ok || (u.Name == "app_owner" && strings.Contains(u.Reach, "argus_t_made"))
	}
	if !o.OK || !ok {
		t.Fatalf("options: %+v %+v", o, o.Options)
	}
}

// A session left open by an agent that stopped is shut by the next one.
func TestClickHouseSweep(t *testing.T) {
	m := newCHService(t)
	root := chRoot(t, m.port)
	chDB(t, root, "argus_t_sweep")
	chExec(t, root, "CREATE USER IF NOT EXISTS `argus-left_over-read` IDENTIFIED WITH sha256_password BY 'x' HOST LOCAL")
	t.Cleanup(func() { _, _ = root.Exec(context.Background(), "DROP USER IF EXISTS `argus-left_over-read`") })
	h := m.mustOpen(t, "argus_t_sweep", tunnel.LevelRead)
	defer h.close()
	if !chShut(t, root, "argus-left_over-read") {
		t.Fatal("the left-over user was not shut")
	}
}

func TestClickHouseValueText(t *testing.T) {
	at := time.Date(2024, 1, 2, 3, 4, 5, 123_000_000, time.UTC)
	for _, c := range []struct {
		v    any
		typ  string
		want string
	}{
		{uint64(7), "UInt64", "7"},
		{float32(1.5), "Float32", "1.5"},
		{true, "Bool", "true"},
		{at, "Date", "2024-01-02"},
		{at, "DateTime", "2024-01-02 03:04:05"},
		{at, "DateTime64(3, 'UTC')", "2024-01-02 03:04:05.123"},
		{at, "Nullable(DateTime64(6))", "2024-01-02 03:04:05.123000"},
		{[]string{"a", "it's"}, "Array(String)", `['a','it\'s']`},
		{[][]uint8{{1}, {2, 3}}, "Array(Array(UInt8))", "[[1],[2,3]]"},
		{[]any{uint8(1), "x"}, "Tuple(UInt8, String)", "(1,'x')"},
		{map[string]uint8{"b": 2, "a": 1}, "Map(String, UInt8)", "{'a':1,'b':2}"},
		{[]*string{ptr("x"), nil}, "Array(Nullable(String))", "['x',NULL]"},
		{big.NewInt(5), "Int128", "5"},
		{netip.MustParseAddr("1.2.3.4"), "IPv4", "1.2.3.4"},
	} {
		if got := string(chValueText(c.v, c.typ)); got != c.want {
			t.Errorf("%T %s: %q, want %q", c.v, c.typ, got, c.want)
		}
	}
	if chValueText(nil, "Nullable(String)") != nil {
		t.Error("NULL is not nil")
	}
}

func TestClickHousePlaceholders(t *testing.T) {
	for _, c := range []struct{ in, out, bad string }{
		{"SELECT $1, '$1', `$2`, \"$1\" -- $1\n, $2 /* $1 */", "SELECT {p1:Nullable(String)}, '$1', `$2`, \"$1\" -- $1\n, {p2:Nullable(String)} /* $1 */", ""},
		{"SELECT 'it\\'s $1', $1", "SELECT 'it\\'s $1', {p1:Nullable(String)}", ""},
		{"SELECT x ? 1 : $1", "SELECT x ? 1 : {p1:Nullable(String)}", ""},
		{"SELECT $3", "", "$3 has no value"},
	} {
		out, bad := chPlaceholders(c.in, 2)
		if out != c.out || bad != c.bad {
			t.Errorf("%q: %q %q", c.in, out, bad)
		}
	}
	if out, _ := chPlaceholders("SELECT $1", 0); out != "SELECT $1" {
		t.Error("with no values the text changed")
	}
}

func TestClickHouseGrantRefusals(t *testing.T) {
	ok := tunnel.GrantDB{Name: "app", Host: "127.0.0.1", Port: 9000, Level: tunnel.LevelRead}
	if why := chGrantProblem(ok, "ana_sari"); why != "" {
		t.Fatal(why)
	}
	for _, c := range []struct {
		edit func(*tunnel.GrantDB)
		want string
	}{
		{func(d *tunnel.GrantDB) { d.Host = "10.0.0.5" }, "must be on this server"},
		{func(d *tunnel.GrantDB) { d.Name = "system" }, "does not say what to open"},
		{func(d *tunnel.GrantDB) { d.Level = "god" }, "unknown access level"},
		{func(d *tunnel.GrantDB) { d.ConfigPath = "/etc/../shadow" }, "admin file"},
	} {
		d := ok
		c.edit(&d)
		if why := chGrantProblem(d, "ana_sari"); !strings.Contains(why, c.want) {
			t.Errorf("%+v: %q", d, why)
		}
	}
}

func TestClickHouseAdminFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "clickhouse.conf")
	if err := os.WriteFile(p, []byte("# admin\nuser = ops\npassword = \"s3cret\"\nbackup_disk = backups\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := readClickHouseAdmin(p)
	if err != nil || c.user != "ops" || c.pw != "s3cret" || c.backupDisk != "backups" || !c.fromFile {
		t.Fatalf("%+v %v", c, err)
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readClickHouseAdmin(p); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("a file others can read was used: %v", err)
	}
	// A file the entry names must be there; the default one may be absent.
	if _, err := chAdminConn(context.Background(), "127.0.0.1", 1, filepath.Join(dir, "nope.conf"), ""); err == nil ||
		!strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("a missing named file: %v", err)
	}
}
