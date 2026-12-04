package tunnel

import (
	"errors"
	"strings"
)

/*
The hostname service: changing a Linux server's own hostname from the
console, the way an administrator would at its shell.

	argus-control ──"hostname" stream──▶ agent

One stream per question, like logons. After the header and the answer the
agent sends one 'z' HostnameResult (JSON) and closes. "plan" changes
nothing and says what "set" would do; "set" does it: the static and
running hostname (hostnamectl, or /etc/hostname and sethostname(2) where
hostnamed is not running), the lines in /etc/hosts that name the old name,
and, where cloud-init is installed, a drop-in so it does not put the old
name back on the next boot.

The agent keeps the name it was enrolled under whatever the machine is
called: its credential, its tunnel and every grant it accepts are under
that name, so a rename never cuts the server off from its own agent. The
control plane then renames the server in Argus the way an edit does, with
the agent's name kept beside it. An old agent refuses the service as
unknown, which the console turns into "update the agent".
*/

// HostnameService is the tunnel service name.
const HostnameService = "hostname"

// FrameHostnameResult carries the one HostnameResult.
const FrameHostnameResult byte = 'z'

// Hostname questions.
const (
	HostnamePlan = "plan"
	HostnameSet  = "set"
)

// MaxHostname is the longest name the Linux kernel holds (HOST_NAME_MAX).
// hostnamectl refuses a longer static name too.
const MaxHostname = 64

// GrantHostname is what a hostname grant may ask; nil on every other grant.
type GrantHostname struct {
	Op string `json:"op"`
	// Name is the new hostname, lower case: a short name or a full one.
	Name string `json:"name"`
	// Expect is the hostname the console showed when the person pressed
	// Change. The agent refuses a set when the server is called something
	// else by then, so two administrators renaming one server at once, or
	// someone renaming it at its shell meanwhile, do not overwrite each other.
	Expect string `json:"expect,omitempty"`
}

// Validate refuses a question no console asks.
func (q GrantHostname) Validate() error {
	switch q.Op {
	case HostnamePlan, HostnameSet:
	default:
		return errors.New("unknown hostname question")
	}
	if err := ValidHostname(q.Name); err != nil {
		return err
	}
	if q.Op == HostnameSet && q.Expect == "" {
		return errors.New("say which hostname the server has now, as the plan showed it")
	}
	if len(q.Expect) > 255 {
		return errors.New("the current hostname is too long to be one")
	}
	return nil
}

// ValidHostname says why name cannot be a server's hostname, or nil. A DNS
// name in lower case: labels of letters, digits and hyphens, each 1 to 63
// long and not starting or ending with a hyphen, at most MaxHostname in all.
// Upper case is refused rather than folded, so what the console shows is
// what the server is called.
func ValidHostname(name string) error {
	switch {
	case name == "":
		return errors.New("type the new hostname")
	case len(name) > MaxHostname:
		return errors.New("a hostname is at most 64 characters, the longest Linux keeps")
	case name != strings.ToLower(name):
		return errors.New("use lower case: hostnames are not case-sensitive, and Linux keeps the case it is given")
	case strings.HasPrefix(name, "localhost"):
		return errors.New("localhost names the machine itself on every server; pick another name")
	}
	labels := strings.Split(name, ".")
	for _, l := range labels {
		if err := validLabel(l); err != nil {
			return err
		}
	}
	if allDigits(labels[len(labels)-1]) {
		return errors.New("a hostname cannot end in a number-only part, which reads as an IP address")
	}
	return nil
}

func validLabel(l string) error {
	switch {
	case l == "":
		return errors.New("a hostname has no empty parts: no leading, trailing or double dots")
	case len(l) > 63:
		return errors.New("each part of a hostname between dots is at most 63 characters")
	case l[0] == '-' || l[len(l)-1] == '-':
		return errors.New("a part of a hostname cannot start or end with a hyphen")
	}
	for _, r := range l {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return errors.New("a hostname has only letters a to z, digits, hyphens and dots")
		}
	}
	return nil
}

func allDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// ShortHostname is name up to its first dot.
func ShortHostname(name string) string {
	short, _, _ := strings.Cut(name, ".")
	return short
}

// HostsLine is one line of /etc/hosts that a change rewrites or adds.
type HostsLine struct {
	// Before is the line as it is; empty for a line the change adds.
	Before string `json:"before,omitempty"`
	After  string `json:"after"`
}

// HostnameResult is what the agent found, and what it did or would do.
type HostnameResult struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	// Before is the server's hostname before the change: its static name,
	// or its running one when it has none.
	Before string `json:"before,omitempty"`
	// After is the running hostname once a set has run; empty for a plan.
	After string `json:"after,omitempty"`
	// Tool is how the name is set: "hostnamectl", or "/etc/hostname" where
	// hostnamed is not there to ask.
	Tool string `json:"tool,omitempty"`
	// Hosts are the /etc/hosts lines that change.
	Hosts []HostsLine `json:"hosts,omitempty"`
	// CloudInit is the drop-in written so cloud-init keeps the new name
	// across reboots; empty when cloud-init is not installed.
	CloudInit string `json:"cloudInit,omitempty"`
	// Warning is a part that did not take on a server that was renamed:
	// the next boot may undo it.
	Warning string `json:"warning,omitempty"`
	// Commands are what a person would type to make the same change, in
	// order, for the console to show and the audit entry to keep.
	Commands []string `json:"commands,omitempty"`
}
