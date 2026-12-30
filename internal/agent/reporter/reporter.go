// Package reporter sends session and liveness records to the control plane.
//
// Every send is best-effort and non-blocking. A control-plane outage must never
// stop a session being brokered or recorded — the artefact on disk is the thing
// that matters, and reporting is how it becomes visible, not how it becomes
// real. Reports that fail are spooled and retried.
package reporter

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gsoultan/argus/internal/recorder"
	"github.com/gsoultan/argus/internal/tlsconfig"
	"github.com/gsoultan/argus/internal/tunnel"
)

// Client posts records to argus-control.
type Client struct {
	baseURL string
	token   string
	http    *http.Client
	log     *slog.Logger

	// Machine is this machine's fingerprint, sent with every report so a
	// copy of this server is told from it. Set before the first report.
	Machine string

	// spoolPath holds reports that could not be delivered. Without it a
	// control-plane restart would lose every session that happened during it.
	spoolPath string
	mu        sync.Mutex
	// drainMu serialises Drain passes. Deliberately not mu: the point of the
	// split is that a pass holds nothing while it is on the network.
	drainMu sync.Mutex

	// MaxSpoolBytes bounds the spool. Zero means DefaultMaxSpoolBytes.
	//
	// It was unbounded. A control plane that is unreachable for a week -- which
	// is exactly what a misconfigured agent does, silently -- grows this file
	// without limit on the host that must keep recording. A full disk then
	// stops the recorder, and a session that cannot be recorded is terminated,
	// so an unreachable control plane eventually takes privileged access down
	// with it. Measured on the dev fleet: 11.9 MB and climbing.
	MaxSpoolBytes int64

	// shipZstd is whether the control plane said it reads zstd recordings.
	// Until it has, a compressed recording is sent decompressed: an older
	// control plane would verify the compressed bytes as lines, find they
	// do not match, and refuse the evidence for good.
	shipZstd atomic.Bool
	// shipPacked is whether it also reads a packed one (recorder's
	// packed.go). Until it has, a packed recording is sent decompressed, for
	// the same reason.
	shipPacked atomic.Bool

	// failures counts consecutive delivery failures, and firstFailure is when
	// the run started. A single warning per report is indistinguishable from
	// noise; an operator needs to be told that evidence has stopped arriving.
	failures     int
	firstFailure time.Time
	lastEscalate time.Time
}

// New builds a reporter. An empty baseURL disables reporting entirely, which is
// how the gateway runs standalone.
func New(baseURL, token, spoolPath string, log *slog.Logger) *Client {
	return NewWithTLS(baseURL, token, spoolPath, nil, log)
}

