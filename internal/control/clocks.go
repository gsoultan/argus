package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus"
)

/*
Server clocks: finding every server whose clock is wrong, the control plane's
own server included, and putting it right.

A control plane whose clock ran hours fast once signed heartbeat replies
agents then refused, and hid a release behind a release check stamped in the
future. Neither was visible: nothing in Argus looked at a clock.

Finding a wrong clock. Every live heartbeat carries the agent's time
(tunnel.AgentTimeHeader) and what its operating system says about keeping
time (tunnel.ClockBeat). The heartbeat's time is set against the control
plane's on arrival. The control plane's own clock is set, every half hour,
against the Date a reference on the internet answers with (ClockReference,
by default the GitHub API the release check already asks). With both, a
server's offset is against the right time, whichever of the two clocks is
wrong; without the reference it is against the control plane only, and is
shown that way and never acted on alone.

Putting it right. A sync turns on the server's network time service and
steps the clock from the time servers it is configured with (agent/clock.go):
it never sets the control plane's time, so a sync asked for by mistake leaves
a correct clock as it was. Argus asks for one itself on a server whose
network time is off, whose clock is not synchronised, or whose clock is more
than clockOff from the right time, at most once a day per server. A person
asks from the server's page or the Clocks card.

Approvals are the ones for server upkeep (KindServerUpkeep): a sync of a
Production server waits for an admin, unless the policy lets anyone act
directly there; for one Argus asked for, nobody asked, so only "anyone"
lets it through.

	GET  /api/v1/clocks                      the fleet, and the control plane's own clock
	POST /api/v1/assets/{id}/clock/sync      admins and owners: put a server's clock right
	POST /api/v1/clock-syncs/{id}/approve    admins and owners
	POST /api/v1/clock-syncs/{id}/deny       admins and owners
*/

// clockOff is how far from the right time a clock may be before it is
// called wrong. Generous next to what NTP keeps (milliseconds), so a slow
// heartbeat never reads as a wrong clock.
const clockOff = 30 * time.Second

// clockStale is how old the last clock beat may be before it is not news.
const clockStale = 10 * time.Minute

// clockAutoEvery is how often Argus asks to sync one server's clock itself.
const clockAutoEvery = 24 * time.Hour

// clockRequester names Argus as the one who asked, for a sync it asked for.
const clockRequester = "Argus"

/* ── The control plane's own clock ──────────────────────────────────────── */

// DefaultClockReference answers with a Date header the control plane sets
// its own clock against.
const DefaultClockReference = "https://api.github.com"

// ClockReference measures the control plane's own clock against the Date
// a reference on the internet answers with.
type ClockReference struct {
	// URL is asked with HEAD; empty is DefaultClockReference.
	URL    string
	Client *http.Client
	// Every is how often it asks; zero is half an hour.
	Every time.Duration
	Log   *slog.Logger

	mu      sync.Mutex
	offset  time.Duration
	checked time.Time // time.Now, with its monotonic reading
	failure string
}

// ControlClock is the control plane's own clock, as the console shows it.
type ControlClock struct {
	Reference string `json:"reference"`
	// OffsetMS is how far the control plane's clock is from the reference,
	// ahead when positive; nil until it is known.
	OffsetMS  *int64     `json:"offsetMs"`
	CheckedAt *time.Time `json:"checkedAt"`
	Failure   string     `json:"failure,omitempty"`
	// Off is whether it is further from the reference than clockOff.
	Off   bool   `json:"off"`
	Words string `json:"words"`
}

func (c *ClockReference) url() string {
	if c.URL != "" {
		return c.URL
	}
	return DefaultClockReference
}

