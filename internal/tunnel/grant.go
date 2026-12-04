package tunnel

import (
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

/*
Session grants.

The control plane decides whether a session may open; the agent opens it. A
grant is that decision, signed, so the agent can check it for itself before it
starts anything as anyone: whoever can put bytes on a tunnel stream -- a proxy
terminating TLS on the HTTPS fallback, or a bug in the relay -- still cannot
open a shell without the control plane's signature.

Ed25519, not the HMAC the console's tickets use, because the agent must be able
to verify without being able to sign. The key is derived from the control
plane's signing secret, so every replica holds the same one and an existing
configuration needs nothing new.
*/

// GrantKeyHeader carries the control plane's grant key on the upgrade
// response, base64. The QUIC hello's answer carries it in Answer.GrantKey.
const GrantKeyHeader = "Argus-Tunnel-Grant-Key"

// GrantTTL is how long a grant may be presented. Long enough for a slow
// path, short enough that a grant captured off the wire is useless.
const GrantTTL = 60 * time.Second

// maxGrantAhead bounds how far in the future a grant's expiry may be, by
// the agent's clock. A grant valid for longer than the control plane ever
// issues is not one it issued.
const maxGrantAhead = GrantTTL + 2*time.Minute

// Grant is the control plane's permission to open one session.
type Grant struct {
	ID string `json:"jti"`
	// Email is the person the session is for. The agent records it as the
	// actor: the local account is only who the shell runs as.
	Email     string `json:"email"`
	Host      string `json:"host"`
	Principal string `json:"principal"`
	// ClientAddr is the browser's address as the control plane saw it.
	ClientAddr string    `json:"client_addr,omitempty"`
	ExpiresAt  time.Time `json:"exp"`
	// Service is what the grant opens: "terminal" or "files". Empty is a
	// terminal, which is all a grant could open before files existed, so a
	// files grant cannot be spent on a shell nor a terminal grant on files.
	Service string `json:"svc,omitempty"`
	// DB is the database a postgres grant opens; nil for every other service.
	DB *GrantDB `json:"db,omitempty"`
	// Backup is the job a backup grant allows; nil for every other service.
	Backup *GrantBackup `json:"backup,omitempty"`
	// Discover is what a discover grant may list; nil for every other service.
	Discover *GrantDiscover `json:"discover,omitempty"`
	// Create is what a create grant may make; nil for every other service.
	Create *GrantCreate `json:"create,omitempty"`
	// Software is what a software grant may ask; nil for every other
	// service.
	Software *GrantSoftware `json:"software,omitempty"`
	// Reach is the connection a reach check may make; nil for every other
	// service.
	Reach *GrantReach `json:"reach,omitempty"`
	// Site is the website a website check may fetch; nil for every other
	// service.
	Site *GrantSite `json:"site,omitempty"`
	// Check is the Monitoring attempt a checkrun grant allows; nil for every
	// other service.
	Check *GrantCheck `json:"check,omitempty"`
	// Logons is what a logons grant may ask; nil for every other service.
	Logons *GrantLogons `json:"logons,omitempty"`
	// DBProxy is the database proxy operation a dbproxy grant allows; nil
	// for every other service.
	DBProxy *DBProxyOp `json:"dbproxy,omitempty"`
	// Hostname is what a hostname grant may ask; nil for every other
	// service.
	Hostname *GrantHostname `json:"hostname,omitempty"`
	// Ask is who must be asked or told at a workstation before a terminal,
	// desktop or screen opens; nil opens without asking anyone.
	Ask *GrantAsk `json:"ask,omitempty"`
	// Session is the recording a watch grant may view; empty for every other
	// service.
	Session string `json:"sid,omitempty"`
}

// ForService reports whether g may open svc.
func (g Grant) ForService(svc string) bool {
	if g.Service == "" {
		return svc == "terminal"
	}
	return g.Service == svc
}

// GrantKeyFromSecret derives the grant signing key from the control plane's
// signing secret.
func GrantKeyFromSecret(secret string) (ed25519.PrivateKey, error) {
	if len(secret) < 32 {
		return nil, errors.New("tunnel: signing secret is too short to derive a grant key")
	}
	seed, err := hkdf.Key(sha256.New, []byte(secret), nil, "argus tunnel grant v1",
		ed25519.SeedSize)
	if err != nil {
		return nil, err
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// NewGrant fills in an id and an expiry.
func NewGrant(email, host, principal, clientAddr string) Grant {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return Grant{ID: base64.RawURLEncoding.EncodeToString(b), Email: email,
		Host: host, Principal: principal, ClientAddr: clientAddr,
		ExpiresAt: time.Now().UTC().Add(GrantTTL)}
}

// SignGrant encodes g as payload.signature.
func SignGrant(key ed25519.PrivateKey, g Grant) (string, error) {
	payload, err := json.Marshal(g)
	if err != nil {
		return "", err
	}
	body := base64.RawURLEncoding.EncodeToString(payload)
	sig := ed25519.Sign(key, []byte(body))
	return body + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// ErrGrant is a grant the agent will not honour, with why.
type ErrGrant struct{ Reason string }

func (e ErrGrant) Error() string { return "grant refused: " + e.Reason }

// GrantVerifier checks grants on the agent, once each.
type GrantVerifier struct {
	// Host is this agent's own name; a grant for another host is refused.
	Host string
	now  func() time.Time

	mu   sync.Mutex
	used map[string]time.Time
}

// maxUsedGrants bounds the replay set. Only signed grants reach it, so the
// control plane is the only party that can fill it, and an entry leaves
// when its grant expires.
const maxUsedGrants = 4096

// Verify checks the signature against key, the host, the expiry, and that
// this grant has not been presented before, and spends it.
func (v *GrantVerifier) Verify(key ed25519.PublicKey, token string) (Grant, error) {
	if len(key) != ed25519.PublicKeySize {
		return Grant{}, ErrGrant{"this agent does not know the control plane's grant key"}
	}
	body, sig, ok := strings.Cut(token, ".")
	if !ok {
		return Grant{}, ErrGrant{"malformed"}
	}
	rawSig, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !ed25519.Verify(key, []byte(body), rawSig) {
		return Grant{}, ErrGrant{"the signature is not the control plane's"}
	}
	payload, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return Grant{}, ErrGrant{"malformed"}
	}
	var g Grant
	if err := json.Unmarshal(payload, &g); err != nil || g.ID == "" {
		return Grant{}, ErrGrant{"malformed"}
	}
	now := time.Now()
	if v.now != nil {
		now = v.now()
	}
	if !strings.EqualFold(g.Host, v.Host) {
		return Grant{}, ErrGrant{fmt.Sprintf("it is for %s, and this host is %s", g.Host, v.Host)}
	}
	if !now.Before(g.ExpiresAt) {
		return Grant{}, ErrGrant{"it has expired; check this host's clock if this repeats"}
	}
	if g.ExpiresAt.Sub(now) > maxGrantAhead {
		return Grant{}, ErrGrant{"its expiry is too far ahead; check this host's clock"}
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	if v.used == nil {
		v.used = map[string]time.Time{}
	}
	if _, seen := v.used[g.ID]; seen {
		return Grant{}, ErrGrant{"it has already been used"}
	}
	if len(v.used) >= maxUsedGrants {
		for id, exp := range v.used {
			if !now.Before(exp) {
				delete(v.used, id)
			}
		}
		if len(v.used) >= maxUsedGrants {
			// Full of live grants: refusing is safe, forgetting one is not.
			return Grant{}, ErrGrant{"too many sessions are opening at once"}
		}
	}
	v.used[g.ID] = g.ExpiresAt
	return g, nil
}

// EncodeGrantKey and DecodeGrantKey carry a public key in a header or a file.
func EncodeGrantKey(k ed25519.PublicKey) string { return base64.StdEncoding.EncodeToString(k) }

func DecodeGrantKey(s string) (ed25519.PublicKey, error) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("tunnel: not a grant key")
	}
	return ed25519.PublicKey(b), nil
}

// DeriveGrantKey is the grant key for one organization, derived from the
// control plane's key and the organization's id.
//
// An agent pins the public half of the key it was first shown, which is the
// key of the organization it enrolled into. A grant signed with another
// organization's key is a forgery to it, so a stream that somehow reached the
// wrong organization's agent would open nothing.
func DeriveGrantKey(root ed25519.PrivateKey, tenantID string) ed25519.PrivateKey {
	seed, err := hkdf.Key(sha256.New, root.Seed(), []byte(tenantID), "argus tunnel grant tenant v1",
		ed25519.SeedSize)
	if err != nil {
		// hkdf.Key fails only on a length it cannot produce; SeedSize is fixed.
		panic(err)
	}
	return ed25519.NewKeyFromSeed(seed)
}