// NewWithTLS builds a reporter that verifies the control plane's certificate,
// and optionally presents a client certificate of its own.
//
// This link carries session records and audit events. Without verification an
// attacker who can intercept it can forge or suppress the evidence of their own
// session, which is the one thing the product exists to prevent.
func NewWithTLS(baseURL, token, spoolPath string, tlsCfg *tls.Config, log *slog.Logger) *Client {
	if log == nil {
		log = slog.Default()
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if tlsCfg != nil {
		transport.TLSClientConfig = tlsCfg
	} else {
		transport.TLSClientConfig = &tls.Config{MinVersion: tlsconfig.MinVersion}
	}
	return &Client{
		baseURL:   baseURL,
		token:     token,
		spoolPath: spoolPath,
		log:       log,
		http: &http.Client{
			// Short: a slow control plane must not hold a session's cleanup.
			Timeout:   5 * time.Second,
			Transport: transport,
		},
	}
}

// Enabled reports whether a control plane is configured.
func (c *Client) Enabled() bool { return c != nil && c.baseURL != "" }

// Session reports a session record.
func (c *Client) Session(ctx context.Context, v any) {
	c.post(ctx, "/api/v1/report/session", v)
}

// Heartbeat reports agent liveness and posture.
func (c *Client) Heartbeat(ctx context.Context, v any) {
	c.post(ctx, "/api/v1/report/heartbeat", v)
}

// HeartbeatReply is what the control plane answers a heartbeat with.
type HeartbeatReply struct {
	Status string `json:"status"`
	// ConsoleOnly is whether this host must refuse logins that did not come
	// through Argus. Nil from a control plane older than the setting, or one
	// that could not read its policy: the agent keeps what it last heard.
	ConsoleOnly *bool `json:"console_only"`
	// Uninstall is the server having been removed from Argus: the agent
	// takes itself off this host.
	Uninstall bool `json:"uninstall"`
	// DirectSSH is what to do with a login that reached sshd without the
	// console: "refuse", "approve" or "allow". Nil from a control plane older
	// than the setting, which leaves ConsoleOnly to decide.
	DirectSSH *string `json:"direct_ssh"`
	// DirectSSHDefault is the mode for every account DirectSSHAccounts does
	// not name. Nil from a control plane older than per-account modes, where
	// DirectSSH applies to everyone. DirectSSH is then the strictest mode any
	// account gets, for an agent that reads neither.
	DirectSSHDefault  *string           `json:"direct_ssh_default"`
	DirectSSHAccounts map[string]string `json:"direct_ssh_accounts"`
	// OutageLogins is who may log in while this host cannot reach the
	// control plane. Nil from a control plane older than the setting, or one
	// that could not read it: the agent keeps what it last heard.
	OutageLogins *OutageLogins `json:"outage_logins"`
	// RecoveryKey is the fleet recovery key's public half, pinned the first
	// time. RecoveryReplace and Rekey are orders signed with it, acted on
	// whatever the control plane's own signature says. All absent from a
	// control plane older than the recovery key, or that has none.
	RecoveryKey     string `json:"recovery_key"`
	RecoveryReplace string `json:"recovery_replace"`
	Rekey           string `json:"rekey"`
	// PersonalAccounts is the personal accounts this host should hold, as
	// the agent decodes them. Absent from a control plane older than them,
	// or one that could not read them: the agent keeps what it has.
	PersonalAccounts json.RawMessage `json:"personal_accounts"`
	// ServerLogins is the login accounts an admin made on this host from the
	// console: {"keep": [...], "delete": [...]}. Absent from an older control
	// plane, or one that could not read them: the agent keeps what it heard.
	ServerLogins json.RawMessage `json:"server_logins"`
	// Update is the console asking the agent to update itself, as the agent
	// decodes it. Absent when nothing is asked, and from a control plane
	// older than updates.
	Update json.RawMessage `json:"update"`
	// Packages is what the console wants done about operating system
	// updates, as the agent decodes it. Absent from a control plane older
	// than them: the agent then does not look for updates.
	Packages json.RawMessage `json:"packages"`
	// Logs is what the console wants done about log files, as the agent
	// decodes it. Absent from a control plane older than log cleanup: the
	// agent then does not scan.
	Logs json.RawMessage `json:"logs"`
	// Disks is what the console wants done about disks, as the agent
	// decodes it. Absent from a control plane older than disk growing: the
	// agent then does not scan.
	Disks json.RawMessage `json:"disks"`
	// Space is whether the console wants to know what uses each disk, as
	// the agent decodes it. Absent from a control plane older than it: the
	// agent then does not walk its disks.
	Space json.RawMessage `json:"space"`
	// Wgnet is the WireGuard networks the console wants this server in, as
	// the agent decodes it. Absent from a control plane older than server
	// networks: the agent then leaves its interfaces as they are.
	Wgnet json.RawMessage `json:"wgnet"`
	// Firewall is the change the console wants made to the server's own
	// firewall, and whether a person kept one. Absent from a control plane
	// older than firewall changes: the agent then changes nothing.
	Firewall json.RawMessage `json:"firewall"`
	// Clock is a sync of the server's clock the console asks for. Absent
	// from a control plane older than clock syncs: the clock is left alone.
	Clock json.RawMessage `json:"clock"`
	// KeepRecordingsHours is how long the console wants this host to keep a
	// recording once the control plane has stored it; 0 is for ever. Nil from
	// a control plane older than the setting: the agent keeps its own default.
	KeepRecordingsHours *int `json:"keep_recordings_hours"`
	// RecordingEncodings is the compressions the control plane reads a
	// shipped recording in. Absent from a control plane older than them,
	// which is then sent every recording plain.
	RecordingEncodings []string `json:"recording_encodings"`
	// Body is the reply exactly as it was read, and Signature the control
	// plane's signature over it (tunnel.OrdersHeader), empty from a control
	// plane older than signed orders. See agent.OrderGate.
	Body      []byte `json:"-"`
	Signature string `json:"-"`
}

// OutageLogins lets members of Groups in once the host has gone
// AfterMinutes without hearing from the control plane; 0 is off.
type OutageLogins struct {
	AfterMinutes int      `json:"after_minutes"`
	Groups       []string `json:"groups"`
}

// maxReply bounds what is read of a reply: a reply is a few fields, and a
// control plane that is not one must not be able to make the agent buffer
// without limit.
const maxReply = 64 << 10

// AcceptsPacked reports whether the reply says a packed zstd recording may
// be shipped as it is.
func (r HeartbeatReply) AcceptsPacked() bool {
	for _, e := range r.RecordingEncodings {
		if e == recorder.EncodingPacked {
			return true
		}
	}
	return false
}

// AcceptsZstd reports whether the reply says recordings may be shipped as
// zstd.
func (r HeartbeatReply) AcceptsZstd() bool {
	for _, e := range r.RecordingEncodings {
		if e == "zstd" {
			return true
		}
	}
	return false
}

// HeartbeatWithReply reports like Heartbeat and returns the control plane's
// answer. ok is false when it was not delivered (and was spooled), so the
// caller keeps whatever it last heard rather than acting on a zero value.
func (c *Client) HeartbeatWithReply(ctx context.Context, v any) (reply HeartbeatReply, ok bool) {
	if !c.Enabled() {
		return HeartbeatReply{}, false
	}
	const path = "/api/v1/report/heartbeat"
	body, err := json.Marshal(v)
	if err != nil {
		c.log.Error("marshal report", "path", path, "error", err)
		return HeartbeatReply{}, false
	}
	raw, header, err := c.sendRaw(ctx, path, body)
	if err != nil {
		c.log.Warn("control plane unreachable, spooling report", "path", path, "error", err)
		c.spool(spoolEntry{Path: path, Body: body, At: time.Now().UTC()})
		c.noteFailure(err)
		return HeartbeatReply{}, false
	}
	c.noteSuccess()
	// Delivered either way, as every report is; an undecodable reply just
	// leaves the fields empty.
	_ = json.Unmarshal(raw, &reply)
	reply.Body, reply.Signature = raw, header.Get(tunnel.OrdersHeader)
	return reply, true
}

// Login reports a login the agent let through without recording it. Spooled
// like a session when the control plane is down: it is the only trace that
// login leaves.
func (c *Client) Login(ctx context.Context, v any) {
	c.post(ctx, "/api/v1/report/login", v)
}

// Facts reports what a host is: its OS, addresses, SSH ports and login
// accounts. Sent on a slower cadence than the heartbeat because these change on
// a reboot, not every thirty seconds.
func (c *Client) Facts(ctx context.Context, v any) {
	c.post(ctx, "/api/v1/report/facts", v)
}

// Deregister revokes this agent's own credential, for an uninstall. Never
// spooled: an uninstall that cannot reach the control plane says so, and the
// credential is revoked in the console instead.
func (c *Client) Deregister(ctx context.Context, v any) error {
	if !c.Enabled() {
		return errors.New("no control plane is configured")
	}
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.send(ctx, "/api/v1/report/deregister", body)
}

// Spooled returns how many reports are still waiting in the spool.
func (c *Client) Spooled() int {
	if c == nil || c.spoolPath == "" {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	b, err := os.ReadFile(c.spoolPath)
	if err != nil {
		return 0
	}
	n := 0
	for _, line := range bytes.Split(b, []byte("\n")) {
		if len(bytes.TrimSpace(line)) > 0 {
			n++
		}
	}
	return n
}

type spoolEntry struct {
	Path string          `json:"path"`
	Body json.RawMessage `json:"body"`
	At   time.Time       `json:"at"`
}

// askTimeout bounds one Ask. The control plane holds a wait for a decision
// for up to 25 seconds, so this is longer than that.
const askTimeout = 40 * time.Second

// Ask sends a request whose answer someone is waiting on, and decodes the
// reply into out. It is never spooled: a question replayed after an outage
// would be asked about a login that is long gone, and a failure is the
// caller's to act on, which for a login means refusing it.
func (c *Client) Ask(ctx context.Context, path string, v any, out any) error {
	if !c.Enabled() {
		return fmt.Errorf("no control plane is configured")
	}
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	hc := *c.http
	hc.Timeout = askTimeout
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	c.authorize(req)
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return refusal(resp)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(out)
}

func (c *Client) post(ctx context.Context, path string, v any) {
	c.postInto(ctx, path, v, nil)
}

// postInto delivers a report, decoding the reply into out when it is non-nil,
// and spools it when delivery fails. It reports whether it was delivered.
func (c *Client) postInto(ctx context.Context, path string, v any, out any) bool {
	if !c.Enabled() {
		return false
	}
	body, err := json.Marshal(v)
	if err != nil {
		c.log.Error("marshal report", "path", path, "error", err)
		return false
	}
	if err := c.sendInto(ctx, path, body, out); err != nil {
		c.log.Warn("control plane unreachable, spooling report",
			"path", path, "error", err)
		c.spool(spoolEntry{Path: path, Body: body, At: time.Now().UTC()})
		c.noteFailure(err)
		return false
	}
	c.noteSuccess()
	return true
}

// DefaultMaxSpoolBytes bounds the undelivered-report file.
//
// Generous enough to survive a long control-plane outage on a busy gateway, and
// small enough that it cannot be what fills the disk.
const DefaultMaxSpoolBytes = 64 << 20 // 64 MiB

// escalateAfter is how long a run of failures must last before it stops being
// a warning and becomes an error, and how often to repeat it.
//
// Reports are frequent, so the first minute of an outage is ordinary. An hour
// of silence is a fleet that has stopped producing evidence.
const escalateAfter = 5 * time.Minute

// noteFailure records a delivery failure and escalates a sustained run of them.
//
// One warning per failed report reads as noise. What an operator needs to know
// is that reports have not been landing for twenty minutes -- because for that
// whole time the console has been showing a fleet that looks fine.
func (c *Client) noteFailure(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	if c.failures == 0 {
		c.firstFailure = now
		c.lastEscalate = now
	}
	c.failures++

	since := now.Sub(c.firstFailure)
	if since < escalateAfter || now.Sub(c.lastEscalate) < escalateAfter {
		return
	}
	c.lastEscalate = now
	c.log.Error("nothing has reached the control plane for a sustained period",
		"for", since.Round(time.Second), "failed_reports", c.failures, "error", err,
		"detail", "sessions and audit events are being spooled, not delivered; "+
			"the console is showing a fleet it has stopped hearing from")
}

// noteSuccess ends a run of failures, and says so if there was one worth
// mentioning -- an operator who saw the alarm needs to see it clear.
func (c *Client) noteSuccess() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.noteSuccessLocked()
}

// noteSuccessLocked is noteSuccess with c.mu already held.
//
// Drain holds the lock for its whole pass, so it cannot call noteSuccess.
func (c *Client) noteSuccessLocked() {
	if c.failures == 0 {
		return
	}
	if since := time.Since(c.firstFailure); since >= escalateAfter {
		c.log.Info("the control plane is reachable again",
			"was_unreachable_for", since.Round(time.Second),
			"failed_reports", c.failures)
	}
	c.failures = 0
}

func (c *Client) send(ctx context.Context, path string, body []byte) error {
	return c.sendInto(ctx, path, body, nil)
}

func (c *Client) sendInto(ctx context.Context, path string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	c.authorize(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		return refusal(resp)
	}
	if out != nil {
		// Bounded (maxReply). Delivered either way; an undecodable reply
		// just leaves out as it was.
		_ = json.NewDecoder(io.LimitReader(resp.Body, maxReply)).Decode(out)
	}
	return nil
}

// sendRaw is sendInto keeping the reply's bytes and headers, for a reply
// whose signature covers its body.
func (c *Client) sendRaw(ctx context.Context, path string, body []byte) ([]byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.authorize(req)
	// This host's clock as the heartbeat leaves, for the control plane to
	// set against its own. Only here, on a heartbeat sent live: one
	// replayed from the spool carries an old body and no such header, so
	// it is never read as a clock that is behind.
	req.Header.Set(tunnel.AgentTimeHeader, time.Now().UTC().Format(time.RFC3339Nano))
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, nil, refusal(resp)
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxReply))
	return raw, resp.Header, nil
}

