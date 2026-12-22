package tunnel

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

/*
pg_hba.conf, rule by rule. The Network panel writes only Argus's own lines
(pgnetwork.go); Sign-in rules edits the server's own: view, add, change,
reorder and remove them, then reload Postgres.

A change is the whole ordered list of rules the file is to hold, with the
hash of the file it was made from (Base): a file someone changed in the
meantime is refused, never merged. The approval text is that list, so an
approver approves exactly the rules the file will hold, in order.

Argus's own lines (ending "# argus") are not in the list and stay as they
are; the Network panel owns them. include directives are entries too, kept
as written, since moving one changes which rules come first.
*/

const (
	// AdminHBA reads pg_hba.conf as rules; AdminHBASet writes it and reloads.
	AdminHBA    = "hba"
	AdminHBASet = "hba.set"
)

const (
	// MaxHBARules bounds how many rules one change may write.
	MaxHBARules = 400
	// MaxHBARuleText bounds one rule's text.
	MaxHBARuleText = 400
	// maxHBAChangeText keeps a change inside the helper's 64 KiB request.
	maxHBAChangeText = 40 << 10
)

// PGHBAChange is a hba.set: the file's rules, in order, as they are to be.
type PGHBAChange struct {
	// Base is the sha256 of the file the change was made from, as hba
	// answered it.
	Base string `json:"base"`
	// Rules are the entries, first to last.
	Rules []PGHBAItem `json:"rules"`
}

// PGHBAItem is one entry of a change: its text, and the line it was read
// from (0 for a new one) so the comment above it moves with it.
type PGHBAItem struct {
	From int    `json:"from,omitempty"`
	Text string `json:"text"`
}

// HBARule is one pg_hba.conf entry, field by field as the file has them.
type HBARule struct {
	Type     string   `json:"type"`
	Database string   `json:"database,omitempty"`
	User     string   `json:"user,omitempty"`
	Address  string   `json:"address,omitempty"`
	Mask     string   `json:"mask,omitempty"`
	Method   string   `json:"method,omitempty"`
	Options  []string `json:"options,omitempty"`
	// Target is an include directive's file or directory.
	Target string `json:"target,omitempty"`
}

// HBAHostTypes are the entry types for connections over TCP.
var HBAHostTypes = map[string]bool{"host": true, "hostssl": true, "hostnossl": true, "hostgssenc": true, "hostnogssenc": true}

// HBAIncludes are the directives that read another file (Postgres 16+).
var HBAIncludes = map[string]bool{"include": true, "include_if_exists": true, "include_dir": true}

// HBAMethods are the authentication methods Postgres knows.
var HBAMethods = map[string]bool{
	"trust": true, "reject": true, "scram-sha-256": true, "md5": true, "password": true,
	"gss": true, "sspi": true, "ident": true, "peer": true, "ldap": true, "radius": true,
	"cert": true, "pam": true, "bsd": true, "oauth": true,
}

// HBAPasswordMethods ask for a password.
var HBAPasswordMethods = map[string]bool{"scram-sha-256": true, "md5": true, "password": true}

// hbaTokens splits an entry into fields: whitespace separates them, a
// double-quoted part keeps spaces and commas, and # outside quotes starts a
// comment. A quote is kept in the field, as Postgres needs it to tell
// "all" the role from all the keyword.
func hbaTokens(line string) (fields []string, comment string, err error) {
	var cur strings.Builder
	quoted, in := false, false
	flush := func() {
		if in {
			fields = append(fields, cur.String())
			cur.Reset()
			in = false
		}
	}
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == '"':
			quoted = !quoted
			cur.WriteByte(c)
			in = true
		case quoted:
			cur.WriteByte(c)
		case c == '#':
			flush()
			return fields, strings.TrimSpace(line[i+1:]), nil
		case c == ' ' || c == '\t' || c == '\r':
			flush()
		default:
			cur.WriteByte(c)
			in = true
		}
	}
	if quoted {
		return nil, "", errors.New("a quote is not closed")
	}
	flush()
	return fields, "", nil
}

var hbaOption = regexp.MustCompile(`^[a-z_]+=\S+$`)

