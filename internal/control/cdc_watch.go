package control

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The change capture watch (plans/cdc-watch/design.md).

Every few minutes each Postgres server's agent is asked, through a cdc job,
for its replication slots: who reads each one now, how much WAL each keeps,
and how much room is left where the WAL lives. A slot belongs to the server,
not to one database, so the watch works per server (asset and port), and
every database of that server shows the same slots.

What it does with a reading:

  - remembers each slot's last reader, so a slot nobody reads still says
    who used to read it, and since when nobody has;
  - works out how fast each slot's WAL grows, and so how long until the disk
    is full;
  - rings the bell for admins once for a slot nobody has read for idle_min,
    or that keeps more than keep_gb, and as critical for one Postgres has
    marked lost (its reader can never resume). When the reader is back the
    alert closes, and a note says so;
  - rings once, critical, when the disk is less than full_h from full and
    slots are what fills it;
  - with the disk guard on, and only then, drops the slot that keeps the most
    WAL among those nobody has read for guard_idle_h, once the disk is less
    than guard_full_h from full. One slot a round: the next reading says
    whether that was enough.

The slots of the streaming replicas Argus made (argus_replica_*) are shown
but never rung for or dropped here: the replica watch looks after them.
*/

const (
	// CDCWatchInterval is how often the servers are asked.
	CDCWatchInterval = 5 * time.Minute
	// cdcGoneKeep is how long a slot that has gone keeps its row.
	cdcGoneKeep = 7 * 24 * time.Hour
	// cdcFullFloor is how much WAL the slots must keep between them before
	// a disk that is filling is theirs to answer for.
	cdcFullFloor = 1 << 30
	// cdcGroupMax bounds the databases of one server asked in a round.
	cdcGroupMax = 20
	// cdcReplicaPrefix begins the slots of replicas Argus made.
	cdcReplicaPrefix = "argus_replica_"
)

// CDCSettings is when the watch rings the bell for one server, and whether
// it may drop a slot by itself.
type CDCSettings struct {
	IdleMin    int  `json:"idleMin"`
	KeepGB     int  `json:"keepGb"`
	FullH      int  `json:"fullH"`
	Guard      bool `json:"guard"`
	GuardFullH int  `json:"guardFullH"`
	GuardIdleH int  `json:"guardIdleH"`
	// Autofix lets Argus start a stopped SQL Server capture or cleanup job,
	// or SQL Server Agent, by itself.
	Autofix bool `json:"autofix"`
	// AwayPct is how much of a SQL Server retention window a reader may be
	// away before the bell rings.
	AwayPct int        `json:"awayPct"`
	By      string     `json:"by,omitempty"`
	At      *time.Time `json:"at,omitempty"`
}

// DefaultCDCSettings is what a server starts with.
var DefaultCDCSettings = CDCSettings{IdleMin: 30, KeepGB: 10, FullH: 24, GuardFullH: 2, GuardIdleH: 24, Autofix: true, AwayPct: 50}

// Validate says what is wrong with s, or nil.
func (s CDCSettings) Validate() error {
	switch {
	case s.IdleMin < 5 || s.IdleMin > 10080:
		return fmt.Errorf("ring after a slot has had no reader for 5 minutes to 7 days")
	case s.KeepGB < 1 || s.KeepGB > 100000:
		return fmt.Errorf("the WAL a slot may keep is 1 GB or more")
	case s.FullH < 1 || s.FullH > 720:
		return fmt.Errorf("warn of a full disk 1 hour to 30 days ahead")
	case s.GuardFullH < 1 || s.GuardFullH > 48:
		return fmt.Errorf("the disk guard acts 1 to 48 hours before the disk is full")
	case s.GuardIdleH < 1 || s.GuardIdleH > 720:
		return fmt.Errorf("the disk guard drops only a slot nobody has read for 1 hour to 30 days")
	case s.AwayPct < 10 || s.AwayPct > 100:
		return fmt.Errorf("a reader counts as away after 10%% to 100%% of the retention window")
	}
	return nil
}

