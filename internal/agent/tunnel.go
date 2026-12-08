package agent

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// TunnelService handles one stream the control plane opened. It answers
// the call -- Accept or Refuse -- before using the stream, and owns the
// stream from then on.
type TunnelService func(ctx context.Context, call *Call)

// Call is one stream the control plane opened, with its header.
type Call struct {
	Header tunnel.Header
	Stream tunnel.Stream
	// GrantKey is the control plane's grant key for this connection, after
	// the pin was checked; nil when it could not be trusted, with why.
	GrantKey    ed25519.PublicKey
	GrantKeyErr error

	answered bool
}

// Accept tells the control plane the service started; session names its
// recording, when it has one.
func (c *Call) Accept(session string) error {
	c.answered = true
	if err := tunnel.WriteJSON(c.Stream, tunnel.Answer{OK: true, Session: session}); err != nil {
		return err
	}
	return c.Stream.SetDeadline(time.Time{})
}

// AcceptWith is Accept with a full answer.
func (c *Call) AcceptWith(a tunnel.Answer) error {
	c.answered = true
	a.OK = true
	if err := tunnel.WriteJSON(c.Stream, a); err != nil {
		return err
	}
	return c.Stream.SetDeadline(time.Time{})
}

// Refuse tells the control plane why not, and closes the stream.
func (c *Call) Refuse(reason string) {
	c.answered = true
	_ = tunnel.WriteJSON(c.Stream, tunnel.Answer{Error: reason})
	_ = c.Stream.Close()
}

// TunnelConfig is the agent's side of the tunnel.
type TunnelConfig struct {
	Dial tunnel.DialOptions
	// Services maps the names the control plane may ask for to what they
	// do on this host. A name not in this map is refused: the control plane
	// asks for a service, it never names an address or a command.
	Services map[string]TunnelService
	Log      *slog.Logger
	// MaxStreams bounds concurrent streams. Zero means 64.
	MaxStreams int
	// Gate, when set, may turn a session away before it starts: it returns
	// why, or "" to let it through. Pings always pass.
	Gate func(service string) string
	// Open counts the streams open now, other than pings, so an update can
	// wait for them to end. Nil counts nothing.
	Open *atomic.Int64
	// OnConnected is called each time the tunnel comes up.
	OnConnected func()
	// GrantPin holds the control plane's grant key across connections.
	// Nil trusts whatever key each connection brings, which only a test
	// should do.
	GrantPin *GrantPin
}

// quicRetryAfter is how long the agent stays on the HTTPS fallback after
// QUIC failed, before trying QUIC again. UDP that was blocked a minute ago is
// almost always still blocked; checking every reconnect would put a
// handshake timeout in front of every one of them.
const quicRetryAfter = 10 * time.Minute

// RunTunnel holds the agent's connection to the control plane until ctx ends,
// reconnecting with backoff. A panic outside any one stream reconnects too,
// rather than leaving the host unreachable from the console until a restart.
func RunTunnel(ctx context.Context, cfg TunnelConfig) {
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	Supervise(ctx, log, "tunnel", func(ctx context.Context) { runTunnel(ctx, cfg, log) })
}