// ParseHBARule reads one entry. A blank line or a comment is ok false with
// no error.
func ParseHBARule(line string) (r HBARule, ok bool, err error) {
	if strings.ContainsAny(line, "\n\x00") {
		return r, false, errors.New("a rule is one line")
	}
	f, _, err := hbaTokens(line)
	if err != nil {
		return r, false, err
	}
	if len(f) == 0 {
		return r, false, nil
	}
	r.Type = f[0]
	if HBAIncludes[r.Type] {
		if len(f) != 2 {
			return r, false, fmt.Errorf("%s takes one file", r.Type)
		}
		r.Target = f[1]
		return r, true, nil
	}
	local := r.Type == "local"
	if !local && !HBAHostTypes[r.Type] {
		return r, false, fmt.Errorf("%q is not a connection type: local, host, hostssl, hostnossl, hostgssenc or hostnogssenc", r.Type)
	}
	need := 4
	if !local {
		need = 5
	}
	if len(f) < need {
		if local {
			return r, false, errors.New("a local rule has a database, a user and a method")
		}
		return r, false, errors.New("a host rule has a database, a user, an address and a method")
	}
	r.Database, r.User = f[1], f[2]
	if err := hbaList(r.Database, "database"); err != nil {
		return r, false, err
	}
	if err := hbaList(r.User, "user"); err != nil {
		return r, false, err
	}
	rest := f[3:]
	if !local {
		r.Address = rest[0]
		rest = rest[1:]
		if _, err := netip.ParseAddr(r.Address); err == nil {
			if len(rest) < 2 {
				return r, false, fmt.Errorf("%s needs a mask after it, or write it as %s/32", r.Address, r.Address)
			}
			r.Mask = rest[0]
			rest = rest[1:]
		}
		if err := hbaAddress(r.Address, r.Mask); err != nil {
			return r, false, err
		}
	}
	r.Method = rest[0]
	if !HBAMethods[r.Method] {
		return r, false, fmt.Errorf("%q is not an authentication method Postgres knows", r.Method)
	}
	if !local && r.Method == "peer" {
		return r, false, errors.New("peer is only for local connections; ident is its TCP form")
	}
	for _, o := range rest[1:] {
		if !hbaOption.MatchString(o) {
			return r, false, fmt.Errorf("%q is not an option: options are name=value", o)
		}
	}
	r.Options = rest[1:]
	return r, true, nil
}

// hbaList checks a database or user field: comma-separated, none empty.
func hbaList(s, what string) error {
	for _, e := range HBASplitList(s) {
		if e == "" || e == `""` {
			return fmt.Errorf("the %s field has an empty name", what)
		}
	}
	return nil
}

