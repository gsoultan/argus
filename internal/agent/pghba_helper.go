package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus"
)

/*
The helper's half of Sign-in rules: it runs as the server's postgres
account, which owns pg_hba.conf. It reads the file as rules and writes a
new order of them, with four guards:

  - the change names the hash of the file it was made from, and a file that
    changed since is refused;
  - a change that would stop Argus signing in (the helper over its socket as
    postgres, or a person's session as their role) is refused before the
    file is touched, from the rules as Postgres would read them top down;
  - a file Postgres would not load (pg_hba_file_rules has an error) is put
    back before anything reloads;
  - after the reload the helper signs in again the way it signed in this
    time; if it cannot, the old file is put back and Postgres reloaded.

The file as it was is kept beside it as pg_hba.conf.argus-previous.
Argus's own lines (the Network panel's) are left where they are.
*/

// PGHBAView answers hba and hba.set.
type PGHBAView struct {
	File    string       `json:"file"`
	Base    string       `json:"base"`
	Version string       `json:"version,omitempty"`
	SSL     bool         `json:"ssl"`
	Method  string       `json:"method"`
	Entries []PGHBAEntry `json:"entries"`
	Argus   []string     `json:"argus,omitempty"`
	Errors  []string     `json:"errors,omitempty"`
	Admin   *PGHBASignIn `json:"admin,omitempty"`
	Session *PGHBASignIn `json:"session,omitempty"`
	Backup  string       `json:"backup,omitempty"`
	Changed bool         `json:"changed,omitempty"`
	Loaded  int          `json:"loaded,omitempty"`
}

// PGHBAEntry is one rule or include of the file, in order.
type PGHBAEntry struct {
	// Line is where the entry starts in the file, which a change names as
	// From.
	Line    int            `json:"line"`
	Text    string         `json:"text"`
	Comment string         `json:"comment,omitempty"`
	Rule    tunnel.HBARule `json:"rule"`
	// Error is Postgres's own complaint about the line, if any.
	Error string `json:"error,omitempty"`
}

// PGHBASignIn is how Argus signs in, and the line that lets it.
type PGHBASignIn struct {
	What   string `json:"what"`
	Line   int    `json:"line,omitempty"`
	Method string `json:"method,omitempty"`
	// Known is false when a line Argus cannot judge (a host name, a file
	// of names, a pattern) comes first.
	Known bool `json:"known"`
	OK    bool `json:"ok"`
}

// hbaFile is pg_hba.conf split into lines, with the entries that are not
// Argus's own.
type hbaFile struct {
	lines   []string
	entries []hbaEntry
}

type hbaEntry struct {
	// first is the first attached comment line, start..end the entry's own
	// lines (more than one when a line ends with a backslash).
	first, start, end int
	text              string
	rule              tunnel.HBARule
	err               error
}

func (e hbaEntry) comment(lines []string) string {
	var c []string
	for i := e.first; i < e.start; i++ {
		c = append(c, strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[i]), "#")))
	}
	return strings.Join(c, "\n")
}

func hbaComment(line string) bool { return strings.HasPrefix(strings.TrimSpace(line), "#") }