func (c *Client) spool(e spoolEntry) {
	if c.spoolPath == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(c.spoolPath), 0o700); err != nil {
		return
	}
	c.trimSpoolLocked()

	f, err := os.OpenFile(c.spoolPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_ = json.NewEncoder(f).Encode(e)
}

// trimSpoolLocked drops the oldest reports once the spool exceeds its bound.
//
// Oldest first, deliberately. If some evidence has to go, the report an
// investigator is least likely to want is the one furthest in the past, and the
// alternative -- refusing to spool anything new -- silently discards whatever is
// happening right now, which is the part somebody is probably asking about.
//
// Losing evidence is not acceptable, but neither is filling the disk that the
// recorder is writing to: a full disk stops recording, and a session that
// cannot be recorded is terminated. Between losing the oldest spooled reports
// and taking privileged access down, this is the lesser harm, and it says so.
//
// Caller holds c.mu.
func (c *Client) trimSpoolLocked() {
	max := c.MaxSpoolBytes
	if max <= 0 {
		max = DefaultMaxSpoolBytes
	}
	fi, err := os.Stat(c.spoolPath)
	if err != nil || fi.Size() <= max {
		return
	}

	data, err := os.ReadFile(c.spoolPath)
	if err != nil {
		return
	}
	// Heartbeats go first. Each one only says the host was alive and how it
	// looked at that moment, and the newest says the same about now; during
	// a long outage they are most of the spool, and trimming oldest-first
	// would push out the session and login reports behind them -- evidence
	// -- to keep minute-by-minute status nobody will read. The newest
	// heartbeat stays, so the control plane still hears the host's state
	// once it is back.
	if slim, n := dropOldHeartbeats(data); n > 0 {
		data = slim
		if int64(len(data)) <= max/2 {
			if c.rewriteSpoolLocked(data) {
				c.log.Warn("the report spool is full; older status reports were dropped to keep every session report",
					"dropped_status_reports", n, "limit_bytes", max, "path", c.spoolPath)
			}
			return
		}
	}
	// Keep the newest half, so trimming is occasional rather than once per
	// report at the boundary.
	keepFrom := int64(len(data)) - max/2
	if keepFrom < 0 {
		keepFrom = 0
	}
	// Start at a record boundary; a half line would not survive a reload.
	if i := bytes.IndexByte(data[keepFrom:], '\n'); i >= 0 {
		keepFrom += int64(i) + 1
	}
	dropped := bytes.Count(data[:keepFrom], []byte{'\n'})

	tmp := c.spoolPath + ".trim"
	if err := os.WriteFile(tmp, data[keepFrom:], 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, c.spoolPath); err != nil {
		_ = os.Remove(tmp)
		return
	}
	c.log.Error("the report spool is full; the oldest undelivered reports were dropped",
		"dropped", dropped, "limit_bytes", max, "path", c.spoolPath,
		"detail", "the control plane has been unreachable long enough to fill "+
			"the spool; those sessions and audit events are lost, and the disk "+
			"this recorder writes to was the alternative")
}