// CDCServer is one watched Postgres server, as the console shows it.
type CDCServer struct {
	AssetID    string      `json:"assetId"`
	Port       int         `json:"port"`
	Hostname   string      `json:"hostname"`
	Settings   CDCSettings `json:"settings"`
	WatchedAt  *time.Time  `json:"watchedAt,omitempty"`
	WatchError string      `json:"watchError,omitempty"`
	Version    string      `json:"version,omitempty"`
	WalLevel   string      `json:"walLevel,omitempty"`
	MaxSlots   int         `json:"maxSlots"`
	KeepLimit  int64       `json:"keepLimitBytes"`
	Standbys   int         `json:"standbys"`
	InRecovery bool        `json:"inRecovery"`
	WalFree    int64       `json:"walFreeBytes"`
	WalDisk    int64       `json:"walDiskBytes"`
	Unkeyed    []string    `json:"unkeyed"`
	// HoursLeft is how long until the disk is full at the slots' rate;
	// nil when the slots are not growing.
	HoursLeft *float64  `json:"hoursLeft,omitempty"`
	Slots     []CDCSlot `json:"slots"`
	// FullAlerted says the disk-full alert is open.
	FullAlerted bool `json:"-"`
	// ConnsAlerted says the "connections nearly full" alert is open
	// (cdc_conns.go).
	ConnsAlerted bool `json:"-"`
}

// CDCSlot is one slot with its history.
type CDCSlot struct {
	Name          string `json:"name"`
	Type          string `json:"type"`
	Plugin        string `json:"plugin,omitempty"`
	Database      string `json:"database,omitempty"`
	Active        bool   `json:"active"`
	WalStatus     string `json:"walStatus,omitempty"`
	RetainedBytes int64  `json:"retainedBytes"`
	LagBytes      int64  `json:"lagBytes"`
	Failover      *bool  `json:"failover,omitempty"`
	SpillBytes    int64  `json:"spillBytes,omitempty"`
	ReaderApp     string `json:"readerApp,omitempty"`
	ReaderAddr    string `json:"readerAddr,omitempty"`
	ReaderUser    string `json:"readerUser,omitempty"`
	// ReaderHost is the Argus server at ReaderAddr, when there is one.
	ReaderHost string     `json:"readerHost,omitempty"`
	FirstSeen  time.Time  `json:"firstSeen"`
	LastReadAt *time.Time `json:"lastReadAt,omitempty"`
	IdleSince  *time.Time `json:"idleSince,omitempty"`
	GrowthBPH  int64      `json:"growthBph"`
	Alerted    string     `json:"alerted,omitempty"`
	QuietUntil *time.Time `json:"quietUntil,omitempty"`
	QuietBy    string     `json:"quietBy,omitempty"`
	GoneAt     *time.Time `json:"goneAt,omitempty"`
	// Replica says the slot is a streaming replica's Argus made.
	Replica bool `json:"replica,omitempty"`
	// The reader's connection at the last reading that saw one: how far
	// its WAL sender is behind, how much it has read since it connected,
	// and how long ago that was (cdc_catchup.go).
	SentBehindBytes int64 `json:"sentBehindBytes"`
	ReadBytes       int64 `json:"readBytes"`
	ReaderAgeS      int64 `json:"readerAgeS"`
	// Restarts counts the readings that found a new connection while the
	// confirmed position stood still, since RestartsSince.
	Restarts      int        `json:"restarts"`
	RestartsSince *time.Time `json:"restartsSince,omitempty"`
	// CatchUp is worked out for the panel: set while the reader is
	// catching up.
	CatchUp *CDCCatchUp `json:"catchUp,omitempty"`

	prevRetained *int64
	prevAt       *time.Time
	readerStart  string
	confirmedPos int64
}

// cdcKey names a watched server.
type cdcKey struct {
	AssetID string
	Port    int
}

