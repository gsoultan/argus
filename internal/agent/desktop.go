package agent

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/gsoultan/argus/internal/agent/rdpdial"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/gsoultan/argus/internal/agent/credssp"
	"github.com/gsoultan/argus/internal/rdp"
	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Remote Desktop through the tunnel.

	browser ──wss──▶ argus-control ──"desktop" stream──▶ agent ──▶ 127.0.0.1:3389

The agent is the RDP client, to the host's own Remote Desktop listener. It
records the protocol stream as the listener sends it -- the format the
console's replay already reads -- before any of it is shown, and passes each
screen update on undecoded for the browser to draw. Nothing about RDP crosses
the network: the connection to the listener never leaves the host, and the
browser and the control plane see only display frames.

The account's password is the person's own, typed in the console and used
for this one logon (network level authentication needs one). The agent never
writes it down. A session opened this way leaves a standing password on the
host, which the session's risk flags say.
*/

// DesktopService is the name the control plane asks for.
const DesktopService = "desktop"

// DefaultDesktopAddress is the host's own Remote Desktop listener.
const DefaultDesktopAddress = "127.0.0.1:3389"

// DesktopConfig is what the desktop service needs.
type DesktopConfig struct {
	// Asker reaches the person at a workstation when the grant says to ask
	// first; nil is this platform's. See ask.go.
	Asker     Asker
	Collector *Collector
	Verifier  *tunnel.GrantVerifier
	Hostname  string
	Log       *slog.Logger
	// Address is the Remote Desktop listener. Empty is DefaultDesktopAddress.
	Address string
	// Connect opens the desktop, for the grant's person as its principal.
	// Nil dials Address; tests replace it.
	Connect func(cfg DesktopConfig, g tunnel.Grant, open tunnel.DesktopOpen,
		log *slog.Logger) (DesktopClient, DesktopInfo, error)
	// ScreenHost is the console, for screen sharing. Nil is this platform's;
	// tests replace it.
	ScreenHost screenHost
}

// DesktopClient is an open desktop. *rdp.Client is one.
type DesktopClient interface {
	NextBitmaps() ([]rdp.Bitmap, error)
	Send(rdp.InputEvent) error
	Refresh() error
	Size() (width, height int)
	SetTap(func([]byte))
	Close() error
}

// DesktopInfo is how the connection was made, for the session's flags and
// the recording's header.
type DesktopInfo struct {
	Protocol uint32
	// LegacyBinding is a listener that used the pre-version-5 CredSSP
	// binding, which is not bound to a nonce.
	LegacyBinding bool
	// Graphics collects the graphics pipeline's commands as the client reads
	// them, when the browser asked for the pipeline. Nil means bitmaps.
	Graphics *GraphicsSink
	// GraphicsChannel is the channel the pipeline rides on, which the
	// recording's header keeps so replay can find it.
	GraphicsChannel uint16
	// Screen is a shared console rather than a Remote Desktop connection.
	Screen bool
	// Android is a device's screen through the Argus app on it; see
	// android.go.
	Android bool
	// Clipboard holds text copied on the desktop until it is sent on, when
	// the session has a clipboard; ClipboardRule is which way text may go.
	Clipboard     *ClipboardSink
	ClipboardRule string
}

// ClipboardSink holds the desktop's latest copied text until runDesktop sends
// it. Like GraphicsSink it is filled inside NextBitmaps and emptied after,
// on the same goroutine, so it needs no lock; only the newest copy matters.
type ClipboardSink struct {
	text    string
	pending bool
}

// Set is the rdp.ClientConfig.Clipboard callback.
func (c *ClipboardSink) Set(text string) { c.text, c.pending = text, true }

func (c *ClipboardSink) take() (string, bool) {
	t, ok := c.text, c.pending
	c.text, c.pending = "", false
	return t, ok
}

// desktopClipboard is a desktop the console can paste into.
type desktopClipboard interface {
	SetClipboard(text string) error
}

// GraphicsSink holds graphics commands read but not yet sent, as display
// frames. The client fills it from inside NextBitmaps and runDesktop empties
// it after each call, on the same goroutine, so it needs no lock.
type GraphicsSink struct {
	frames []byte
}