// heartbeatPath is the report that only says a host is alive.
const heartbeatPath = "/api/v1/report/heartbeat"

// dropOldHeartbeats removes every heartbeat from a spool but the newest,
// returning what is left and how many went. Lines it cannot read are kept.
func dropOldHeartbeats(data []byte) ([]byte, int) {
	lines := bytes.SplitAfter(data, []byte{'\n'})
	last := -1
	isBeat := make([]bool, len(lines))
	for i, l := range lines {
		var e struct {
			Path string `json:"path"`
		}
		if len(bytes.TrimSpace(l)) == 0 || json.Unmarshal(l, &e) != nil {
			continue
		}
		if e.Path == heartbeatPath {
			isBeat[i], last = true, i
		}
	}
	var out bytes.Buffer
	out.Grow(len(data))
	dropped := 0
	for i, l := range lines {
		if isBeat[i] && i != last {
			dropped++
			continue
		}
		out.Write(l)
	}
	return out.Bytes(), dropped
}

// rewriteSpoolLocked replaces the spool with data. Caller holds c.mu.
func (c *Client) rewriteSpoolLocked(data []byte) bool {
	tmp := c.spoolPath + ".trim"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return false
	}
	if err := os.Rename(tmp, c.spoolPath); err != nil {
		_ = os.Remove(tmp)
		return false
	}
	return true
}

