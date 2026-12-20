package agent

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// SignedOrdersFile records that this agent has had a signed heartbeat reply
// from its control plane, and the issue time of the newest one it acted on.
// Once it exists, unsigned replies are refused: see OrderGate.
const SignedOrdersFile = "signed-orders.json"

// OrderGate decides which heartbeat replies an agent acts on.
//
// The upgrade has to work in both directions:
//
//   - An agent older than signed orders never reads the signature, which is a
//     response header, and acts on the reply as it always has.
//   - A control plane older than signed orders sends none. Until this agent
//     has seen a signature that verifies, it acts on an unsigned reply too,
//     or upgrading an agent before its control plane would leave it unable to
//     be told anything -- including to update again.
//
// The first verified reply is the switch: it is written to SignedOrdersFile,
// and from then on a reply that is unsigned, signed with another key, for
// another host, or older than the last one acted on changes nothing. A party
// on the link can therefore only matter to an agent that has never heard
// from a control plane that signs, and only until it first does.
//
// The key is the grant key the tunnel pinned (GrantKeyFile). An agent that
// has not pinned one yet -- its tunnel has never connected -- has nothing to
// check against and stays on unsigned replies until it has.
type OrderGate struct {
	StateDir string
	Host     string
	Now      func() time.Time

	// write keeps the state; nil is writePrivate. A var for tests.
	write func(path string, b []byte) error

	mu     sync.Mutex
	loaded bool
	state  signedOrdersState
	// unsaved is why the state in memory is not on disk yet, "" when it is.
	unsaved string
}

type signedOrdersState struct {
	// Since is when this agent first acted on a signed reply.
	Since time.Time `json:"since"`
	// Last is the control plane's issue time of the newest reply acted on.
	Last time.Time `json:"last"`
}

// Locked reports whether unsigned replies are refused.
func (g *OrderGate) Locked() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.load()
	return !g.state.Since.IsZero()
}

// Accept reports whether a heartbeat reply may be acted on. signature is its
// tunnel.OrdersHeader and body the bytes read; the error says why not.
func (g *OrderGate) Accept(signature string, body []byte) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.load()
	locked := !g.state.Since.IsZero()

	key, kerr := g.key()
	switch {
	case signature == "" && !locked:
		// A control plane older than signed orders.
		return true, nil
	case signature == "":
		return false, errors.New("the control plane's reply is not signed, and this " +
			"agent has had signed replies from it before; nothing in it was acted on. " +
			"Something between this host and the control plane may be posing as it, " +
			"or the control plane was downgraded")
	case kerr != nil && !locked:
		// Signed, but there is nothing pinned to check it with yet: the
		// tunnel has not connected. The same as before signing existed,
		// until it has.
		return true, nil
	case kerr != nil:
		return false, fmt.Errorf("the control plane's key cannot be read, so its "+
			"orders cannot be checked; nothing was acted on: %w", kerr)
	}

	now := time.Now()
	if g.Now != nil {
		now = g.Now()
	}
	o, err := tunnel.VerifyOrders(key, g.Host, signature, body, now)
	if err != nil {
		return false, err
	}
	next := g.state
	if aheadOfClock(next.Last, now) {
		// The mark was stamped by a clock hours ahead of this one: no reply
		// VerifyOrders passes today could carry it. Agents before that check
		// accepted such a reply, and then refused every honest one after it
		// as replayed -- including the update that would have fixed them --
		// until real time caught up, hours later. The mark is dropped
		// instead. Since stays, so unsigned replies are still refused, and
		// VerifyOrders still refuses anything older than MaxOrdersAge: the
		// window is the one a restart before the state was written leaves.
		next.Last = time.Time{}
	}
	if !next.Last.IsZero() && o.IssuedAt.Before(next.Last.Add(-tunnel.OrdersSkew)) {
		return false, tunnel.ErrOrders{Reason: replayReason(o.IssuedAt, next.Last, now)}
	}

	if next.Since.IsZero() {
		next.Since = now.UTC()
	}
	if o.IssuedAt.After(next.Last) {
		next.Last = o.IssuedAt
	}
	// Kept before acting, when it can be: a switch this agent forgets on a
	// restart is one a party on the link could turn back.
	//
	// When it cannot -- above all a full disk -- the reply is still acted
	// on. It verified, so nothing here is taken on trust, and the state is
	// kept in memory, where it refuses unsigned and replayed replies as
	// before. Refusing instead protected nothing (an agent that cannot
	// record the switch had not recorded it before this reply either) and
	// cost everything: a server whose disk filled up refused every order,
	// including the log cleanup that would have freed it, and the console
	// showed the cleanup and the scan waiting forever. Each later reply
	// tries to write the state again; MaxOrdersAge bounds what a restart
	// before then could replay.
	g.state = next
	if err := g.save(next); err != nil {
		g.unsaved = err.Error()
	} else {
		g.unsaved = ""
	}
	return true, nil
}

// aheadOfClock reports whether last, an issue time this gate acted on, is
// further ahead of the agent's clock than any reply VerifyOrders accepts.
func aheadOfClock(last, now time.Time) bool {
	return !last.IsZero() && last.Sub(now) > tunnel.MaxOrdersAge
}

// replayReason says why a reply issued at issued is refused when the last
// acted on was last. A mark ahead of this host's clock is not a replay
// anyone sent: a clock moved, and it clears by itself once now passes it.
func replayReason(issued, last, now time.Time) string {
	if last.After(now.Add(tunnel.OrdersSkew)) {
		return fmt.Sprintf("they were issued at %s, before the last ones acted on (%s), "+
			"which were stamped ahead of this host's clock (%s): a clock was wrong, not a "+
			"reply replayed. Orders are taken again from about %s",
			issued.Format(time.RFC3339), last.Format(time.RFC3339),
			now.UTC().Format(time.RFC3339), last.Add(-tunnel.OrdersSkew).Format(time.RFC3339))
	}
	return fmt.Sprintf("they were issued at %s, before the last ones acted on (%s): a reply replayed",
		issued.Format(time.RFC3339), last.Format(time.RFC3339))
}

// Unsaved says why what the gate has accepted is only in memory, "" when it
// is on disk too.
func (g *OrderGate) Unsaved() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.unsaved
}

func (g *OrderGate) path() string { return filepath.Join(g.StateDir, SignedOrdersFile) }

// load reads SignedOrdersFile once. A file that exists but cannot be read
// still counts as the switch having been made: refusing unsigned replies is
// the side to be wrong on.
func (g *OrderGate) load() {
	if g.loaded {
		return
	}
	g.loaded = true
	b, err := os.ReadFile(g.path())
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil || json.Unmarshal(b, &g.state) != nil || g.state.Since.IsZero() {
		g.state = signedOrdersState{Since: time.Unix(1, 0).UTC()}
	}
}

func (g *OrderGate) save(s signedOrdersState) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if g.write != nil {
		return g.write(g.path(), b)
	}
	return writePrivate(g.path(), b)
}

func (g *OrderGate) key() (ed25519.PublicKey, error) {
	b, err := os.ReadFile(filepath.Join(g.StateDir, GrantKeyFile))
	if err != nil {
		return nil, err
	}
	return tunnel.DecodeGrantKey(string(b))
}