// Add is the rdp.ClientConfig.Graphics callback.
func (g *GraphicsSink) Add(p rdp.GraphicsPDU) { g.addCommand(p.Raw) }

// addCommand adds one whole command.
func (g *GraphicsSink) addCommand(raw []byte) {
	g.frames = append(g.frames, rdp.EncodeGraphics(raw)...)
}

// take returns what has gathered, at most limit bytes of whole frames, and
// keeps the rest.
func (g *GraphicsSink) take(limit int) []byte {
	if len(g.frames) == 0 {
		return nil
	}
	n := 0
	for n < len(g.frames) {
		size := rdp.FrameHeaderSize + int((binary.LittleEndian.Uint32(g.frames[n+4:n+8])+3)&^3)
		if n > 0 && n+size > limit {
			break
		}
		n += size
	}
	out := g.frames[:n:n]
	g.frames = append([]byte(nil), g.frames[n:]...)
	return out
}

// desktopBatch bounds one output frame of display frames. Under
// tunnel.MaxFrame, and small enough that a full-screen repaint arrives as
// several frames rather than one that stalls everything behind it.
const desktopBatch = 192 << 10

// Desktop returns the desktop service: Remote Desktop, to this host's own
// listener.
func Desktop(cfg DesktopConfig) TunnelService {
	if cfg.Connect == nil {
		cfg.Connect = connectDesktop
	}
	return desktopService(cfg, DesktopService)
}

// Screen returns the screen sharing service: the console itself, without
// Remote Desktop. See screen.go.
func Screen(cfg DesktopConfig) TunnelService {
	if cfg.Connect == nil {
		cfg.Connect = connectScreen
	}
	return desktopService(cfg, ScreenService)
}