// HBASplitList splits a comma list outside quotes.
func HBASplitList(s string) []string {
	var out []string
	var cur strings.Builder
	quoted := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '"' {
			quoted = !quoted
		}
		if c == ',' && !quoted {
			out = append(out, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteByte(c)
	}
	return append(out, cur.String())
}

var hbaHostname = regexp.MustCompile(`^\.?[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$`)

func hbaAddress(addr, mask string) error {
	switch addr {
	case "all", "samehost", "samenet":
		return nil
	}
	if mask != "" {
		m, err := netip.ParseAddr(mask)
		a, _ := netip.ParseAddr(addr)
		if err != nil || m.Is4() != a.Is4() || hbaMaskBits(m) < 0 {
			return fmt.Errorf("%s is not a netmask for %s", mask, addr)
		}
		return nil
	}
	if strings.Contains(addr, "/") {
		p, err := netip.ParsePrefix(addr)
		if err != nil {
			return fmt.Errorf("%s is not an address range", addr)
		}
		if p.Masked() != p {
			return fmt.Errorf("%s has bits set past its mask; the range is %s", addr, p.Masked())
		}
		return nil
	}
	if hbaHostname.MatchString(addr) && strings.ContainsAny(addr, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") {
		return nil
	}
	return fmt.Errorf("%q is not an address: an address range such as 10.0.0.0/8, all, samehost, samenet or a host name", addr)
}

// hbaMaskBits is a netmask's length, or -1 when its ones are not contiguous.
func hbaMaskBits(m netip.Addr) int {
	bits, done := 0, false
	for _, b := range m.AsSlice() {
		for i := 7; i >= 0; i-- {
			one := b>>uint(i)&1 == 1
			if one && done {
				return -1
			}
			if one {
				bits++
			} else {
				done = true
			}
		}
	}
	return bits
}

// HBAPrefix is a rule's address as a range, ok false for a keyword or a host
// name.
func (r HBARule) HBAPrefix() (netip.Prefix, bool) {
	if r.Mask != "" {
		a, err1 := netip.ParseAddr(r.Address)
		m, err2 := netip.ParseAddr(r.Mask)
		if err1 != nil || err2 != nil {
			return netip.Prefix{}, false
		}
		return netip.PrefixFrom(a, hbaMaskBits(m)), true
	}
	p, err := netip.ParsePrefix(r.Address)
	return p, err == nil
}

// OffServer says a rule can let in a machine other than this server.
func (r HBARule) OffServer() bool {
	if !HBAHostTypes[r.Type] {
		return false
	}
	switch r.Address {
	case "samehost", "localhost":
		return false
	}
	if p, ok := r.HBAPrefix(); ok {
		return !(p.Addr().IsLoopback() && p.Bits() >= 8)
	}
	return true
}

// Text is the rule as one pg_hba.conf line, in the columns the sample file
// uses.
func (r HBARule) Text() string {
	if HBAIncludes[r.Type] {
		return r.Type + " " + r.Target
	}
	pad := func(s string, n int) string {
		if len(s) >= n {
			return s + " "
		}
		return s + strings.Repeat(" ", n-len(s))
	}
	var b strings.Builder
	b.WriteString(pad(r.Type, 8))
	b.WriteString(pad(r.Database, 16))
	b.WriteString(pad(r.User, 16))
	if r.Type != "local" {
		addr := r.Address
		if r.Mask != "" {
			addr += " " + r.Mask
		}
		b.WriteString(pad(addr, 24))
	} else {
		b.WriteString(pad("", 24))
	}
	b.WriteString(r.Method)
	for _, o := range r.Options {
		b.WriteString(" " + o)
	}
	return strings.TrimRight(b.String(), " ")
}

// hbaCanon is a rule's fields joined by single spaces, comment dropped: what
// an approval names.
func hbaCanon(text string) string {
	f, _, err := hbaTokens(text)
	if err != nil {
		return strings.TrimSpace(text)
	}
	return strings.Join(f, " ")
}

var hbaBase = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidatePGHBA refuses a hba.set the agent would not write. Each rule must
// read as one, carry no newline, and not end as Argus's own lines do.
func ValidatePGHBA(op *PGAdminOp) error {
	c := op.HBA
	if c == nil {
		return errors.New("there are no rules to write")
	}
	if !hbaBase.MatchString(c.Base) {
		return errors.New("the change does not say which pg_hba.conf it was made from; read it again")
	}
	if len(c.Rules) > MaxHBARules {
		return fmt.Errorf("at most %d rules", MaxHBARules)
	}
	total := 0
	seen := map[int]bool{}
	for i := range c.Rules {
		it := &c.Rules[i]
		it.Text = strings.TrimSpace(it.Text)
		n := i + 1
		if len(it.Text) > MaxHBARuleText {
			return fmt.Errorf("rule %d is longer than %d characters", n, MaxHBARuleText)
		}
		total += len(it.Text) + 8
		if strings.HasSuffix(it.Text, PGHBAMarker) || strings.Contains(it.Text, PGHBAMarker+" ") {
			return fmt.Errorf("rule %d ends with %q, which marks the Network panel's lines; remove that comment", n, PGHBAMarker)
		}
		r, ok, err := ParseHBARule(it.Text)
		if err != nil {
			return fmt.Errorf("rule %d: %w", n, err)
		}
		if !ok {
			return fmt.Errorf("rule %d is empty", n)
		}
		if strings.ContainsAny(r.Target, "\x00") {
			return fmt.Errorf("rule %d names a file Argus will not write", n)
		}
		if it.From < 0 || it.From > 0 && seen[it.From] {
			return fmt.Errorf("rule %d says it came from line %d, which another rule came from", n, it.From)
		}
		if it.From > 0 {
			seen[it.From] = true
		}
	}
	if total > maxHBAChangeText {
		return errors.New("the rules are too long to write in one change")
	}
	return nil
}

// PGHBAText is a hba.set as the lines an approval is given for: the file it
// starts from, every rule as it will be, in order, and the reload.
func PGHBAText(op PGAdminOp) string {
	if op.HBA == nil {
		return ""
	}
	lines := []string{"PG_HBA FROM sha256:" + op.HBA.Base}
	for i, it := range op.HBA.Rules {
		lines = append(lines, "PG_HBA "+strconv.Itoa(i+1)+" "+hbaCanon(it.Text))
	}
	if len(op.HBA.Rules) == 0 {
		lines = append(lines, "PG_HBA NO RULES BUT ARGUS'S")
	}
	lines = append(lines, "RELOAD POSTGRES")
	return strings.Join(lines, "\n")
}

// PGHBAAlwaysApproval says a hba.set waits for a second person whatever the
// database's own rules: it lets a machine off this server in with no
// password.
func PGHBAAlwaysApproval(op *PGAdminOp) bool {
	if op == nil || op.Kind != AdminHBASet || op.Preview || op.HBA == nil {
		return false
	}
	return len(HBATrustOffServer(op.HBA.Rules)) > 0
}

// HBATrustOffServer are the rules that let a machine off this server sign
// in with no password.
func HBATrustOffServer(items []PGHBAItem) []string {
	var out []string
	for _, it := range items {
		r, ok, err := ParseHBARule(it.Text)
		if err == nil && ok && r.Method == "trust" && r.OffServer() {
			out = append(out, hbaCanon(it.Text))
		}
	}
	return out
}

// IsPGHBAText says an approval's text is a hba.set's.
func IsPGHBAText(text string) bool {
	return strings.HasPrefix(text, "PG_HBA FROM sha256:")
}

// PGHBATextTrustsOffServer says a hba.set's approval text holds a rule that
// lets a machine off the server in with no password: one that waits for
// approval on every database.
func PGHBATextTrustsOffServer(text string) bool {
	if !IsPGHBAText(text) {
		return false
	}
	for _, l := range strings.Split(text, "\n")[1:] {
		rest, ok := strings.CutPrefix(l, "PG_HBA ")
		if !ok {
			continue
		}
		_, rule, ok := strings.Cut(rest, " ")
		if !ok {
			continue
		}
		if len(HBATrustOffServer([]PGHBAItem{{Text: rule}})) > 0 {
			return true
		}
	}
	return false
}
