// Copyright (c) 2026 Gembit Soultan Shirazi <gembit.soultan@gmail.com>. All rights reserved.

package tunnel

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// PGPinning is a pool's session pinning, as pooling.setup and pooling.edit
// set it and pooling.list reports it. The zero value is the default: on, with
// the proxy's own cap of a quarter of the server connections.
//
// A client that runs a statement keeping session state (a session advisory
// lock, LISTEN, SET, a temporary table, a cursor WITH HOLD, PREPARE) is kept
// on its server connection until that state is gone, so that transaction
// pooling does not hand it to another client.
type PGPinning struct {
	// Off is transaction pooling only: no client is ever pinned.
	Off bool `json:"off,omitempty"`
	// MaxPinned caps the server connections pinned clients may hold; zero is
	// the proxy's default. Past it a statement that would pin is refused
	// with SQLSTATE 53300 before it runs.
	MaxPinned int `json:"maxPinned,omitempty"`
	// Always pins the clients a rule matches from their first statement.
	Always []PGSessionRule `json:"always,omitempty"`
}

// PGSessionRule matches clients by role and application_name. An empty field
// matches any; an ApplicationName ending in '*' matches by prefix.
type PGSessionRule struct {
	User            string `json:"user,omitempty"`
	ApplicationName string `json:"applicationName,omitempty"`
}

// PGPinnedClient is a client holding a server connection, as pooling.list
// reports it.
type PGPinnedClient struct {
	User            string   `json:"user"`
	ApplicationName string   `json:"applicationName,omitempty"`
	Address         string   `json:"address,omitempty"`
	Since           string   `json:"since"`
	Reasons         []string `json:"reasons"`
	BackendPID      uint32   `json:"backendPid,omitempty"`
	// OverCap says the pin was taken past MaxPinned, by a statement that had
	// already gone to the server when it was read.
	OverCap bool `json:"overCap,omitempty"`
}

// Session pinning limits.
const (
	PoolMaxSessionRules = 20
	poolRuleFieldMax    = 63
)

// Equal reports whether two settings are the same.
func (p PGPinning) Equal(o PGPinning) bool {
	return p.Off == o.Off && p.MaxPinned == o.MaxPinned && slices.Equal(p.Always, o.Always)
}

// Validate checks pinning against what a pool of maxConns can hold. A
// maxConns of zero skips the check against it.
func (p PGPinning) Validate(maxConns int) error {
	if p.MaxPinned < 0 || p.MaxPinned > PoolMaxConnsLimit {
		return fmt.Errorf("pinned connections must be between 0 (automatic) and %d", PoolMaxConnsLimit)
	}
	if maxConns > 1 && p.MaxPinned >= maxConns {
		return fmt.Errorf("pinned connections must be fewer than the %d server connections, so one is always left to share", maxConns)
	}
	if len(p.Always) > PoolMaxSessionRules {
		return fmt.Errorf("at most %d always-session rules", PoolMaxSessionRules)
	}
	for _, r := range p.Always {
		if err := r.validate(); err != nil {
			return err
		}
	}
	return nil
}

func (r PGSessionRule) validate() error {
	if r.User == "" && r.ApplicationName == "" {
		return errors.New("an always-session rule needs a role, an application_name or both")
	}
	if r.User != "" && !poolRole.MatchString(r.User) {
		return fmt.Errorf("always-session rule: %q is not a plain Postgres role name", r.User)
	}
	app := r.ApplicationName
	if len(app) > poolRuleFieldMax || strings.ContainsFunc(app, func(c rune) bool { return c < 0x20 || c == 0x7f }) {
		return fmt.Errorf("always-session rule: application_name %q must be at most %d printable characters", app, poolRuleFieldMax)
	}
	if strings.Contains(strings.TrimSuffix(app, "*"), "*") {
		return fmt.Errorf("always-session rule: application_name %q may have '*' only at the end", app)
	}
	return nil
}

// String is how a change records the setting.
func (p PGPinning) String() string {
	if p.Off {
		return "session pinning off"
	}
	s := "session pinning on"
	if p.MaxPinned > 0 {
		s += fmt.Sprintf(", up to %d pinned connections", p.MaxPinned)
	}
	if len(p.Always) > 0 {
		rules := make([]string, len(p.Always))
		for i, r := range p.Always {
			rules[i] = r.String()
		}
		s += ", always for " + strings.Join(rules, "; ")
	}
	return s
}

func (r PGSessionRule) String() string {
	switch {
	case r.User == "":
		return "application_name " + r.ApplicationName
	case r.ApplicationName == "":
		return "role " + r.User
	default:
		return "role " + r.User + " with application_name " + r.ApplicationName
	}
}