func desktopService(cfg DesktopConfig, service string) TunnelService {
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	return func(ctx context.Context, call *Call) {
		if call.GrantKeyErr != nil {
			call.Refuse(call.GrantKeyErr.Error())
			return
		}
		g, err := cfg.Verifier.Verify(call.GrantKey, call.Header.Grant)
		if err != nil {
			log.Warn("tunnel: refused a desktop", "error", err)
			call.Refuse(err.Error())
			return
		}
		if !g.ForService(service) {
			log.Warn("tunnel: refused a desktop on a grant for another service",
				"service", g.Service, "want", service, "for", g.Email)
			call.Refuse(tunnel.ErrGrant{Reason: "it is not for " + service}.Error())
			return
		}
		// The same limit as a terminal on Windows: nothing tests a domain
		// logon yet, so none is half-opened.
		if strings.ContainsAny(g.Principal, `\@/`) {
			call.Refuse("only local accounts can be opened on this host for now, not " + g.Principal)
			return
		}
		// Sharing the console shows whatever its signed-in person has open,
		// so its grant always carries a question for them (the control
		// plane's askForScreen). One without is refused here too: a grant
		// is the control plane's word, and the agent holds it to this rather
		// than opening someone's screen unasked on a grant that forgot.
		if service == ScreenService && (g.Ask == nil || g.Ask.Mode != tunnel.AskFirst) {
			log.Warn("tunnel: refused screen sharing on a grant that asks nobody", "for", g.Email)
			call.Refuse("screen sharing asks the person at the console first, and this grant does not; " +
				"update argus-control")
			return
		}
		what := "open a Remote Desktop session as " + g.Principal
		if service == ScreenService {
			what = "see and use this computer's screen"
		}
		asker := cfg.Asker
		if service == ScreenService {
			if asker == nil {
				asker = platformAsker()
			}
			asker = consoleAsker{asker}
		}
		// How long opening took, by part, for the log: a first picture that
		// is slow to come is one of these.
		asking := time.Now()
		if err := askAtMachineFor(ctx, asker, g, what, log); err != nil {
			call.Refuse(err.Error())
			return
		}
		var open tunnel.DesktopOpen
		if call.Header.Desktop != nil {
			open = *call.Header.Desktop
		}
		dlog := log.With("principal", g.Principal, "for", g.Email)
		asked := time.Since(asking)
		connecting := time.Now()
		client, info, err := cfg.Connect(cfg, g, open, dlog)
		// Gone from memory as soon as the logon is done with it.
		open.Password = ""
		if call.Header.Desktop != nil {
			call.Header.Desktop.Password = ""
		}
		if err != nil {
			dlog.Warn("tunnel: could not open the desktop", "error", err)
			call.Refuse(err.Error())
			return
		}

		connected := time.Since(connecting)
		recording := time.Now()
		width, height := client.Size()
		var d *DesktopRecording
		hangup := func() { _ = client.Close() }
		reason := "opened through the Argus tunnel on a session grant signed by " +
			"the control plane"
		protocol, title := rdp.ProtocolName(info.Protocol), g.Principal+"@"+cfg.Hostname
		principal := g.Principal
		var console string
		if info.Screen {
			protocol = screenProtocol
			// The session acts as whoever is at the console, which is
			// what the recording says it was.
			if sc, ok := client.(interface{ Account() string }); ok {
				console = sc.Account()
			}
			reason = "the console's screen, shared through the Argus tunnel on a session " +
				"grant signed by the control plane; " + consoleDescription(console)
			title = "console@" + cfg.Hostname
			if console != "" {
				principal = console
			}
		}
		if info.Android {
			// The session acts as whoever holds the device; the grant's
			// principal says whether the person may drive it or only watch.
			protocol = androidProtocol
			title = "device@" + cfg.Hostname
			reason = "the device's screen, shared through the Argus tunnel on a session " +
				"grant signed by the control plane, as " + g.Principal
		}
		d, err = cfg.Collector.StartDesktopRecording(SessionStart{
			Type:         "start",
			Principal:    principal,
			ClientAddr:   g.ClientAddr,
			Origin:       Brokered,
			OriginReason: reason,
			Hostname:     cfg.Hostname,
			StartedAt:    time.Now().UTC(),
			Actor:        g.Email,
		}, rdp.Header{
			Width: width, Height: height,
			Title:    title,
			Protocol: protocol,
			Graphics: info.GraphicsChannel,
		}, desktopFlags(info), hangup)
		if err != nil {
			// Nothing was shown: the first screen update is read after this.
			_ = client.Close()
			call.Refuse(fmt.Sprintf("the session could not be recorded, so it was not opened: %v", err))
			return
		}
		if sc, ok := client.(*screenClient); ok {
			sc.note = d.Note
			sc.record(map[string]any{"type": "console-account", "account": console})
		}
		if ac, ok := client.(*androidClient); ok {
			// The device's activity -- app in front, lock, secure content --
			// is chained into the same recording as its screen.
			ac.note = d.Note
			ac.screen.note = d.Note
			ac.startNotes()
		}
		// Recorded as it is read, before it is decoded or sent anywhere.
		client.SetTap(func(pdu []byte) {
			if rerr := d.Screen(pdu); rerr != nil {
				dlog.Error("tunnel: recording a desktop failed; ending the session",
					"session", d.ID(), "error", rerr)
				_ = client.Close()
			}
		})
		dlog.Info("tunnel: desktop opened", "session", d.ID(), "client", g.ClientAddr,
			"protocol", protocol, "console", console, "size", [2]int{width, height},
			"asked_ms", asked.Milliseconds(), "connected_ms", connected.Milliseconds(),
			"recording_ms", time.Since(recording).Milliseconds())
		if err := call.Accept(d.ID()); err != nil {
			_ = client.Close()
		}
		runDesktop(call.Stream, client, info, d, dlog)
	}
}

// desktopFlags are what the console highlights about how a desktop opened.
func desktopFlags(info DesktopInfo) []string {
	if info.Android {
		// Whoever holds the device sees what is done, and agreed to it
		// when the device is attended.
		return []string{"android"}
	}
	if info.Screen {
		// Whoever is signed in at the console is who the session acts as,
		// and anyone in front of the screen sees it.
		flags := []string{"console-takeover"}
		if info.Graphics != nil {
			// Motion was sent as H.264, which replay decodes as the live
			// view did.
			flags = append(flags, "graphics-pipeline")
		}
		return flags
	}
	// The password the person typed is one they hold for this host: a
	// standing credential, which is what injection exists to remove.
	flags := []string{"no-credential-injection"}
	if info.LegacyBinding {
		flags = append(flags, "legacy-credssp-binding")
	}
	if info.Graphics != nil {
		// Recorded whole and replayed by the browser's decoder, so replay
		// needs a browser that decodes H.264, as the session did.
		flags = append(flags, "graphics-pipeline")
	}
	if info.Protocol == rdp.ProtocolSSL {
		// The person met the Windows sign-in screen, unauthenticated until
		// they typed something into it.
		flags = append(flags, "no-network-level-auth")
	}
	if info.Clipboard != nil {
		// Text could cross the clipboard, this way: what crossed is in the
		// audit log, not in the recording.
		flags = append(flags, "clipboard-"+info.ClipboardRule)
	}
	return flags
}