// RunCDCWatch watches every organization's servers until ctx ends.
func (a *API) RunCDCWatch(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		err := a.store.ForEachTenant(ctx, func(tctx context.Context, _ *Tenant) {
			a.WatchCDC(tctx, time.Now().UTC())
		})
		if err != nil {
			a.log.Error("cdc watch", "error", err)
		}
	}
}

// WatchCDC reads every server once, for the organization on ctx.
func (a *API) WatchCDC(ctx context.Context, now time.Time) {
	dbs, err := a.store.Databases(ctx, "")
	if err != nil {
		a.log.Error("cdc watch: cannot list databases", "error", err)
		return
	}
	for key, group := range cdcGroups(dbs) {
		mu := cdcLock(tenantIDOf(ctx), key)
		mu.Lock()
		a.watchCDCServer(ctx, key, group, now)
		mu.Unlock()
	}
	for key, group := range cdcLogGroups(dbs) {
		mu := cdcLock(tenantIDOf(ctx), key)
		mu.Lock()
		a.watchCDCLog(ctx, key, group, now)
		mu.Unlock()
	}
	for _, db := range dbs {
		if db.Engine != tunnel.EngineMSSQL {
			continue
		}
		mu := cdcLock(tenantIDOf(ctx), cdcKey{db.ID, 0})
		mu.Lock()
		a.watchCDCMS(ctx, db, now)
		mu.Unlock()
	}
}

// cdcGroups puts the Postgres databases together by server, each server's
// in name order.
func cdcGroups(dbs []Database) map[cdcKey][]Database {
	out := map[cdcKey][]Database{}
	for _, d := range dbs {
		if d.Engine != tunnel.EnginePostgres && d.Engine != "" {
			continue
		}
		k := cdcKey{d.AssetID, d.Port}
		out[k] = append(out[k], d)
	}
	for k := range out {
		sort.Slice(out[k], func(i, j int) bool { return out[k][i].Name < out[k][j].Name })
	}
	return out
}

// WatchCDCOf reads db's server now, for the console's refresh.
func (a *API) WatchCDCOf(ctx context.Context, db Database) error {
	if db.Engine == tunnel.EngineMSSQL {
		a.watchCDCMS(ctx, db, time.Now().UTC())
		return nil
	}
	dbs, err := a.store.Databases(ctx, db.AssetID)
	if err != nil {
		return err
	}
	k := cdcKey{db.AssetID, db.Port}
	if db.Engine == tunnel.EngineMySQL || db.Engine == tunnel.EngineMongoDB {
		a.watchCDCLog(ctx, k, cdcLogGroups(dbs)[k], time.Now().UTC())
		return nil
	}
	a.watchCDCServer(ctx, k, cdcGroups(dbs)[k], time.Now().UTC())
	return nil
}

// cdcJob runs one change capture step on db's server.
func (a *API) cdcJob(ctx context.Context, db Database, g tunnel.GrantCDC) (*tunnel.PGCDCStatus, error) {
	octx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	res, err := a.replicaJob(octx, "system", db, tunnel.GrantBackup{Job: tunnel.BackupJobCDC, CDC: &g, Reason: "cdc " + g.Op}, nil)
	if err != nil {
		return nil, err
	}
	if !res.OK {
		return nil, fmt.Errorf("%s", res.Error)
	}
	if res.CDC == nil {
		return nil, fmt.Errorf("the agent on %s did not answer the change capture step; it may be older than this console", db.Hostname)
	}
	return res.CDC, nil
}