func runTunnel(ctx context.Context, cfg TunnelConfig, log *slog.Logger) {
	if cfg.MaxStreams <= 0 {
		cfg.MaxStreams = 64
	}

	var (
		quicPort   int
		quicFailed time.Time
		// viaWebSocket remembers that only a WebSocket reached the control
		// plane, so reconnects skip the upgrade that will not.
		viaWebSocket bool
		backoff      = time.Second
		lastRefusal  string
	)
	for ctx.Err() == nil {
		var (
			sess tunnel.Session
			err  error
		)
		if quicPort > 0 && time.Since(quicFailed) > quicRetryAfter {
			dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			sess, err = tunnel.DialQUIC(dctx, cfg.Dial, quicPort)
			cancel()
			if err != nil && !tunnel.IsRefused(err) {
				log.Info("tunnel: QUIC unreachable, using HTTPS",
					"error", err,
					"detail", "UDP to the control plane looks blocked; sessions work over "+
						"HTTPS but are less smooth on a lossy network")
				quicFailed = time.Now()
			}
		}
		if sess == nil && (err == nil || !tunnel.IsRefused(err)) {
			dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			var port int
			if viaWebSocket {
				// Last time only a WebSocket got through: go straight there
				// rather than spend a round trip on an upgrade a proxy drops.
				sess, err = tunnel.DialWebSocket(dctx, cfg.Dial)
				if err != nil && !tunnel.IsRefused(err) {
					viaWebSocket = false
				}
			} else {
				sess, port, err = tunnel.DialUpgrade(dctx, cfg.Dial)
				if err != nil && !tunnel.IsRefused(err) {
					// Something in front of the control plane, such as a
					// Cloudflare Tunnel, forwards WebSocket upgrades only.
					wctx, wcancel := context.WithTimeout(ctx, 15*time.Second)
					ws, werr := tunnel.DialWebSocket(wctx, cfg.Dial)
					wcancel()
					switch {
					case werr == nil:
						log.Info("tunnel: the HTTPS upgrade did not get through; using a WebSocket",
							"upgrade_error", err)
						sess, err, viaWebSocket = ws, nil, true
					case tunnel.IsRefused(werr):
						err = werr
					}
				}
			}
			cancel()
			if err == nil && viaWebSocket {
				// The proxy that let only a WebSocket through will not carry
				// UDP either.
				quicPort = 0
			}
			if err == nil && !viaWebSocket {
				if port != quicPort && port > 0 {
					// Offered for the first time, or moved: try it next.
					quicFailed = time.Time{}
				}
				quicPort = port
			}
		}

		if err != nil {
			if tunnel.IsRefused(err) {
				// Said once per distinct reason, not every retry: a revoked
				// host would otherwise log the same line forever.
				if err.Error() != lastRefusal {
					log.Error("tunnel: the control plane refused this agent",
						"error", err,
						"detail", "check the agent is enrolled and not revoked")
					lastRefusal = err.Error()
				}
				backoff = 5 * time.Minute
			} else {
				log.Warn("tunnel: cannot reach the control plane", "error", err,
					"retry_in", backoff.Round(time.Second))
			}
			if !sleep(ctx, jitter(backoff)) {
				return
			}
			backoff = min(backoff*2, 5*time.Minute)
			continue
		}

		lastRefusal = ""
		connected := time.Now()
		for sess != nil {
			sess = hold(ctx, sess, cfg, log, quicPort, quicFailed)
		}
		var wait time.Duration
		wait, backoff = afterSession(time.Since(connected), backoff)
		if !sleep(ctx, jitter(wait)) {
			return
		}
	}
}

// tunnelSettled is how long a connection must last before its end is taken
// as an ordinary end rather than as the control plane failing.
const tunnelSettled = 30 * time.Second

// afterSession is how long to wait before reconnecting once a connection
// that lasted for lasted has ended, and the backoff to carry on with.
//
// A connection that lasted is not a failure to back off from: reconnect in a
// second and start the backoff over. One that the control plane dropped
// straight after accepting it -- overloaded as a whole fleet comes back from
// its reboots, or a proxy that cuts the stream -- once reset the backoff all
// the same, so every agent reconnected every second for as long as that went
// on, and a fleet held the control plane down. Those back off like a failed
// dial does.
func afterSession(lasted, backoff time.Duration) (wait, next time.Duration) {
	if lasted >= tunnelSettled {
		return time.Second, time.Second
	}
	backoff = max(backoff, time.Second)
	return backoff, min(backoff*2, 5*time.Minute)
}

// hold serves one session until it ends. On the HTTPS fallback it also tries
// QUIC in the background; when that works it returns the QUIC session for the
// caller to serve next, without a reconnect in between. The control plane
// replaces the old session with the new one as soon as the new one says hello.
func hold(ctx context.Context, sess tunnel.Session, cfg TunnelConfig, log *slog.Logger,
	quicPort int, quicFailed time.Time) tunnel.Session {

	started := time.Now()
	log.Info("tunnel: connected", "transport", sess.Transport(), "remote", sess.RemoteAddr())

	moved := make(chan tunnel.Session, 1)
	tryCtx, stopTrying := context.WithCancel(ctx)
	defer stopTrying()
	if sess.Transport() == tunnel.TransportUpgrade && quicPort > 0 &&
		time.Since(quicFailed) > quicRetryAfter {
		go func() {
			defer Recover(log, "tunnel: trying QUIC")
			dctx, cancel := context.WithTimeout(tryCtx, 5*time.Second)
			defer cancel()
			q, err := tunnel.DialQUIC(dctx, cfg.Dial, quicPort)
			if err != nil {
				return
			}
			if tryCtx.Err() != nil {
				_ = q.Close()
				return
			}
			moved <- q
			_ = sess.Close()
		}()
	}

	key, keyErr := grantKeyFor(sess, cfg.GrantPin)
	if keyErr != nil {
		log.Error("tunnel: sessions through Argus are refused on this host",
			"error", keyErr)
	}
	if cfg.OnConnected != nil {
		cfg.OnConnected()
	}
	serveTunnel(ctx, sess, cfg, log, key, keyErr)
	_ = sess.Close()
	stopTrying()

	select {
	case q := <-moved:
		log.Info("tunnel: moved to QUIC")
		return q
	default:
	}
	log.Info("tunnel: disconnected", "transport", sess.Transport(),
		"after", time.Since(started).Round(time.Second))
	return nil
}