// connectDesktop dials the host's Remote Desktop listener as the account.
//
// No certificate pin: the connection goes to the loopback address and never
// leaves the host, and only something able to take over port 3389 -- which
// is to say an administrator, who could read the recording anyway -- could
// answer in the listener's place. Windows renews the listener's self-signed
// certificate on its own, so a pin would refuse every session after that
// for no gain.
func connectDesktop(cfg DesktopConfig, g tunnel.Grant, open tunnel.DesktopOpen,
	log *slog.Logger) (DesktopClient, DesktopInfo, error) {
	principal := g.Principal

	addr := cfg.Address
	if addr == "" {
		addr = DefaultDesktopAddress
	}
	protocol := rdp.ProtocolHybrid
	var auth *credssp.Authenticator
	var logon rdp.LogonInfo
	if open.Password != "" {
		auth = &credssp.Authenticator{Credentials: credssp.Credentials{
			User: principal, Password: open.Password, Workstation: "ARGUS",
		}}
		logon = rdp.LogonInfo{User: principal, Password: open.Password}
	} else {
		protocol = rdp.ProtocolSSL
		logon = rdp.LogonInfo{User: principal}
	}
	conn, result, err := rdpdial.DialTargetWithAuth(addr, "", protocol, nil, 15*time.Second, auth)
	if err != nil && auth != nil && !isAuthFailure(err) {
		// A listener that will not do CredSSP still takes TLS, with the
		// password in the client info packet.
		log.Warn("tunnel: CredSSP to the local desktop failed, retrying over TLS", "error", err)
		protocol = rdp.ProtocolSSL
		conn, result, err = rdpdial.DialTargetWithAuth(addr, "", protocol, nil, 15*time.Second, nil)
	}
	if err != nil {
		if strings.Contains(err.Error(), "network level authentication") && open.Password == "" {
			return nil, DesktopInfo{}, errors.New("Remote Desktop on this host requires network " +
				"level authentication: enter the account's password to sign in")
		}
		if strings.Contains(err.Error(), "dial ") {
			return nil, DesktopInfo{}, fmt.Errorf("Remote Desktop is not reachable on this host "+
				"(%s): check it is turned on", addr)
		}
		return nil, DesktopInfo{}, err
	}
	info := DesktopInfo{Protocol: protocol}
	if result != nil {
		info.LegacyBinding = result.LegacyBinding
	}
	width, height := desktopSize(open)
	ccfg := rdp.ClientConfig{
		Width: width, Height: height, Depth: 16,
		SelectedProtocol: protocol,
		Logon:            logon,
		// A screen nobody is touching sends nothing; that must not end a
		// session someone is reading.
		KeepIdle: true,
		Log:      log,
		SlowLink: open.SlowLink,
	}
	if open.Graphics {
		info.Graphics = &GraphicsSink{}
		ccfg.Graphics = info.Graphics.Add
	}
	if rule := open.Clipboard; tunnel.ClipboardAllows(rule, true) || tunnel.ClipboardAllows(rule, false) {
		// The channel opens for either direction; what the desktop copies
		// is kept only if it may leave.
		info.Clipboard, info.ClipboardRule = &ClipboardSink{}, rule
		ccfg.Clipboard = func(string) {}
		if tunnel.ClipboardAllows(rule, false) {
			ccfg.Clipboard = info.Clipboard.Set
		}
	}
	client, err := rdp.Connect(conn, ccfg)
	if err != nil {
		_ = conn.Close()
		return nil, DesktopInfo{}, err
	}
	info.GraphicsChannel = client.GraphicsChannel()
	return client, info, nil
}