func (a *API) watchCDCServer(ctx context.Context, key cdcKey, group []Database, now time.Time) {
	if len(group) == 0 {
		return
	}
	if err := a.store.ensureCDCServer(ctx, key); err != nil {
		a.log.Error("cdc watch: cannot record the server", "asset", key.AssetID, "error", err)
		return
	}
	var (
		reading *tunnel.PGCDCStatus
		via     Database
		unkeyed []string
		lastErr error
	)
	for i, db := range group {
		if i >= cdcGroupMax {
			break
		}
		if !db.TunnelConnected {
			lastErr = fmt.Errorf("the agent on %s is not connected", db.Hostname)
			continue
		}
		st, err := a.cdcJob(ctx, db, tunnel.GrantCDC{Op: tunnel.CDCStatus})
		if err != nil {
			lastErr = err
			continue
		}
		if reading == nil {
			reading, via = st, db
		}
		for _, t := range st.Unkeyed {
			unkeyed = append(unkeyed, db.Name+": "+t)
		}
	}
	if reading == nil {
		// Not knowing is not idle: the last reading stays, marked as old.
		msg := "no database on this server could be read"
		if lastErr != nil {
			msg = lastErr.Error()
		}
		_ = a.store.setCDCError(ctx, key, msg)
		return
	}
	reading.Unkeyed = unkeyed

	srv, err := a.store.cdcServer(ctx, key)
	if err != nil {
		a.log.Error("cdc watch: cannot read the server", "asset", key.AssetID, "error", err)
		return
	}
	slots := cdcMerge(srv.Slots, reading.Slots, now)
	srv.Slots = slots
	srv.WalFree, srv.WalDisk = reading.WalFreeBytes, reading.WalDiskBytes
	hours := cdcHoursLeft(srv)
	link := "/databases/" + via.ID + "?panel=cdc"
	host := via.Hostname

	for i := range slots {
		sl := &slots[i]
		if sl.GoneAt != nil {
			if sl.Alerted != "" {
				a.closeAlerts(ctx, cdcSlotSubject(key, sl.Name), "The slot is gone")
				sl.Alerted = ""
			}
			continue
		}
		want := cdcWant(*sl, srv.Settings, now)
		if want == sl.Alerted {
			continue
		}
		subject := cdcSlotSubject(key, sl.Name)
		if sl.Alerted != "" {
			a.closeAlerts(ctx, subject, cdcClosedWhy(*sl))
		}
		switch want {
		case "":
			title := fmt.Sprintf("Slot %s on %s is read again", sl.Name, host)
			if !sl.Active {
				title = fmt.Sprintf("Slot %s on %s no longer needs you", sl.Name, host)
			}
			a.raiseAlert(ctx, ConsoleAlert{Kind: AlertData, Severity: "info", Audience: AudienceAdmins,
				Title: title, Detail: cdcReaderWords(*sl) + ", " + bytesWords(sl.RetainedBytes) + " kept.", Link: link})
			a.auditDB(ctx, "db.cdc_slot_ok", "notice", "system", host, title+".")
		default:
			sev, title, detail := cdcAlertText(*sl, srv.Settings, host, hours, now)
			a.raiseAlert(ctx, ConsoleAlert{Kind: AlertData, Severity: sev, Audience: AudienceAdmins,
				Title: title, Detail: detail, Link: link, Subject: subject})
			a.auditDB(ctx, "db.cdc_slot_"+want, "warning", "system", host, title+". "+detail)
		}
		sl.Alerted = want
	}

	// The disk.
	full := hours != nil && *hours < float64(srv.Settings.FullH) && cdcKept(slots) >= cdcFullFloor
	fullSubject := "cdc-full:" + key.AssetID + ":" + fmt.Sprint(key.Port)
	switch {
	case full && !srv.FullAlerted:
		title := fmt.Sprintf("The disk on %s fills with WAL in about %s", host, hoursWords(*hours))
		detail := fmt.Sprintf("Replication slots keep %s of WAL, and %s is left. When the disk is full, Postgres stops. "+
			"Bring their readers back, or drop the slots nobody needs.", bytesWords(cdcKept(slots)), bytesWords(srv.WalFree))
		a.raiseAlert(ctx, ConsoleAlert{Kind: AlertData, Severity: "critical", Audience: AudienceAdmins,
			Title: title, Detail: detail, Link: link, Subject: fullSubject})
		a.auditDB(ctx, "db.cdc_disk_filling", "warning", "system", host, title+". "+detail)
		srv.FullAlerted = true
	case !full && srv.FullAlerted:
		a.closeAlerts(ctx, fullSubject, "The disk is no longer filling with WAL")
		srv.FullAlerted = false
	}

	// The connections, from an agent new enough to read them.
	a.watchConns(ctx, key, via, &srv, reading.Conns)

	// The disk guard, only when an admin turned it on.
	if victim := cdcGuardVictim(srv, hours, now); victim != nil {
		a.cdcGuardDrop(ctx, via, srv, victim, hours, link)
	}

	if err := a.store.saveCDCReading(ctx, key, reading, srv, now); err != nil {
		a.log.Error("cdc watch: cannot record", "asset", key.AssetID, "error", err)
	}
}