// Drain retries spooled reports, returning how many were delivered.
//
// Rewrites the spool with only what still fails, so a permanently rejected
// report does not block everything behind it forever.
func (c *Client) Drain(ctx context.Context) int {
	if !c.Enabled() || c.spoolPath == "" {
		return 0
	}
	// One pass at a time, on its own mutex. A pass can outlast the ticker that
	// starts it, and two sending the same entries would deliver them twice and
	// race each other's rewrite.
	if !c.drainMu.TryLock() {
		return 0
	}
	defer c.drainMu.Unlock()

	c.mu.Lock()
	data, err := os.ReadFile(c.spoolPath)
	c.mu.Unlock()
	if err != nil {
		return 0
	}

	// The sending happens unlocked.
	//
	// This used to hold c.mu for the whole pass, and post() reaches spool()
	// which takes the same mutex: a control plane slow enough to need draining
	// was therefore slow enough to stall every session trying to report
	// through it, each one waiting behind the entire backlog. The lock is for
	// the spool file, not for the network.
	var remaining []byte
	delivered := 0
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		var e spoolEntry
		if err := dec.Decode(&e); err != nil {
			break
		}
		if err := c.send(ctx, e.Path, e.Body); err != nil {
			line, _ := json.Marshal(e)
			remaining = append(remaining, line...)
			remaining = append(remaining, '\n')
			continue
		}
		delivered++
	}

	c.mu.Lock()
	c.reconcileSpoolLocked(data, remaining, delivered)
	if delivered > 0 {
		// A drained spool is proof the control plane is reachable. Without
		// this the failure run outlived the outage: the "reachable again"
		// line never printed for an operator who had seen the alarm, and the
		// next single transient failure re-fired it claiming an outage
		// measured from the old one -- hours after delivery had resumed.
		c.noteSuccessLocked()
	}
	c.mu.Unlock()

	if delivered > 0 {
		c.log.Info("delivered spooled reports", "count", delivered)
	}
	return delivered
}