// isAuthFailure is a CredSSP refusal of the credential itself, which TLS
// with the same password will not get past either.
func isAuthFailure(err error) bool {
	s := err.Error()
	return strings.Contains(s, "logon failure") || strings.Contains(s, "STATUS_LOGON_FAILURE") ||
		strings.Contains(s, "access denied") || strings.Contains(s, "password")
}

// desktopSize is what the browser asked for, within what Argus offers.
func desktopSize(open tunnel.DesktopOpen) (int, int) {
	w, h := open.Width, open.Height
	if w <= 0 || h <= 0 {
		return 1280, 800
	}
	w, h = min(max(w, 640), 2560), min(max(h, 480), 1600)
	// RDP wants an even width; many servers round it down to a multiple of
	// four anyway, and a mismatch shows as a sheared screen.
	return w &^ 3, h
}

// desktopInput is a browser input message, as the console sends it.
type desktopInput struct {
	Type   string `json:"type"`
	Code   string `json:"code"`
	Down   bool   `json:"down"`
	X      int    `json:"x"`
	Y      int    `json:"y"`
	Button int    `json:"button"`
	Delta  int    `json:"delta"`
	// Frame is the mark a browser acknowledges ("ack").
	Frame uint32 `json:"frame"`
	// Char is a character typed as itself ("char"), for a remote whose
	// keyboard layout differs from the browser's.
	Char string `json:"char"`
	// Locks is the browser's Caps, Num and Scroll Lock ("sync").
	Locks uint8 `json:"locks"`
	// Text is the console's clipboard ("clipboard"), to paste on the desktop.
	Text string `json:"text"`
}

// desktopEvents turns one browser input message into what the desktop plays.
// A character becomes a press and release of each of its UTF-16 code units,
// so one outside the BMP (an emoji) goes as its surrogate pair. ok is false
// for a key this keyboard table does not know, which is dropped: scancode zero
// is a real key.
func desktopEvents(m desktopInput) (events []rdp.InputEvent, ok bool) {
	switch m.Type {
	case "char":
		for _, u := range utf16.Encode([]rune(m.Char)) {
			events = append(events,
				rdp.InputEvent{Kind: "unicode", Unicode: u, Down: true},
				rdp.InputEvent{Kind: "unicode", Unicode: u, Down: false})
		}
		return events, len(events) > 0
	case "sync":
		return []rdp.InputEvent{{Kind: "sync", Locks: m.Locks & 0x0F}}, true
	}
	e := rdp.InputEvent{Kind: m.Type, Down: m.Down, X: m.X, Y: m.Y,
		Button: m.Button, WheelDelta: m.Delta}
	if m.Type == "key" {
		code, extended, found := rdp.ScancodeFor(m.Code)
		if !found {
			return nil, false
		}
		e.Scancode, e.Extended = code, extended
	}
	return []rdp.InputEvent{e}, true
}

// desktopFramer is a desktop whose frames are paced by the browser: a mark
// is written after each one, and the browser acknowledges it once drawn.
// The shared console is one, and so is a Remote Desktop connection, which
// holds its target to those acknowledgements (rdp/pace.go).
type desktopFramer interface {
	TakeMark() (id uint32, rtt time.Duration, ok bool)
	Ack(id uint32)
}