// parseHBAFile reads text into lines and entries. A comment directly above
// an entry, with no blank line between, is the entry's and moves with it.
func parseHBAFile(text string) hbaFile {
	f := hbaFile{lines: strings.Split(strings.TrimSuffix(text, "\n"), "\n")}
	if text == "" {
		f.lines = nil
	}
	owned := -1
	for i := 0; i < len(f.lines); i++ {
		line := f.lines[i]
		if strings.TrimSpace(line) == "" || hbaComment(line) || isArgusLine(line) {
			continue
		}
		start, joined := i, strings.TrimRight(line, " \t\r")
		for strings.HasSuffix(joined, `\`) && i+1 < len(f.lines) {
			i++
			joined = strings.TrimSuffix(joined, `\`) + " " + strings.TrimSpace(f.lines[i])
		}
		first := start
		for first-1 > owned && hbaComment(f.lines[first-1]) && !isArgusLine(f.lines[first-1]) {
			first--
		}
		r, ok, err := tunnel.ParseHBARule(joined)
		if !ok && err == nil {
			continue
		}
		f.entries = append(f.entries, hbaEntry{first: first, start: start, end: i, text: strings.TrimSpace(joined), rule: r, err: err})
		owned = i
	}
	return f
}

// rebuild is the file with its entries replaced by items, in order. Lines
// that are no entry's (blank lines, loose comments, Argus's lines) stay where
// they are; each entry slot takes the next item, and items left over follow
// the last slot, so they stay above Argus's lines.
func (f hbaFile) rebuild(items []tunnel.PGHBAItem) string {
	byLine := map[int]hbaEntry{}
	for _, e := range f.entries {
		byLine[e.start+1] = e
	}
	emit := func(out []string, it tunnel.PGHBAItem) []string {
		e, ok := byLine[it.From]
		if !ok {
			return append(out, it.Text)
		}
		out = append(out, f.lines[e.first:e.start]...)
		if hbaSame(e.text, it.Text) {
			return append(out, f.lines[e.start:e.end+1]...)
		}
		return append(out, it.Text)
	}
	var out []string
	slot := 0
	i := 0
	for i < len(f.lines) {
		if slot < len(f.entries) && i == f.entries[slot].first {
			if slot < len(items) {
				out = emit(out, items[slot])
			}
			if slot == len(f.entries)-1 {
				for _, it := range items[min(len(items), len(f.entries)):] {
					out = emit(out, it)
				}
			}
			i = f.entries[slot].end + 1
			slot++
			continue
		}
		out = append(out, f.lines[i])
		i++
	}
	if len(f.entries) == 0 && len(items) > 0 {
		at := len(out)
		for j, l := range out {
			if isArgusLine(l) {
				at = j
				for at > 0 && strings.TrimSpace(out[at-1]) == "" {
					at--
				}
				break
			}
		}
		var add []string
		for _, it := range items {
			add = emit(add, it)
		}
		out = append(out[:at], append(add, out[at:]...)...)
	}
	return strings.Join(out, "\n") + "\n"
}

// hbaSame says two entries read the same, whatever their spacing or
// comment.
func hbaSame(a, b string) bool {
	fa, _, ea := hbaFields(a)
	fb, _, eb := hbaFields(b)
	return ea == nil && eb == nil && strings.Join(fa, " ") == strings.Join(fb, " ")
}

func hbaFields(s string) ([]string, string, error) {
	r, ok, err := tunnel.ParseHBARule(s)
	if err != nil || !ok {
		return nil, "", errors.New("not a rule")
	}
	f := []string{r.Type, r.Database, r.User, r.Address, r.Mask, r.Method, r.Target}
	f = append(f, r.Options...)
	return f, "", nil
}

func hbaHash(text string) string {
	h := sha256.Sum256([]byte(text))
	return hex.EncodeToString(h[:])
}

// hbaConn is one way of signing in, to judge against the rules.
type hbaConn struct {
	local    bool
	addr     netip.Addr
	db, user string
	ssl      bool
}

// tri is yes, no or cannot tell.
type tri int

const (
	triNo tri = iota
	triYes
	triMaybe
)

func triAnd(a, b tri) tri {
	if a == triNo || b == triNo {
		return triNo
	}
	if a == triMaybe || b == triMaybe {
		return triMaybe
	}
	return triYes
}

// hbaMember says whether user is a member of group: yes, no, or cannot tell.
type hbaMember func(user, group string) tri

func hbaUnquote(s string) (string, bool) {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1], true
	}
	return s, false
}

func hbaMatchDB(field string, c hbaConn, member hbaMember) tri {
	out := triNo
	for _, d := range tunnel.HBASplitList(field) {
		name, quoted := hbaUnquote(d)
		var m tri
		switch {
		case quoted:
			m = boolTri(name == c.db)
		case d == "all":
			m = triYes
		case d == "sameuser":
			m = boolTri(c.db == c.user)
		case d == "samerole", d == "samegroup":
			m = member(c.user, c.db)
		case d == "replication":
			m = triNo
		case strings.HasPrefix(d, "@"), strings.HasPrefix(d, "/"):
			m = triMaybe
		default:
			m = boolTri(d == c.db)
		}
		out = triOr(out, m)
	}
	return out
}

func hbaMatchUser(field string, c hbaConn, member hbaMember) tri {
	out := triNo
	for _, u := range tunnel.HBASplitList(field) {
		name, quoted := hbaUnquote(u)
		var m tri
		switch {
		case quoted:
			m = boolTri(name == c.user)
		case u == "all":
			m = triYes
		case strings.HasPrefix(u, "+"):
			g, _ := hbaUnquote(u[1:])
			m = member(c.user, g)
		case strings.HasPrefix(u, "@"), strings.HasPrefix(u, "/"):
			m = triMaybe
		default:
			m = boolTri(u == c.user)
		}
		out = triOr(out, m)
	}
	return out
}

func triOr(a, b tri) tri {
	if a == triYes || b == triYes {
		return triYes
	}
	if a == triMaybe || b == triMaybe {
		return triMaybe
	}
	return triNo
}

func boolTri(b bool) tri {
	if b {
		return triYes
	}
	return triNo
}

func hbaMatchType(t string, c hbaConn) tri {
	switch t {
	case "local":
		return boolTri(c.local)
	case "host", "hostnogssenc":
		return boolTri(!c.local)
	case "hostssl":
		if c.local || !c.ssl {
			return triNo
		}
		return triMaybe
	case "hostnossl":
		if c.local {
			return triNo
		}
		if !c.ssl {
			return triYes
		}
		return triMaybe
	}
	return triNo
}

func hbaMatchAddr(r tunnel.HBARule, c hbaConn) tri {
	if c.local {
		return triYes
	}
	switch r.Address {
	case "all":
		return triYes
	case "samehost", "samenet":
		return boolTri(c.addr.IsLoopback())
	}
	if p, ok := r.HBAPrefix(); ok {
		a := c.addr
		if p.Addr().Is4() && a.Is4In6() {
			a = a.Unmap()
		}
		return boolTri(p.Contains(a))
	}
	// A host name: what it resolves to on the server is not judged here.
	return triMaybe
}

// hbaDecide is the line Postgres would use for c, top down: its method,
// or known false when a line Argus cannot judge comes first.
func hbaDecide(entries []hbaEntry, c hbaConn, member hbaMember) PGHBASignIn {
	for _, e := range entries {
		if e.err != nil {
			continue
		}
		if tunnel.HBAIncludes[e.rule.Type] {
			return PGHBASignIn{Line: e.start + 1, Known: false}
		}
		m := hbaMatchType(e.rule.Type, c)
		m = triAnd(m, hbaMatchAddr(e.rule, c))
		m = triAnd(m, hbaMatchDB(e.rule.Database, c, member))
		m = triAnd(m, hbaMatchUser(e.rule.User, c, member))
		switch m {
		case triYes:
			return PGHBASignIn{Line: e.start + 1, Method: e.rule.Method, Known: true}
		case triMaybe:
			return PGHBASignIn{Line: e.start + 1, Method: e.rule.Method, Known: false}
		}
	}
	return PGHBASignIn{Known: true}
}

// hbaArgusPaths are how Argus signs in to this database: the helper, and a
// person's session.
type hbaArgusPaths struct {
	admin    *hbaConn
	sessions []hbaConn
}

func hbaPaths(req PGAdminRequest, ssl bool) hbaArgusPaths {
	var p hbaArgusPaths
	user := req.AdminUser
	if user == "" {
		user = "postgres"
	}
	switch {
	case strings.HasPrefix(req.Socket, "/"):
		p.admin = &hbaConn{local: true, db: req.Database, user: user}
	case req.Socket == "127.0.0.1", req.Socket == "localhost":
		p.admin = &hbaConn{addr: netip.MustParseAddr("127.0.0.1"), db: req.Database, user: user, ssl: false}
	case req.Socket == "::1":
		p.admin = &hbaConn{addr: netip.IPv6Loopback(), db: req.Database, user: user, ssl: false}
	}
	if tunnel.ValidPersonalRole(req.Role) {
		p.sessions = []hbaConn{
			{local: true, db: req.Database, user: req.Role},
			{addr: netip.MustParseAddr("127.0.0.1"), db: req.Database, user: req.Role, ssl: ssl},
		}
	}
	return p
}

// adminOK: the helper signs in with no password, by its account's name.
func adminOK(c hbaConn, v PGHBASignIn) bool {
	if c.local {
		return v.Method == "peer" || v.Method == "trust" || v.Method == "ident"
	}
	return v.Method == "trust"
}

// sessionOK: a person's session signs in with a password.
func sessionOK(v PGHBASignIn) bool {
	return tunnel.HBAPasswordMethods[v.Method] || v.Method == "trust"
}

func (p hbaArgusPaths) judge(entries []hbaEntry, member hbaMember) (admin, session *PGHBASignIn) {
	if p.admin != nil {
		v := hbaDecide(entries, *p.admin, member)
		v.OK = !v.Known || adminOK(*p.admin, v)
		v.What = "Argus's administration, as " + p.admin.user + hbaVia(*p.admin)
		admin = &v
	}
	if len(p.sessions) > 0 {
		var best *PGHBASignIn
		for _, c := range p.sessions {
			v := hbaDecide(entries, c, member)
			v.OK = !v.Known || sessionOK(v)
			v.What = "people's sessions, as their own role" + hbaVia(c)
			if best == nil || v.OK && !best.OK || v.OK && best.OK && v.Known && !best.Known {
				vv := v
				best = &vv
			}
		}
		session = best
	}
	return admin, session
}

func hbaVia(c hbaConn) string {
	if c.local {
		return " through the server's socket"
	}
	return " from " + c.addr.String()
}

// hbaLockout says why the change from old to new would stop Argus signing
// in, or "" when it would not. Only a way that works now and certainly
// would not afterwards counts.
func hbaLockout(p hbaArgusPaths, old, next []hbaEntry, member hbaMember) string {
	oa, osess := p.judge(old, member)
	na, ns := p.judge(next, member)
	why := func(v *PGHBASignIn) string {
		switch {
		case v.Line == 0:
			return "no rule would match it"
		case v.Method == "reject":
			return "the rule at line " + strconv.Itoa(v.Line) + " would reject it"
		}
		return "the rule at line " + strconv.Itoa(v.Line) + " would ask for " + v.Method
	}
	if oa != nil && oa.OK && !na.OK {
		return "Argus signs in as " + p.admin.user + hbaVia(*p.admin) + " with no password to make every change, and " +
			why(na) + ". Keep a " + map[bool]string{true: "local … peer", false: "host … trust"}[p.admin.local] +
			" rule for " + p.admin.user + " above anything that would match it first"
	}
	if osess != nil && osess.OK && !ns.OK {
		return "people's sessions sign in to " + p.sessions[0].db + " as their own role with a password, through the socket or from 127.0.0.1, and " +
			why(ns) + ". Keep a rule that asks those a password (scram-sha-256) above anything that would match them first"
	}
	return ""
}

// hbaMembers answers membership from the server, by name.
func hbaMembers(ctx context.Context, conn *caduceus.Conn) hbaMember {
	return func(user, group string) tri {
		r := pgRead(ctx, conn, "SELECT pg_has_role($1::text::name, $2::text::name, 'MEMBER')::text", [][]byte{[]byte(user), []byte(group)})
		if r.Err != nil || len(r.Rows) != 1 {
			return triMaybe
		}
		return boolTri(string(r.Rows[0][0]) == "true")
	}
}

// hbaRead reads the file, its hash and what Postgres says of its lines.
func hbaRead(ctx context.Context, conn *caduceus.Conn, req PGAdminRequest) (PGHBAView, hbaFile, string, error) {
	var v PGHBAView
	var err error
	q := func(sql string) string {
		if err != nil {
			return ""
		}
		var s string
		s, err = showText(ctx, conn, sql)
		return s
	}
	v.File = q("SHOW hba_file")
	v.Version = q("SHOW server_version")
	v.SSL = q("SHOW ssl") == "on"
	enc := q("SHOW password_encryption")
	if err != nil {
		return v, hbaFile{}, "", err
	}
	v.Method = "scram-sha-256"
	if enc != "scram-sha-256" {
		v.Method = "md5"
	}
	b, rerr := os.ReadFile(v.File)
	if rerr != nil {
		return v, hbaFile{}, "", fmt.Errorf("could not read %s: %w", v.File, rerr)
	}
	if len(b) > 1<<20 {
		return v, hbaFile{}, "", fmt.Errorf("%s is larger than 1 MiB; Argus does not edit it", v.File)
	}
	text := string(b)
	v.Base = hbaHash(text)
	f := parseHBAFile(text)
	errs := map[int]string{}
	if r := pgRead(ctx, conn, "SELECT line_number::text, error FROM pg_hba_file_rules WHERE error IS NOT NULL", nil); r.Err == nil {
		for _, row := range r.Rows {
			n, _ := strconv.Atoi(string(row[0]))
			errs[n] = string(row[1])
		}
	}
	if r := pgRead(ctx, conn, "SELECT count(*)::text FROM pg_hba_file_rules WHERE error IS NULL", nil); r.Err == nil && len(r.Rows) == 1 {
		v.Loaded, _ = strconv.Atoi(string(r.Rows[0][0]))
	}
	for _, e := range f.entries {
		pe := PGHBAEntry{Line: e.start + 1, Text: e.text, Comment: e.comment(f.lines), Rule: e.rule}
		if e.err != nil {
			pe.Error = e.err.Error()
		}
		for l := e.start; l <= e.end; l++ {
			if m, ok := errs[l+1]; ok {
				pe.Error = m
				delete(errs, l+1)
			}
		}
		v.Entries = append(v.Entries, pe)
	}
	for _, l := range f.lines {
		if isArgusLine(l) {
			if _, ok, _ := tunnel.ParseHBARule(strings.TrimSuffix(strings.TrimSpace(l), tunnel.PGHBAMarker)); ok {
				v.Argus = append(v.Argus, strings.Join(strings.Fields(l), " "))
			}
		}
	}
	for n, m := range errs {
		v.Errors = append(v.Errors, "line "+strconv.Itoa(n)+": "+m)
	}
	v.Admin, v.Session = hbaPaths(req, v.SSL).judge(f.entries, hbaMembers(ctx, conn))
	if _, err := os.Stat(v.File + hbaPreviousSuffix); err == nil {
		v.Backup = v.File + hbaPreviousSuffix
	}
	return v, f, text, nil
}

const hbaPreviousSuffix = ".argus-previous"

// adminDialKey carries how the helper signed in, so it can sign in again
// after a reload to prove the way is still open.
type adminDialKey struct{}

func withAdminDial(ctx context.Context, dial func(context.Context) error) context.Context {
	return context.WithValue(ctx, adminDialKey{}, dial)
}

func adminDial(ctx context.Context) func(context.Context) error {
	d, _ := ctx.Value(adminDialKey{}).(func(context.Context) error)
	return d
}

// writeHBALike replaces path with text, with info's mode and owner, by rename.
func writeHBALike(path, text string, info os.FileInfo) error {
	tmp := path + ".argus-new"
	if err := os.WriteFile(tmp, []byte(text), info.Mode().Perm()); err != nil {
		return err
	}
	if err := chownLike(tmp, info); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// pgHBAHelper answers hba and hba.set in the helper.
func pgHBAHelper(ctx context.Context, conn *caduceus.Conn, req PGAdminRequest) PGAdminResult {
	op := req.Admin
	if op.Kind == tunnel.AdminHBASet {
		if err := tunnel.ValidatePGHBA(op); err != nil {
			return PGAdminResult{Error: err.Error()}
		}
		if op.Preview {
			return PGAdminResult{OK: true, SQL: tunnel.PGHBAText(*op)}
		}
		v, err := pgHBASet(ctx, conn, req)
		if err != nil {
			return PGAdminResult{Error: err.Error(), SQL: tunnel.PGHBAText(*op)}
		}
		b, _ := json.Marshal(v)
		return PGAdminResult{OK: true, Data: b}
	}
	v, _, _, err := hbaRead(ctx, conn, req)
	if err != nil {
		return PGAdminResult{Error: err.Error()}
	}
	b, _ := json.Marshal(v)
	return PGAdminResult{OK: true, Data: b}
}

// pgHBASet writes the new order of rules and reloads, or leaves the file as
// it was and says why.
func pgHBASet(ctx context.Context, conn *caduceus.Conn, req PGAdminRequest) (PGHBAView, error) {
	ch := req.Admin.HBA
	v, f, old, err := hbaRead(ctx, conn, req)
	if err != nil {
		return v, err
	}
	if v.Base != ch.Base {
		return v, fmt.Errorf("%s changed since it was read, on the server or by another change; read it again and make the change there", v.File)
	}
	for _, it := range ch.Rules {
		if it.From > 0 && !f.has(it.From) {
			return v, fmt.Errorf("line %d of %s is not a rule; read it again", it.From, v.File)
		}
	}
	next := f.rebuild(ch.Rules)
	if next == old {
		return v, nil
	}
	nf := parseHBAFile(next)
	for _, e := range nf.entries {
		if e.err != nil {
			return v, fmt.Errorf("line %d: %v", e.start+1, e.err)
		}
	}
	if why := hbaLockout(hbaPaths(req, v.SSL), f.entries, nf.entries, hbaMembers(ctx, conn)); why != "" {
		return v, errors.New("this would stop Argus signing in to Postgres: " + why + "; nothing was changed")
	}
	info, err := os.Stat(v.File)
	if err != nil {
		return v, err
	}
	if err := writeHBALike(v.File+hbaPreviousSuffix, old, info); err != nil {
		return v, fmt.Errorf("could not keep a copy of %s before changing it: %w", v.File, err)
	}
	if err := writeHBALike(v.File, next, info); err != nil {
		return v, fmt.Errorf("could not write %s: %w", v.File, err)
	}
	putBack := func() error { return writeHBALike(v.File, old, info) }
	// pg_hba_file_rules reads the file as it is on disk: a line Postgres
	// would not load puts the old file back before anything reloads.
	errs, err := hbaFileErrors(ctx, conn, next)
	if err != nil || len(errs) > 0 {
		_ = putBack()
		if err != nil {
			return v, fmt.Errorf("could not check %s: %w; it was put back as it was", v.File, err)
		}
		return v, fmt.Errorf("Postgres would not load %s (%s); it was put back as it was", v.File, strings.Join(errs, "; "))
	}
	if _, err := pgExec(ctx, conn, "SELECT pg_reload_conf()"); err != nil {
		_ = putBack()
		return v, fmt.Errorf("Postgres did not reload: %w; %s was put back as it was", err, v.File)
	}
	// The reload is a signal; the postmaster reads the file in a moment.
	time.Sleep(hbaReloadWait)
	if dial := adminDial(ctx); dial != nil {
		dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		derr := dial(dctx)
		cancel()
		if derr != nil {
			perr := putBack()
			_, rerr := pgExec(ctx, conn, "SELECT pg_reload_conf()")
			if perr != nil || rerr != nil {
				return v, fmt.Errorf("after the reload Argus could not sign in to Postgres again (%v), and putting %s back failed (%v); "+
					"the file as it was is %s, copy it back on the server and reload", derr, v.File, errors.Join(perr, rerr), v.File+hbaPreviousSuffix)
			}
			time.Sleep(hbaReloadWait)
			return v, fmt.Errorf("after the reload Argus could not sign in to Postgres again (%v), so %s was put back as it was and Postgres reloaded", derr, v.File)
		}
	}
	after, _, _, err := hbaRead(ctx, conn, req)
	if err != nil {
		return v, err
	}
	after.Changed = true
	return after, nil
}

// hbaReloadWait is how long a reload is given to be read; a variable for
// tests.
var hbaReloadWait = 300 * time.Millisecond

func (f hbaFile) has(line int) bool {
	for _, e := range f.entries {
		if e.start+1 == line {
			return true
		}
	}
	return false
}

// hbaFileErrors are Postgres's complaints about the file on disk, which is
// text, each with the line it is about.
func hbaFileErrors(ctx context.Context, conn *caduceus.Conn, text string) ([]string, error) {
	lines := strings.Split(text, "\n")
	r := pgRead(ctx, conn, "SELECT line_number::text, error FROM pg_hba_file_rules WHERE error IS NOT NULL", nil)
	if r.Err != nil {
		return nil, r.Err
	}
	var out []string
	for _, row := range r.Rows {
		n, _ := strconv.Atoi(string(row[0]))
		l := ""
		if n > 0 && n <= len(lines) {
			l = " (" + strings.Join(strings.Fields(lines[n-1]), " ") + ")"
		}
		out = append(out, "line "+string(row[0])+l+": "+string(row[1]))
	}
	return out, nil
}