// cdcGuardDrop drops victim for the disk guard, and says so loudly.
func (a *API) cdcGuardDrop(ctx context.Context, via Database, srv CDCServer, victim *CDCSlot, hours *float64, link string) {
	host := via.Hostname
	_, err := a.cdcJob(ctx, via, tunnel.GrantCDC{Op: tunnel.CDCDropSlot, Slot: victim.Name})
	if err != nil {
		title := fmt.Sprintf("The disk guard could not drop slot %s on %s", victim.Name, host)
		a.raiseAlert(ctx, ConsoleAlert{Kind: AlertData, Severity: "critical", Audience: AudienceAdmins,
			Title: title, Detail: err.Error(), Link: link})
		a.auditDB(ctx, "db.cdc_guard_failed", "warning", "system", host, title+": "+err.Error())
		return
	}
	idle := "never read"
	if victim.IdleSince != nil {
		idle = "no reader since " + victim.IdleSince.UTC().Format("2006-01-02 15:04 MST")
	}
	title := fmt.Sprintf("The disk guard dropped slot %s on %s", victim.Name, host)
	detail := fmt.Sprintf("The disk was about %s from full. %s kept %s (%s; %s). Its reader must take a new snapshot if it comes back. "+
		"The guard is on for this server; an admin turns it off in Change capture settings.",
		hoursWords(*hours), victim.Name, bytesWords(victim.RetainedBytes), cdcReaderWords(*victim), idle)
	a.raiseAlert(ctx, ConsoleAlert{Kind: AlertData, Severity: "critical", Audience: AudienceAdmins,
		Title: title, Detail: detail, Link: link})
	a.auditDB(ctx, "db.cdc_guard_drop", "warning", "system", host, title+". "+detail)
	now := time.Now().UTC()
	victim.GoneAt = &now
}