// runDesktop relays until the desktop or the stream ends, then seals the
// recording and says how it ended.
func runDesktop(st tunnel.Stream, client DesktopClient, info DesktopInfo, d *DesktopRecording,
	log *slog.Logger) {
	gfx, clip := info.Graphics, info.Clipboard
	var wmu sync.Mutex
	write := func(typ byte, p []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		return tunnel.WriteFrame(st, typ, p)
	}

	inputDone := make(chan struct{})
	go func() {
		defer close(inputDone)
		// The browser going away ends the desktop connection; Windows keeps
		// the account's session, disconnected, as it does for mstsc.
		defer client.Close()
		fr := tunnel.NewFrameReader(st)
		for {
			typ, p, err := fr.Next()
			if err != nil {
				return
			}
			switch typ {
			case tunnel.FrameInput:
				var m desktopInput
				if json.Unmarshal(p, &m) != nil {
					continue
				}
				if m.Type == "ack" {
					// Only a framed desktop's marks are acknowledged; a
					// browser acknowledges no others.
					if f, ok := client.(desktopFramer); ok {
						f.Ack(m.Frame)
					}
					continue
				}
				if a, ok := client.(androidInputer); ok {
					// A device takes the input as the browser sent it:
					// touches, its own keys and typed text, none of which
					// are Remote Desktop events.
					var in AndroidInput
					if json.Unmarshal(p, &in) != nil {
						continue
					}
					if a.Play(in) != nil {
						return
					}
					continue
				}
				if m.Type == "clipboard" {
					// Paste from the console, if the rule lets text in.
					// Too much text, or no channel, is dropped rather than
					// ending the session.
					if c, ok := client.(desktopClipboard); ok && clip != nil &&
						tunnel.ClipboardAllows(info.ClipboardRule, true) {
						if err := c.SetClipboard(m.Text); err != nil {
							log.Info("tunnel: clipboard not set on the desktop", "session", d.ID(), "error", err)
						}
					}
					continue
				}
				events, ok := desktopEvents(m)
				if !ok {
					continue
				}
				for _, e := range events {
					if client.Send(e) != nil {
						return
					}
				}
			case tunnel.FrameRefresh:
				if err := client.Refresh(); err != nil {
					log.Warn("tunnel: could not ask the desktop to repaint", "session", d.ID(), "error", err)
				}
			case tunnel.FrameTerminate:
				if k, ok := tunnel.ParseTerminate(p); ok {
					log.Warn("tunnel: desktop ended from the console", "session", d.ID(),
						"by", k.By, "reason", k.Reason)
					d.Terminate(k.By, k.Reason)
					return
				}
			}
		}
	}()

	width, height := client.Size()
	err := write(tunnel.FrameResize, tunnel.ResizePayload(width, height))
	for err == nil {
		var bitmaps []rdp.Bitmap
		bitmaps, err = client.NextBitmaps()
		// A shared console changes size when the display does; a Remote
		// Desktop connection keeps the size it was opened at.
		if w, h := client.Size(); err == nil && (w != width || h != height) {
			width, height = w, h
			err = write(tunnel.FrameResize, tunnel.ResizePayload(width, height))
		}
		if gfx != nil {
			// Graphics commands go as they were read, in order, in batches
			// the size bitmaps go in.
			for b := gfx.take(desktopBatch); b != nil && err == nil; b = gfx.take(desktopBatch) {
				err = write(tunnel.FrameOutput, b)
			}
		}
		// Copied on the desktop: on to the console, newest only.
		if clip != nil && err == nil {
			if t, ok := clip.take(); ok && len(t) <= rdp.ClipboardMax &&
				tunnel.ClipboardAllows(info.ClipboardRule, false) {
				err = write(tunnel.FrameClipboard, []byte(t))
			}
		}
		if err == nil && len(bitmaps) > 0 {
			batch := make([]byte, 0, 4096)
			for _, b := range bitmaps {
				f := rdp.EncodeBitmap(b)
				if len(batch)+len(f) > desktopBatch && len(batch) > 0 {
					if err = write(tunnel.FrameOutput, batch); err != nil {
						break
					}
					batch = make([]byte, 0, 4096)
				}
				batch = append(batch, f...)
			}
			if err == nil && len(batch) > 0 {
				err = write(tunnel.FrameOutput, batch)
			}
		}
		// A frame that just ended is marked, after all of its rectangles
		// and commands, so its acknowledgement says they are drawn.
		if f, ok := client.(desktopFramer); ok && err == nil {
			if id, rtt, ok := f.TakeMark(); ok {
				err = write(tunnel.FrameOutput, rdp.EncodeMark(id, rtt))
			}
		}
	}
	_ = client.Close()
	log.Info("tunnel: desktop closed", "session", d.ID(), "reason", err)
	head := d.Seal()
	_ = write(tunnel.FrameExit, tunnel.ExitPayload(0, head))
	// Closed before waiting: the input loop may be blocked reading a browser
	// that is still there.
	_ = st.Close()
	<-inputDone
}

// consoleDescription says who was at the console, for the session's record.
func consoleDescription(account string) string {
	if account == "" {
		return "nobody was signed in at the console when it opened"
	}
	return account + " was signed in at the console when it opened"
}