// reconcileSpoolLocked rewrites the spool with what this pass could not deliver
// plus whatever arrived while it was sending.
//
// snapshot is what the pass started from; remaining is the subset of it that
// still fails. Anything past the snapshot was appended by spool() during the
// pass and has to survive a rewrite that knows nothing about it -- which is the
// cost of doing the sending unlocked, and cheaper than the stall it replaces.
func (c *Client) reconcileSpoolLocked(snapshot, remaining []byte, delivered int) {
	current, err := os.ReadFile(c.spoolPath)
	if err != nil {
		return // already gone; nothing to rewrite
	}
	if !bytes.HasPrefix(current, snapshot) {
		// trimSpoolLocked rewrote the file underneath this pass. The entries in
		// remaining may be exactly the ones it decided to drop, and putting
		// them back would undo a bound that exists to stop this file filling
		// the disk. Leave what is there; the cost is that anything this pass
		// did deliver is still listed and will be sent again, and a duplicate
		// report is a better outcome than a resurrected one.
		c.log.Warn("the spool was rewritten while it was being drained",
			"delivered", delivered,
			"detail", "undelivered reports from this pass were left for the next one")
		return
	}

	out := append(remaining, current[len(snapshot):]...)
	if len(out) == 0 {
		_ = os.Remove(c.spoolPath)
		return
	}
	tmp := c.spoolPath + ".tmp"
	if err := os.WriteFile(tmp, out, 0o600); err == nil {
		_ = os.Rename(tmp, c.spoolPath)
	}
}

// StartDrainLoop retries the spool periodically until ctx is cancelled.
func (c *Client) StartDrainLoop(ctx context.Context, every time.Duration) {
	if !c.Enabled() {
		return
	}
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				c.Drain(ctx)
			case <-ctx.Done():
				return
			}
		}
	}()
}

// authorize names the agent, and the machine it is on, to the control plane.
func (c *Client) authorize(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+c.token)
	if c.Machine != "" {
		req.Header.Set(tunnel.MachineHeader, c.Machine)
	}
}

// refusal is the error for a report the control plane did not take. A refusal
// says why in the log: "returned 403" left whoever read a cloned server's
// journal no way to know it was a clone.
func refusal(resp *http.Response) error {
	var e struct{ Error string }
	if resp.StatusCode == http.StatusForbidden {
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&e)
	}
	if e.Error != "" {
		return fmt.Errorf("control plane returned %d: %s", resp.StatusCode, e.Error)
	}
	return fmt.Errorf("control plane returned %d", resp.StatusCode)
}