// Offset is how far the control plane's clock is from the reference, and
// whether that is known: measured, and recently enough to go by.
func (c *ClockReference) Offset() (time.Duration, bool) {
	if c == nil {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checked.IsZero() || c.failure != "" || time.Since(c.checked) > 3*c.every() {
		return 0, false
	}
	return c.offset, true
}

func (c *ClockReference) every() time.Duration {
	if c.Every > 0 {
		return c.Every
	}
	return 30 * time.Minute
}

// Status is the control plane's clock for the console.
func (c *ClockReference) Status() *ControlClock {
	if c == nil {
		return nil
	}
	off, known := c.Offset()
	c.mu.Lock()
	defer c.mu.Unlock()
	st := &ControlClock{Reference: c.url(), Failure: c.failure}
	if !c.checked.IsZero() {
		now := time.Now()
		at := now.Add(-max(now.Sub(c.checked), 0)).UTC()
		st.CheckedAt = &at
	}
	switch {
	case known:
		ms := off.Milliseconds()
		st.OffsetMS = &ms
		st.Off = absDuration(off) > clockOff
		st.Words = "This control plane's clock is " + offsetWords(off) + " " + c.url() + "."
		if !st.Off {
			st.Words = "This control plane's clock agrees with " + c.url() + "."
		}
	case c.failure != "":
		st.Words = "This control plane's clock could not be checked: " + c.failure + "."
	default:
		st.Words = "This control plane's clock has not been checked yet."
	}
	return st
}

// Run checks now and then every Every until ctx ends.
func (c *ClockReference) Run(ctx context.Context) {
	for {
		if err := c.Check(ctx); err != nil && ctx.Err() == nil {
			c.log().Warn("cannot check this control plane's clock against its reference", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(c.every()):
		}
	}
}

func (c *ClockReference) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.Default()
}

// Check asks the reference once.
func (c *ClockReference) Check(ctx context.Context) error {
	off, err := c.measure(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.checked = time.Now()
	if err != nil {
		c.failure = err.Error()
		return err
	}
	if absDuration(off) > clockOff && absDuration(c.offset) <= clockOff {
		c.log().Warn("this control plane's clock is off", "offset", off.Round(time.Second).String(),
			"reference", c.url())
	}
	c.offset, c.failure = off, ""
	return nil
}

func (c *ClockReference) measure(ctx context.Context) (time.Duration, error) {
	client := c.Client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, c.url(), nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "argus-control")
	sent := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	got := time.Now()
	_ = resp.Body.Close()
	date, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil {
		return 0, fmt.Errorf("%s answered without a Date", c.url())
	}
	// Date is whole seconds, cut down: the reference's time was within the
	// second after it. The midpoint of the round trip is when it was read.
	mid := sent.Add(got.Sub(sent) / 2)
	return mid.Sub(date.Add(500 * time.Millisecond)), nil
}

/* ── Judging a server's clock ───────────────────────────────────────────── */

// clockJudgement is what one server's clock beat comes to.
type clockJudgement struct {
	// State is ok, off, unsynced or unknown.
	State string
	Words string
	// Fix is whether Argus should put it right itself.
	Fix bool
}

// judgeClock judges a clock beat with its offset; vsControl says the offset
// is against the control plane's clock only, the right time being unknown.
func judgeClock(b tunnel.ClockBeat, offset *time.Duration, vsControl bool) clockJudgement {
	var j clockJudgement
	var words []string
	off := offset != nil && absDuration(*offset) > clockOff
	switch {
	case offset == nil:
	case !off:
		words = append(words, "within "+clockOff.String()+" of the right time")
		if vsControl {
			words[0] = "within " + clockOff.String() + " of this control plane's clock"
		}
	case vsControl:
		words = append(words, offsetWords(*offset)+" this control plane's clock, which could not be checked itself")
	default:
		words = append(words, offsetWords(*offset)+" the right time")
	}
	ntpOff := b.NTP != nil && !*b.NTP
	unsynced := b.Synced != nil && !*b.Synced
	switch {
	case ntpOff:
		words = append(words, "network time is off")
	case unsynced:
		words = append(words, "the clock is not synchronised")
	case b.Synced != nil && b.Service != "":
		words = append(words, "kept by "+b.Service)
	}
	if b.Reason != "" && b.NTP == nil && b.Synced == nil {
		words = append(words, b.Reason)
	}
	// A clock within clockOff is right, whatever its time service says: the
	// time is what matters, and a server whose service reads "not
	// synchronised" (chrony without rtcsync, say) while keeping time to the
	// millisecond was flagged, and asked to be put right, for ever. Should
	// it drift, it is off, and then it is flagged and put right.
	unkept := ntpOff || unsynced
	switch {
	case off && !vsControl:
		j.State = "off"
	case unkept && (off || offset == nil):
		j.State = "unsynced"
	case off:
		j.State = "off"
	case offset == nil && b.NTP == nil && b.Synced == nil:
		j.State = "unknown"
	default:
		j.State = "ok"
	}
	j.Fix = b.CanSync && ((off && !vsControl) || (unkept && (off || offset == nil)))
	j.Words = strings.Join(words, "; ")
	if j.Words != "" {
		j.Words = strings.ToUpper(j.Words[:1]) + j.Words[1:] + "."
	}
	return j
}

// offsetWords is "4m10s ahead of" or "3s behind".
func offsetWords(d time.Duration) string {
	way := "ahead of"
	if d < 0 {
		way = "behind"
	}
	d = absDuration(d)
	switch {
	case d >= time.Hour:
		d = d.Round(time.Minute)
	case d >= time.Minute:
		d = d.Round(time.Second)
	default:
		d = d.Round(100 * time.Millisecond)
	}
	return d.String() + " " + way
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

/* ── Heartbeats ─────────────────────────────────────────────────────────── */

// heartbeatClock keeps what the agent on host said about its clock, asks for
// a sync when the clock needs one, and answers with the sync to run. sent is
// the agent's AgentTimeHeader, empty on a heartbeat replayed from its spool:
// such a beat says nothing current about the clock and is only read for how
// a sync went. nil b is an agent older than clock beats.
func (a *API) heartbeatClock(ctx context.Context, host string, b *tunnel.ClockBeat, sent string,
	received time.Time) *tunnel.ClockOrders {
	if b == nil {
		return nil
	}
	if b.Run != nil {
		a.clockRunReported(ctx, host, *b.Run)
	}
	if at, err := time.Parse(time.RFC3339Nano, sent); err == nil && sent != "" {
		offset := at.Sub(received)
		ref, known := a.ClockRef.Offset()
		if known {
			offset += ref
		}
		beat := *b
		beat.Run = nil
		if err := a.store.recordClock(ctx, host, beat, offset, !known, received); err != nil {
			a.log.Error("heartbeat: cannot keep the clock's state", "hostname", host, "error", err)
		}
		if j := judgeClock(beat, &offset, !known); j.Fix {
			a.autoClockSync(ctx, host, j)
		}
	}
	id, err := a.store.clockSyncToSend(ctx, host)
	if err != nil {
		a.log.Error("heartbeat: cannot read the clock sync to send", "hostname", host, "error", err)
		return nil
	}
	if id == "" {
		return nil
	}
	return &tunnel.ClockOrders{Sync: id}
}

// autoClockSync asks for a sync Argus decided on itself, unless one is under
// way or Argus asked for one on this server within clockAutoEvery.
func (a *API) autoClockSync(ctx context.Context, host string, j clockJudgement) {
	recent, err := a.store.clockAutoRecent(ctx, host, time.Now().Add(-clockAutoEvery))
	if err != nil || recent {
		if err != nil {
			a.log.Error("clock: cannot read the last syncs", "hostname", host, "error", err)
		}
		return
	}
	id, assetHost, tags, err := a.store.assetForAgent(ctx, host)
	if err != nil {
		if !errors.Is(err, caduceus.ErrNoRows) {
			a.log.Error("clock: cannot read the server", "hostname", host, "error", err)
		}
		return
	}
	state := RunQueued
	if envOfTags(tags) == EnvProduction && !a.anyoneActs(ctx, KindServerUpkeep, EnvProduction) {
		state = RunAwaitingApproval
	}
	s, err := a.store.createClockSync(ctx, host, assetHost, state, true, clockRequester, j.Words)
	if errors.Is(err, errClockSyncActive) {
		return
	}
	if err != nil {
		a.log.Error("clock: cannot ask for a sync", "hostname", host, "error", err)
		return
	}
	waits := ""
	if state == RunAwaitingApproval {
		waits = " It is a Production server, so it waits for an admin to approve it."
	}
	a.auditDB(ctx, "server.clock_sync_requested", "notice", "argus-control", assetHost,
		"Argus found the clock on "+assetHost+" wrong and asked to put it right (sync "+s.ID+"): "+
			j.Words+waits)
	if state == RunAwaitingApproval {
		a.raiseAlert(ctx, ConsoleAlert{
			Kind: AlertApproval, Severity: "warning", Audience: AudienceAdmins, Actor: clockRequester,
			Title:   "The clock on " + assetHost + " is wrong",
			Detail:  j.Words + " Approve or deny putting it right on the server's Overview, or on Servers › Clocks.",
			Link:    "/assets/" + id,
			Subject: clockSyncSubject(s.ID),
		})
	}
}

// anyoneActs is whether the policy lets anyone act directly on kind in env,
// which is the only rule that lets through something nobody asked for.
func (a *API) anyoneActs(ctx context.Context, kind ApprovalKind, env string) bool {
	cell := cellEnv(kind, env)
	if cell == "" {
		return false
	}
	p, err := a.store.ApprovalPolicy(ctx)
	if err != nil || p.choice(kind, cell) != ChoiceAnyone {
		return false
	}
	locks, err := a.store.ApprovalLocks(ctx)
	return err == nil && lockFor(locks, kind, cell) == nil
}

// clockRunReported records how a sync went, once it ends.
func (a *API) clockRunReported(ctx context.Context, host string, r tunnel.ClockRun) {
	if !tunnel.ValidClockRunID(r.ID) {
		return
	}
	s, ended, err := a.store.recordClockRun(ctx, host, r)
	if err != nil {
		a.log.Error("heartbeat: cannot keep a clock sync's state", "hostname", host, "error", err)
		return
	}
	if !ended {
		return
	}
	who := "asked by " + s.RequestedBy
	if s.DecidedBy != nil {
		who += ", approved by " + *s.DecidedBy
	}
	cmds := ""
	if len(s.Commands) > 0 {
		cmds = " Ran: " + strings.Join(s.Commands, "; ") + "."
	}
	if s.State == RunDone {
		a.auditDB(ctx, "server.clock_synced", "notice", "argus-control", s.AssetHostname,
			"Put the clock on "+s.AssetHostname+" right ("+who+"): "+s.Message+"."+cmds)
		return
	}
	a.auditDB(ctx, "server.clock_sync_failed", "warning", "argus-control", s.AssetHostname,
		"Could not put the clock on "+s.AssetHostname+" right ("+who+"): "+s.Message+"."+cmds)
	a.raiseAlert(ctx, ConsoleAlert{
		Kind: AlertServer, Severity: "warning", Audience: AudienceAdmins, Actor: clockRequester,
		Title:   "The clock on " + s.AssetHostname + " could not be put right",
		Detail:  s.Message,
		Subject: clockSyncSubject(s.ID),
	})
}

func clockSyncSubject(id string) string { return "clock-sync:" + id }

/* ── Store ──────────────────────────────────────────────────────────────── */

// ClockSync is one sync of a server's clock.
type ClockSync struct {
	ID            string     `json:"id"`
	Hostname      string     `json:"hostname"`
	AssetHostname string     `json:"assetHostname"`
	State         string     `json:"state"`
	Auto          bool       `json:"auto"`
	Reason        string     `json:"reason"`
	RequestedBy   string     `json:"requestedBy"`
	RequestedAt   time.Time  `json:"requestedAt"`
	DecidedBy     *string    `json:"decidedBy,omitempty"`
	DecidedAt     *time.Time `json:"decidedAt,omitempty"`
	SentAt        *time.Time `json:"sentAt,omitempty"`
	FinishedAt    *time.Time `json:"finishedAt,omitempty"`
	Message       string     `json:"message"`
	Commands      []string   `json:"commands"`
}

const clockSyncCols = `id::text, hostname, asset_hostname, state, auto, reason, requested_by, requested_at,
	decided_by, decided_at, sent_at, finished_at, message, commands`

func scanClockSync(row rowScanner) (ClockSync, error) {
	var s ClockSync
	var cmds []byte
	err := row.Scan(&s.ID, &s.Hostname, &s.AssetHostname, &s.State, &s.Auto, &s.Reason, &s.RequestedBy,
		&s.RequestedAt, &s.DecidedBy, &s.DecidedAt, &s.SentAt, &s.FinishedAt, &s.Message, &cmds)
	if err != nil {
		return s, err
	}
	_ = json.Unmarshal(cmds, &s.Commands)
	if s.Commands == nil {
		s.Commands = []string{}
	}
	return s, nil
}

var errClockSyncActive = errors.New("a sync of this server's clock is already asked for")

// recordClock keeps a live clock beat and the offset measured with it.
func (s *Store) recordClock(ctx context.Context, host string, b tunnel.ClockBeat, offset time.Duration,
	vsControl bool, at time.Time) error {
	raw, err := json.Marshal(b)
	if err != nil {
		return err
	}
	_, err = s.db(ctx).Exec(ctx, `
		UPDATE agents SET clock = $2::jsonb, clock_offset_ms = $3, clock_vs_control = $4, clock_at = $5
		 WHERE lower(hostname) = lower($1)`, host, raw, offset.Milliseconds(), vsControl, at)
	return err
}

// clockAutoRecent is whether Argus asked to sync host's clock since since,
// or any sync of it is under way.
func (s *Store) clockAutoRecent(ctx context.Context, host string, since time.Time) (bool, error) {
	var n int
	err := s.db(ctx).QueryRow(ctx, `
		SELECT count(*) FROM clock_syncs
		 WHERE lower(hostname) = lower($1)
		   AND ((auto AND requested_at > $2) OR state IN ('awaiting_approval', 'queued', 'running'))`,
		host, since).Scan(&n)
	return n > 0, err
}

func (s *Store) createClockSync(ctx context.Context, host, assetHost, state string, auto bool, by,
	reason string) (ClockSync, error) {
	row := s.db(ctx).QueryRow(ctx, `
		INSERT INTO clock_syncs (hostname, asset_hostname, state, auto, requested_by, reason)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING `+clockSyncCols, host, assetHost, state, auto, by, reason)
	cs, err := scanClockSync(row)
	if err != nil && isUniqueViolation(err) {
		return cs, errClockSyncActive
	}
	return cs, err
}

// clockSyncToSend is the sync host's agent should run, marking it sent; ""
// for none.
func (s *Store) clockSyncToSend(ctx context.Context, host string) (string, error) {
	var id string
	err := s.db(ctx).QueryRow(ctx, `
		UPDATE clock_syncs SET sent_at = COALESCE(sent_at, now()), updated_at = now()
		 WHERE lower(hostname) = lower($1) AND state IN ('queued', 'running')
		RETURNING id::text`, host).Scan(&id)
	if errors.Is(err, caduceus.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// recordClockRun keeps how a sync went; ended is whether this report ended
// it, so it is audited once.
func (s *Store) recordClockRun(ctx context.Context, host string, r tunnel.ClockRun) (ClockSync, bool, error) {
	state := RunRunning
	switch r.State {
	case tunnel.ClockRunDone:
		state = RunDone
	case tunnel.ClockRunFailed:
		state = RunFailed
	}
	cmds, _ := json.Marshal(clipAll(r.Commands, 20, 300))
	row := s.db(ctx).QueryRow(ctx, `
		UPDATE clock_syncs SET state = $3, message = $4, commands = $5::jsonb, updated_at = now(),
		       finished_at = CASE WHEN $3 IN ('done', 'failed') THEN now() ELSE NULL END
		 WHERE id::text = $2 AND lower(hostname) = lower($1) AND state IN ('queued', 'running')
		RETURNING `+clockSyncCols, host, r.ID, state, clip(r.Message, 1000), cmds)
	cs, err := scanClockSync(row)
	if errors.Is(err, caduceus.ErrNoRows) {
		return cs, false, nil
	}
	if err != nil {
		return cs, false, err
	}
	return cs, cs.State == RunDone || cs.State == RunFailed, nil
}

func clipAll(in []string, n, each int) []string {
	out := make([]string, 0, min(len(in), n))
	for i, s := range in {
		if i == n {
			break
		}
		out = append(out, clip(s, each))
	}
	return out
}

// ClockSyncByID reads one sync.
func (s *Store) ClockSyncByID(ctx context.Context, id string) (ClockSync, error) {
	return scanClockSync(s.db(ctx).QueryRow(ctx, `SELECT `+clockSyncCols+` FROM clock_syncs WHERE id::text = $1`, id))
}

// DecideClockSync approves or denies a sync waiting for approval. own lets
// the person who asked decide, where self_approval.go allows it.
func (s *Store) DecideClockSync(ctx context.Context, id, by string, approve, own bool) (ClockSync, error) {
	cs, err := s.ClockSyncByID(ctx, id)
	if err != nil {
		return cs, err
	}
	if cs.State != RunAwaitingApproval {
		return cs, fmt.Errorf("%w: this sync is %s, not waiting for approval", ErrRunState,
			strings.ReplaceAll(cs.State, "_", " "))
	}
	if !own && strings.EqualFold(cs.RequestedBy, by) {
		return cs, errOwnRun{"a sync you asked for is approved by another admin"}
	}
	next := RunDenied
	if approve {
		next = RunQueued
	}
	row := s.db(ctx).QueryRow(ctx, `
		UPDATE clock_syncs SET state = $2, decided_by = $3, decided_at = now(), updated_at = now(),
		       finished_at = CASE WHEN $2 = 'denied' THEN now() ELSE NULL END,
		       message = CASE WHEN $2 = 'denied' THEN 'denied by ' || $3 ELSE message END
		 WHERE id::text = $1 AND state = 'awaiting_approval'
		RETURNING `+clockSyncCols, id, next, by)
	cs, err = scanClockSync(row)
	if errors.Is(err, caduceus.ErrNoRows) {
		return cs, fmt.Errorf("%w: someone decided this sync already", ErrRunState)
	}
	return cs, err
}

// ServerClock is one server's clock, as the console shows it.
type ServerClock struct {
	AssetID     string            `json:"assetId"`
	Hostname    string            `json:"hostname"`
	Alias       string            `json:"alias,omitempty"`
	Agent       string            `json:"agent"`
	ControlHost bool              `json:"controlHost"`
	Production  bool              `json:"production"`
	Beat        *tunnel.ClockBeat `json:"beat"`
	OffsetMS    *int64            `json:"offsetMs"`
	VsControl   bool              `json:"vsControl"`
	At          *time.Time        `json:"at"`
	// State is ok, off, unsynced, unknown, stale (no beat for a while) or
	// none (an agent older than clock beats).
	State string `json:"state"`
	Words string `json:"words"`
	// Sync is the sync under way, or the last one in a day.
	Sync *ClockSync `json:"sync"`
}

// ClocksView is GET /api/v1/clocks.
type ClocksView struct {
	Control *ControlClock `json:"control"`
	Servers []ServerClock `json:"servers"`
	// Wrong counts servers whose clock is off or not synchronised.
	Wrong int `json:"wrong"`
}

// serverClocks reads every server with an agent, its clock and its syncs;
// assetID narrows it to one.
func (s *Store) serverClocks(ctx context.Context, assetID string) ([]ServerClock, error) {
	rows, err := s.db(ctx).Query(ctx, `
		SELECT a.id::text, a.hostname, COALESCE(a.alias, ''), h.name, a.control_host, a.tags,
		       g.clock, g.clock_offset_ms, COALESCE(g.clock_vs_control, false), g.clock_at
		  FROM assets a
		  CROSS JOIN LATERAL (SELECT COALESCE(NULLIF(a.agent_hostname, ''), a.hostname) AS name) h
		  JOIN agents g ON lower(g.hostname) = lower(h.name)
		 WHERE a.archived_at IS NULL AND ($1 = '' OR a.id::text = $1)
		 ORDER BY lower(a.hostname)`, assetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ServerClock
	for rows.Next() {
		var c ServerClock
		var tags []string
		var raw []byte
		if err := rows.Scan(&c.AssetID, &c.Hostname, &c.Alias, &c.Agent, &c.ControlHost, &tags, &raw,
			&c.OffsetMS, &c.VsControl, &c.At); err != nil {
			return nil, err
		}
		c.Production = envOfTags(tags) == EnvProduction
		if len(raw) > 0 {
			var b tunnel.ClockBeat
			if json.Unmarshal(raw, &b) == nil {
				c.Beat = &b
			}
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	syncs, err := s.recentClockSyncs(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	for i := range out {
		c := &out[i]
		if sy, ok := syncs[strings.ToLower(c.Agent)]; ok {
			c.Sync = &sy
		}
		switch {
		case c.Beat == nil:
			c.State, c.Words = "none", "The agent here is too old to report its clock; update it."
		case c.At == nil || now.Sub(*c.At) > clockStale:
			c.State, c.Words = "stale", "Nothing heard about the clock lately: the agent has not reported."
		default:
			var off *time.Duration
			if c.OffsetMS != nil {
				d := time.Duration(*c.OffsetMS) * time.Millisecond
				off = &d
			}
			j := judgeClock(*c.Beat, off, c.VsControl)
			c.State, c.Words = j.State, j.Words
		}
	}
	return out, nil
}

// recentClockSyncs is each agent's sync under way, else its last in a day.
func (s *Store) recentClockSyncs(ctx context.Context) (map[string]ClockSync, error) {
	rows, err := s.db(ctx).Query(ctx, `
		SELECT DISTINCT ON (lower(hostname)) `+clockSyncCols+`
		  FROM clock_syncs
		 WHERE state IN ('awaiting_approval', 'queued', 'running') OR requested_at > now() - interval '1 day'
		 ORDER BY lower(hostname),
		          (state IN ('awaiting_approval', 'queued', 'running')) DESC, requested_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ClockSync{}
	for rows.Next() {
		cs, err := scanClockSync(rows)
		if err != nil {
			return nil, err
		}
		out[strings.ToLower(cs.Hostname)] = cs
	}
	return out, rows.Err()
}

/* ── Routes ─────────────────────────────────────────────────────────────── */

func (a *API) registerClockRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/clocks", a.getClocks)
	mux.HandleFunc("POST /api/v1/assets/{id}/clock/sync", a.postClockSync)
	mux.HandleFunc("POST /api/v1/clock-syncs/{id}/approve", a.postClockSyncDecision(true))
	mux.HandleFunc("POST /api/v1/clock-syncs/{id}/deny", a.postClockSyncDecision(false))
}

// GET /api/v1/clocks[?asset=id]
func (a *API) getClocks(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !seesWholeFleet(sess.Role) {
		writeErr(w, http.StatusForbidden, "server clocks are for administrators, owners and auditors")
		return
	}
	servers, err := a.store.serverClocks(r.Context(), r.URL.Query().Get("asset"))
	if err != nil {
		a.fail(w, "clocks", err)
		return
	}
	v := ClocksView{Control: a.ClockRef.Status(), Servers: servers}
	if v.Servers == nil {
		v.Servers = []ServerClock{}
	}
	for _, c := range v.Servers {
		if c.State == "off" || c.State == "unsynced" {
			v.Wrong++
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, v)
}

// POST /api/v1/assets/{id}/clock/sync
func (a *API) postClockSync(w http.ResponseWriter, r *http.Request) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !a.privileged(w, sess, "putting a server's clock right", "admin", "owner") {
		return
	}
	asset, err := a.store.AssetByID(r.Context(), r.PathValue("id"))
	if err != nil {
		a.failAsset(w, "asset", err)
		return
	}
	clocks, err := a.store.serverClocks(r.Context(), asset.ID)
	if err != nil {
		a.fail(w, "clock", err)
		return
	}
	if len(clocks) == 0 || clocks[0].Beat == nil {
		writeErr(w, http.StatusConflict, "the agent on "+asset.Hostname+" has not reported its clock; "+
			"update it from the server's Agent tab")
		return
	}
	c := clocks[0]
	if !c.Beat.CanSync {
		why := c.Beat.Reason
		if why == "" {
			why = "the agent cannot put the clock right here"
		}
		writeErr(w, http.StatusConflict, why)
		return
	}
	state := RunQueued
	dr := directRuns{}
	if a.runWaits(r.Context(), c.Production, KindServerUpkeep, asset.Tags, sess.Email, asset.Hostname, dr) {
		state = RunAwaitingApproval
	}
	cs, err := a.store.createClockSync(r.Context(), c.Agent, asset.Hostname, state, false, sess.Email, c.Words)
	if errors.Is(err, errClockSyncActive) {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		a.fail(w, "clock sync", err)
		return
	}
	dr.record(r.Context(), a, sess.Email, asset.Hostname, "Put the clock right on "+asset.Hostname)
	waits := ""
	if state == RunAwaitingApproval {
		waits = "; it waits for another admin to approve it"
	}
	a.auditAsset(r, AuditEvent{
		Action: "server.clock_sync_requested", Severity: "notice", ActorEmail: sess.Email, Target: asset.Hostname,
		Detail: "Asked to put the clock on " + asset.Hostname + " right (sync " + cs.ID + ")" + waits + ". " + c.Words,
	})
	if state == RunAwaitingApproval {
		a.raiseAlert(r.Context(), ConsoleAlert{
			Kind: AlertApproval, Severity: "warning", Audience: AudienceAdmins, Actor: sess.Email,
			Title:   sess.Email + " asks to put the clock on " + asset.Hostname + " right",
			Detail:  c.Words + " Approve or deny it on the server's Overview, or on Servers › Clocks.",
			Link:    "/assets/" + asset.ID,
			Subject: clockSyncSubject(cs.ID),
		})
	}
	writeJSON(w, http.StatusAccepted, cs)
}

func (a *API) postClockSyncDecision(approve bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, ok := a.authenticate(r)
		if !ok {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if !a.privileged(w, sess, "approving clock syncs", "admin", "owner") {
			return
		}
		cs, err := a.store.DecideClockSync(r.Context(), r.PathValue("id"), sess.Email, approve, false)
		if errors.Is(err, ErrOwnRequest) {
			confirm, cerr := readConfirmSelf(r)
			if cerr != nil {
				writeErr(w, http.StatusBadRequest, cerr.Error())
				return
			}
			if !a.approveOwn(w, r, sess.Email, approve, runDeciders, false, confirm,
				strings.TrimPrefix(err.Error(), ErrRunState.Error()+": "), "clock sync", cs.AssetHostname) {
				return
			}
			cs, err = a.store.DecideClockSync(r.Context(), r.PathValue("id"), sess.Email, approve, true)
		}
		switch {
		case errors.Is(err, caduceus.ErrNoRows):
			writeErr(w, http.StatusNotFound, "no such clock sync")
			return
		case errors.Is(err, ErrRunState):
			writeErr(w, http.StatusConflict, err.Error())
			return
		case err != nil:
			a.fail(w, "clock sync", err)
			return
		}
		action, verb := "server.clock_sync_approved", "Approved"
		if !approve {
			action, verb = "server.clock_sync_denied", "Denied"
		}
		a.auditAsset(r, AuditEvent{
			Action: action, Severity: "notice", ActorEmail: sess.Email, Target: cs.AssetHostname,
			Detail: fmt.Sprintf("%s putting the clock on %s right, asked by %s.", verb, cs.AssetHostname,
				cs.RequestedBy),
		})
		a.closeAlerts(r.Context(), clockSyncSubject(cs.ID), verb+" by "+sess.Email)
		writeJSON(w, http.StatusOK, cs)
	}
}