// cdcMerge folds a reading into what was known: slots seen now are
// updated, slots no longer there are marked gone, and gone ones past
// cdcGoneKeep fall off.
func cdcMerge(known []CDCSlot, seen []tunnel.PGCDCSlot, now time.Time) []CDCSlot {
	byName := map[string]CDCSlot{}
	for _, k := range known {
		byName[k.Name] = k
	}
	out := make([]CDCSlot, 0, len(seen)+len(known))
	here := map[string]bool{}
	for _, s := range seen {
		here[s.Name] = true
		prev, had := byName[s.Name]
		out = append(out, cdcNext(prev, had, s, now))
	}
	for _, k := range known {
		if here[k.Name] {
			continue
		}
		if k.GoneAt == nil {
			t := now
			k.GoneAt = &t
			k.Active = false
		}
		if now.Sub(*k.GoneAt) < cdcGoneKeep {
			out = append(out, k)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// cdcNext is a slot after one reading, from what was known of it.
func cdcNext(prev CDCSlot, had bool, s tunnel.PGCDCSlot, now time.Time) CDCSlot {
	n := prev
	if !had || prev.GoneAt != nil {
		// A slot made again under an old name is a new slot.
		n = CDCSlot{Name: s.Name, FirstSeen: now}
	}
	n.Type, n.Plugin, n.Database = s.Type, s.Plugin, s.Database
	n.Active, n.WalStatus, n.RetainedBytes, n.LagBytes = s.Active, s.WalStatus, s.RetainedBytes, s.LagBytes
	n.Failover, n.SpillBytes = s.Failover, s.SpillBytes
	n.Replica = strings.HasPrefix(s.Name, cdcReplicaPrefix)
	if s.Active {
		// The reader now; kept when it goes.
		if s.ReaderApp != "" || s.ReaderAddr != "" || s.ReaderUser != "" {
			n.ReaderApp, n.ReaderAddr, n.ReaderUser = s.ReaderApp, s.ReaderAddr, s.ReaderUser
		}
		t := now
		n.LastReadAt, n.IdleSince = &t, nil
		n.SentBehindBytes, n.ReadBytes, n.ReaderAgeS = s.SentBehindBytes, s.ReadBytes, s.ReaderAgeS
	} else if n.IdleSince == nil {
		// Idle since it was last seen read, or since now for a slot never
		// seen read.
		t := now
		if n.LastReadAt != nil {
			t = *n.LastReadAt
		}
		n.IdleSince = &t
	}
	// Growth from the last reading, when there was one a minute or more ago.
	if n.prevAt != nil && n.prevRetained != nil {
		if d := now.Sub(*n.prevAt); d >= time.Minute {
			n.GrowthBPH = int64(float64(s.RetainedBytes-*n.prevRetained) * float64(time.Hour) / float64(d))
		}
	} else if !had {
		n.GrowthBPH = 0
	}
	r, t := s.RetainedBytes, now
	n.prevRetained, n.prevAt = &r, &t
	cdcCountRestarts(&n, s, now)
	n.CatchUp = cdcCatchUp(n)
	return n
}

// cdcWant is the alert a slot should have open: lost, loop (its reader
// keeps starting over), idle, or none.
func cdcWant(s CDCSlot, set CDCSettings, now time.Time) string {
	if s.Replica || s.GoneAt != nil {
		return ""
	}
	if s.WalStatus == "lost" {
		return "lost"
	}
	// Nobody expects a reader to start over for ever, so quiet does not
	// hide it.
	if cdcLooping(s) {
		return "loop"
	}
	if s.QuietUntil != nil && now.Before(*s.QuietUntil) {
		return ""
	}
	idleFor := time.Duration(0)
	if !s.Active && s.IdleSince != nil {
		idleFor = now.Sub(*s.IdleSince)
	}
	if !s.Active && idleFor >= time.Duration(set.IdleMin)*time.Minute {
		return "idle"
	}
	if s.RetainedBytes >= int64(set.KeepGB)<<30 {
		return "idle"
	}
	return ""
}

// cdcKept is the WAL the slots keep between them. Slots share WAL, so
// this is the largest, not the sum.
func cdcKept(slots []CDCSlot) int64 {
	var m int64
	for _, s := range slots {
		if s.GoneAt == nil && s.RetainedBytes > m {
			m = s.RetainedBytes
		}
	}
	return m
}

// cdcHoursLeft is how long until the disk under pg_wal is full at the rate
// the slots' WAL grows, or nil when it is not growing or was not measured.
// Slots keep overlapping WAL, so the fastest-growing slot sets the rate.
func cdcHoursLeft(srv CDCServer) *float64 {
	if srv.WalDisk <= 0 {
		return nil
	}
	var rate int64
	for _, s := range srv.Slots {
		if s.GoneAt == nil && s.GrowthBPH > rate {
			rate = s.GrowthBPH
		}
	}
	if rate <= 0 {
		return nil
	}
	h := float64(srv.WalFree) / float64(rate)
	return &h
}

// cdcGuardVictim is the slot the disk guard drops now, or nil: with the
// guard on and the disk about to fill, the slot keeping the most WAL among
// those nobody has read for guard_idle_h.
func cdcGuardVictim(srv CDCServer, hours *float64, now time.Time) *CDCSlot {
	if !srv.Settings.Guard || hours == nil || *hours >= float64(srv.Settings.GuardFullH) {
		return nil
	}
	var victim *CDCSlot
	for i := range srv.Slots {
		s := &srv.Slots[i]
		if s.GoneAt != nil || s.Active || s.Replica || s.IdleSince == nil {
			continue
		}
		if now.Sub(*s.IdleSince) < time.Duration(srv.Settings.GuardIdleH)*time.Hour {
			continue
		}
		if victim == nil || s.RetainedBytes > victim.RetainedBytes {
			victim = s
		}
	}
	return victim
}

func cdcSlotSubject(k cdcKey, slot string) string {
	return fmt.Sprintf("cdc-slot:%s:%d:%s", k.AssetID, k.Port, slot)
}

func cdcClosedWhy(s CDCSlot) string {
	switch {
	case s.GoneAt != nil:
		return "The slot is gone"
	case s.Alerted == "loop" && !cdcLooping(s):
		return "Its reader confirmed again"
	case s.Active:
		return "Read again"
	}
	return "No longer needs you"
}

// cdcReaderWords names who reads, or last read, a slot.
func cdcReaderWords(s CDCSlot) string {
	who := ""
	if s.ReaderApp != "" || s.ReaderAddr != "" {
		who = cdcReaderName(s.ReaderApp, s.Name, s.Type, s.Plugin)
	}
	if s.ReaderAddr != "" {
		if who != "" {
			who += " at "
		}
		who += s.ReaderAddr
	}
	if who == "" {
		return "never seen read"
	}
	if s.Active {
		return "read by " + who
	}
	return "last read by " + who
}

// cdcAlertText words an alert for s.
func cdcAlertText(s CDCSlot, set CDCSettings, host string, hours *float64, now time.Time) (sev, title, detail string) {
	left := ""
	if hours != nil {
		left = fmt.Sprintf(" At this rate the disk is full in about %s, and then Postgres stops.", hoursWords(*hours))
	}
	if s.WalStatus == "lost" {
		return "critical", fmt.Sprintf("Slot %s on %s is lost: its reader can never resume", s.Name, host),
			fmt.Sprintf("Postgres removed WAL the slot still needed (%s). Whatever reads it must take a new snapshot. "+
				"Drop the slot once its reader has been set up again, or if nobody needs it.", cdcReaderWords(s))
	}
	sev = "warning"
	if hours != nil && *hours < float64(set.FullH) {
		sev = "critical"
	}
	if t, d, ok := cdcCatchUpAlert(s, host, now); ok {
		return sev, t, d + left
	}
	if !s.Active && s.IdleSince != nil {
		title = fmt.Sprintf("Slot %s on %s has had no reader for %s", s.Name, host, durationWords(now.Sub(*s.IdleSince)))
	} else {
		title = fmt.Sprintf("Slot %s on %s keeps %s of WAL", s.Name, host, bytesWords(s.RetainedBytes))
	}
	detail = fmt.Sprintf("It keeps %s of WAL (%s).%s Bring its reader back, or drop the slot if nobody needs it.",
		bytesWords(s.RetainedBytes), cdcReaderWords(s), left)
	return sev, title, detail
}

func hoursWords(h float64) string {
	switch {
	case h < 1:
		return fmt.Sprintf("%d minutes", max(1, int(h*60)))
	case h < 48:
		return fmt.Sprintf("%.0f hours", h)
	}
	return fmt.Sprintf("%.0f days", h/24)
}

func durationWords(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%d minutes", max(1, int(d.Minutes())))
	case d < 48*time.Hour:
		h := int(d.Hours())
		m := int(d.Minutes()) - h*60
		if m == 0 {
			return fmt.Sprintf("%d h", h)
		}
		return fmt.Sprintf("%d h %d m", h, m)
	}
	return fmt.Sprintf("%d days", int(d.Hours()/24))
}