// serveTunnel accepts streams until the session ends.
func serveTunnel(ctx context.Context, sess tunnel.Session, cfg TunnelConfig, log *slog.Logger,
	key ed25519.PublicKey, keyErr error) {
	sem := make(chan struct{}, cfg.MaxStreams)
	for {
		st, err := sess.AcceptStream(ctx)
		if err != nil {
			return
		}
		select {
		case sem <- struct{}{}:
		default:
			// Over the bound: refuse rather than queue, so a flood of opens
			// cannot pin memory or goroutines on the host.
			_ = st.SetDeadline(time.Now().Add(tunnel.HeaderTimeout))
			_ = tunnel.WriteJSON(st, tunnel.Answer{Error: fmt.Sprintf(
				"this server already has %d sessions and file transfers open through "+
					"Argus, the most its agent takes at once; close one and try again",
				cfg.MaxStreams)})
			_ = st.Close()
			continue
		}
		// A key refused at connect may have been re-pinned since, by a rekey
		// signed with the fleet recovery key (recovery.go): look again
		// rather than wait for the next connection.
		if keyErr != nil && cfg.GrantPin != nil {
			key, keyErr = grantKeyFor(sess, cfg.GrantPin)
		}
		go func() {
			defer func() { <-sem }()
			handleStream(ctx, &Call{Stream: st, GrantKey: key, GrantKeyErr: keyErr},
				cfg, log)
		}()
	}
}

func handleStream(ctx context.Context, call *Call, cfg TunnelConfig, log *slog.Logger) {
	services := cfg.Services
	st := call.Stream
	// Deferred first so it runs last, after the service's own defers: a
	// panic in one service fails that one stream, not every session on the
	// host. The control plane is told, rather than left waiting.
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		logPanic(log, "tunnel service "+call.Header.Service, r)
		if !call.answered {
			_ = st.SetDeadline(time.Now().Add(tunnel.HeaderTimeout))
			_ = Protect(log, "tunnel refusal", func() {
				call.Refuse("the agent hit an internal error opening this session; it has been logged on the server")
			})
		}
		_ = st.Close()
	}()
	_ = st.SetDeadline(time.Now().Add(tunnel.HeaderTimeout))
	if err := tunnel.ReadJSON(st, &call.Header); err != nil {
		_ = st.Close()
		return
	}
	svc, ok := services[call.Header.Service]
	if !ok {
		log.Warn("tunnel: refused a stream for a service this agent does not offer",
			"service", call.Header.Service)
		call.Refuse("unknown service")
		return
	}
	// Picking a held terminal back up is not a new session: it is neither
	// turned away by an update waiting for sessions to end, nor counted
	// again -- the shell it reattaches is already counted, held or not.
	// Live usage is not a session either: an update must not wait for
	// someone to close a server's page.
	if call.Header.Service != "ping" && call.Header.Service != tunnel.TerminalResumeService &&
		call.Header.Service != tunnel.UsageLiveService {
		if cfg.Gate != nil {
			if why := cfg.Gate(call.Header.Service); why != "" {
				call.Refuse(why)
				return
			}
		}
		if cfg.Open != nil {
			cfg.Open.Add(1)
			defer cfg.Open.Add(-1)
		}
	}
	// The header deadline is for the header. Opening a session can take far
	// longer -- Windows builds an account's profile on its first logon, in
	// twenty seconds or more -- and a deadline left in place fails the answer
	// after the session has started, closing it under the shell before it
	// runs. How long to wait for the answer is the control plane's call.
	_ = st.SetDeadline(time.Time{})
	svc(ctx, call)
	if !call.answered {
		// A service that returned without answering is a refusal it did
		// not explain; the control plane must not be left waiting.
		call.Refuse("the service did not start")
	}
}

// DefaultTunnelServices is what every agent offers: a ping, so the control
// plane can measure the path. Sessions arrive as further services.
func DefaultTunnelServices() map[string]TunnelService {
	return map[string]TunnelService{
		"ping": func(_ context.Context, call *Call) {
			if call.Accept("") != nil {
				_ = call.Stream.Close()
				return
			}
			tunnel.ServePing(call.Stream)
		},
	}
}

// grantKeyFor checks the key a connection brought against the pin.
func grantKeyFor(sess tunnel.Session, pin *GrantPin) (ed25519.PublicKey, error) {
	sent := sess.GrantKey()
	if sent == "" {
		return nil, errors.New("the control plane sent no grant key; it is older than " +
			"this agent or has no signing_secret, so it cannot authorise sessions here")
	}
	key, err := tunnel.DecodeGrantKey(sent)
	if err != nil {
		return nil, err
	}
	if pin == nil {
		return key, nil
	}
	return pin.Check(key)
}

func jitter(d time.Duration) time.Duration {
	// ±20%, so a fleet that lost the control plane together does not come
	// back in one burst.
	return d + time.Duration((rand.Float64()*0.4-0.2)*float64(d))
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
