package control

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gsoultan/caduceus"
)

// Services: what an organization has beyond Assets.
//
// Assets (servers, terminals, desktops, file transfer, approvals, teams,
// recordings, audit) is always on and is all a new organization starts with.
// Everything else is a service a platform administrator switches on per
// organization. When a service is off its pages are hidden and its routes
// answer 404 (serviceGate), as if the feature did not exist.
//
// The switches live in argus_platform.tenant_services, one row per service
// that is on. The upgrade that introduced them switched on, once per
// organization, every service it already used (backfillServices), so an
// existing install sees exactly what it saw before.

// Service names one switchable part of Argus.
type Service string

const (
	ServiceDatabases Service = "databases"
	ServiceBrokers   Service = "brokers"
	ServiceCloud     Service = "cloud"
	ServiceSecrets   Service = "secrets"
	ServiceWebsites  Service = "websites"
	ServiceNetworks  Service = "networks"
)

// AllServices is every service, in the order the console lists them.
var AllServices = []Service{ServiceDatabases, ServiceBrokers, ServiceCloud, ServiceSecrets, ServiceWebsites, ServiceNetworks}

// Valid reports whether s is a service Argus knows.
func (s Service) Valid() bool { return slices.Contains(AllServices, s) }

// Title is how the console names it.
func (s Service) Title() string {
	switch s {
	case ServiceDatabases:
		return "Databases"
	case ServiceBrokers:
		return "Brokers"
	case ServiceCloud:
		return "Cloud"
	case ServiceSecrets:
		return "Secrets"
	case ServiceWebsites:
		return "Websites"
	case ServiceNetworks:
		return "Networks & VPN"
	}
	return string(s)
}

// ErrServiceInUse refuses switching a service off while something still uses it.
type ErrServiceInUse struct {
	Service Service
	Items   []UsageItem
}

func (e *ErrServiceInUse) Error() string {
	parts := make([]string, 0, len(e.Items))
	for _, it := range e.Items {
		parts = append(parts, strconv.Itoa(it.Count)+" "+it.What)
	}
	return e.Service.Title() + " is still in use: " + strings.Join(parts, ", ") +
		". It can be switched off once these are removed."
}

// UsageItem is one kind of thing a service holds, and how many.
type UsageItem struct {
	What  string `json:"what"`
	Count int    `json:"count"`
}

// usageProbe counts one kind of thing a service holds. table is checked to
// exist first, so a probe run against a schema an older version left
// (`services plan` before upgrading) counts nothing rather than failing.
type usageProbe struct {
	what  string
	table string
	// live counts what blocks switching the service off.
	live string
	// ever, when set, counts what makes the upgrade switch the service on
	// even though nothing live remains (closed requests, revoked tokens).
	ever string
}

// brokerEngines is the SQL list of the engines that are Brokers, the same
// set as isBrokerEngine.
const brokerEngines = `('rabbitmq', 'kafka', 'nats')`

var serviceProbes = map[Service][]usageProbe{
	ServiceDatabases: {
		{what: "databases", table: "databases",
			live: `SELECT count(*) FROM databases WHERE engine NOT IN ` + brokerEngines},
		{what: "database backups", table: "database_backups",
			ever: `SELECT count(*) FROM database_backups`},
	},
	ServiceBrokers: {
		{what: "brokers", table: "databases",
			live: `SELECT count(*) FROM databases WHERE engine IN ` + brokerEngines},
	},
	ServiceCloud: {
		{what: "cloud accounts", table: "cloud_accounts",
			live: `SELECT count(*) FROM cloud_accounts`},
	},
	ServiceSecrets: {
		{what: "secrets servers", table: "secrets_servers",
			live: `SELECT count(*) FROM secrets_servers`},
		{what: "app tokens", table: "secret_apps",
			live: `SELECT count(*) FROM secret_apps WHERE revoked_at IS NULL`,
			ever: `SELECT count(*) FROM secret_apps`},
		{what: "open requests", table: "secret_read_requests",
			live: `SELECT count(*) FROM secret_read_requests WHERE state = 'pending'`,
			ever: `SELECT count(*) FROM secret_read_requests`},
	},
	ServiceWebsites: {
		{what: "website checks", table: "checks",
			live: `SELECT count(*) FROM checks WHERE kind = 'website'`},
		{what: "website checks", table: "website_checks",
			ever: `SELECT count(*) FROM website_checks`},
	},
	ServiceNetworks: {
		{what: "WireGuard networks", table: "wg_networks",
			live: `SELECT count(*) FROM wg_networks`},
		{what: "IPsec links", table: "ipsec_links",
			live: `SELECT count(*) FROM ipsec_links`},
		{what: "staff VPN devices", table: "wg_staff_devices",
			live: `SELECT count(*) FROM wg_staff_devices`},
		{what: "Cloudflare accounts", table: "cloudflare_accounts",
			live: `SELECT count(*) FROM cloudflare_accounts`},
	},
}

// Usage is what one service holds in one organization.
type Usage struct {
	Service Service     `json:"service"`
	Items   []UsageItem `json:"items"`
	// Ever is true when the organization has used it at some point, which
	// is what the upgrade goes by.
	Ever bool `json:"-"`
}

// Live is the number of things that stop the service being switched off.
func (u Usage) Live() int {
	n := 0
	for _, it := range u.Items {
		n += it.Count
	}
	return n
}

// ServiceUsage counts what each service holds in ctx's organization.
func (s *Store) ServiceUsage(ctx context.Context) (map[Service]Usage, error) {
	db := s.db(ctx)
	out := make(map[Service]Usage, len(AllServices))
	for _, svc := range AllServices {
		u := Usage{Service: svc, Items: []UsageItem{}}
		for _, p := range serviceProbes[svc] {
			var exists bool
			if err := db.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, p.table).Scan(&exists); err != nil {
				return nil, fmt.Errorf("%s: %w", svc, err)
			}
			if !exists {
				continue
			}
			if p.live != "" {
				var n int
				if err := db.QueryRow(ctx, p.live).Scan(&n); err != nil {
					return nil, fmt.Errorf("%s: %w", svc, err)
				}
				if n > 0 {
					u.Ever = true
					u.Items = append(u.Items, UsageItem{What: p.what, Count: n})
				}
			}
			if p.ever != "" && !u.Ever {
				var n int
				if err := db.QueryRow(ctx, p.ever).Scan(&n); err != nil {
					return nil, fmt.Errorf("%s: %w", svc, err)
				}
				u.Ever = n > 0
			}
		}
		out[svc] = u
	}
	return out, nil
}

// ServiceState is one service's switch in one organization.
type ServiceState struct {
	Service   Service    `json:"service"`
	Title     string     `json:"title"`
	On        bool       `json:"on"`
	EnabledAt *time.Time `json:"enabledAt,omitempty"`
	EnabledBy string     `json:"enabledBy,omitempty"`
	// Source is "upgrade" when the upgrade switched it on, "platform" when a
	// platform administrator did.
	Source string `json:"source,omitempty"`
}

// TenantServices is the switch of every service for organization id.
func (s *Store) TenantServices(ctx context.Context, id string) ([]ServiceState, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT service, enabled_at, enabled_by, source
		  FROM argus_platform.tenant_services WHERE tenant_id = $1`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	on := map[Service]ServiceState{}
	for rows.Next() {
		var (
			st  ServiceState
			at  time.Time
			svc string
		)
		if err := rows.Scan(&svc, &at, &st.EnabledBy, &st.Source); err != nil {
			return nil, err
		}
		st.Service, st.On, st.EnabledAt = Service(svc), true, &at
		on[st.Service] = st
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]ServiceState, 0, len(AllServices))
	for _, svc := range AllServices {
		st, ok := on[svc]
		if !ok {
			st = ServiceState{Service: svc}
		}
		st.Title = svc.Title()
		out = append(out, st)
	}
	return out, nil
}

// enabledServices is the set of services that are on for organization id.
func (s *Store) enabledServices(ctx context.Context, id string) (map[Service]bool, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT service FROM argus_platform.tenant_services WHERE tenant_id = $1`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	on := map[Service]bool{}
	for rows.Next() {
		var svc string
		if err := rows.Scan(&svc); err != nil {
			return nil, err
		}
		on[Service(svc)] = true
	}
	return on, rows.Err()
}

// SetService switches svc on or off for organization t, and records it in
// the organization's chain and the platform's. Switching off is refused while
// the service is still in use, so nothing anyone relies on disappears from
// under them; it deletes nothing either way.
func (s *Store) SetService(ctx context.Context, t *Tenant, svc Service, on bool, by string) error {
	if !svc.Valid() {
		return fmt.Errorf("no service is called %q", svc)
	}
	if t.Global {
		return errors.New("Global holds no services: it is where Argus itself is managed")
	}
	tctx := WithTenant(ctx, t)
	if !on {
		usage, err := s.ServiceUsage(tctx)
		if err != nil {
			return err
		}
		if u := usage[svc]; u.Live() > 0 {
			return &ErrServiceInUse{Service: svc, Items: u.Items}
		}
	}
	var (
		tag caduceus.CommandTag
		err error
	)
	if on {
		tag, err = s.pool.Exec(ctx, `
			INSERT INTO argus_platform.tenant_services (tenant_id, service, enabled_by, source)
			VALUES ($1, $2, $3, 'platform') ON CONFLICT DO NOTHING`, t.ID, string(svc), by)
	} else {
		tag, err = s.pool.Exec(ctx, `
			DELETE FROM argus_platform.tenant_services WHERE tenant_id = $1 AND service = $2`, t.ID, string(svc))
	}
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return nil // already so: nothing to record
	}
	action, verb := "service.enabled", "switched on"
	if !on {
		action, verb = "service.disabled", "switched off"
	}
	detail := svc.Title() + " " + verb + " for " + t.Name + " (" + t.Slug + ") by the platform."
	if _, err := s.AppendAudit(tctx, AuditEvent{
		Action: action, Severity: "notice", ActorEmail: by, Target: string(svc), Detail: detail,
	}); err != nil {
		return err
	}
	if g, err := s.GlobalTenant(ctx); err == nil && g != nil {
		if _, err := s.AppendAudit(WithTenant(ctx, g), AuditEvent{
			Action: action, Severity: "notice", ActorEmail: by, Target: t.Slug, Detail: detail,
		}); err != nil {
			s.logAuditFailure(err)
		}
	}
	return nil
}

// ServicePlan is what the upgrade switches on for one organization, and why.
type ServicePlan struct {
	Tenant  Tenant             `json:"tenant"`
	Done    bool               `json:"done"`
	On      []Service          `json:"on"`
	Reasons map[Service]string `json:"reasons"`
	Err     string             `json:"error,omitempty"`
}

// planServices decides what the upgrade switches on for t: every service for
// the default organization, and for any other every service it has ever used. When it cannot tell, every service, because a menu shown
// that need not be is easy to fix and one hidden looks like lost data.
func (s *Store) planServices(ctx context.Context, t *Tenant) ServicePlan {
	p := ServicePlan{Tenant: *t, Reasons: map[Service]string{}}
	if t.IsDefault() {
		// The install's own organization, the only one most installs have:
		// nobody above it to ask, so it has everything. Platform
		// administrators can switch off what it does not use.
		p.On = slices.Clone(AllServices)
		for _, svc := range AllServices {
			p.Reasons[svc] = "the install's own organization has every service"
		}
		return p
	}
	usage, err := s.ServiceUsage(WithTenant(ctx, t))
	if err != nil {
		p.Err = err.Error()
		p.On = slices.Clone(AllServices)
		for _, svc := range AllServices {
			p.Reasons[svc] = "could not check what is in use, so switched on to be safe"
		}
		return p
	}
	for _, svc := range AllServices {
		u := usage[svc]
		if !u.Ever {
			continue
		}
		p.On = append(p.On, svc)
		if len(u.Items) == 0 {
			p.Reasons[svc] = "used before"
			continue
		}
		parts := make([]string, 0, len(u.Items))
		for _, it := range u.Items {
			parts = append(parts, strconv.Itoa(it.Count)+" "+it.What)
		}
		p.Reasons[svc] = strings.Join(parts, ", ")
	}
	return p
}

// PlanServices is what the upgrade would switch on, per organization, read
// without changing anything: `argus-control services plan`. An organization
// already done says so.
func (s *Store) PlanServices(ctx context.Context) ([]ServicePlan, error) {
	list, err := s.Tenants(ctx)
	if err != nil {
		return nil, err
	}
	var doneTable bool
	if err := s.pool.QueryRow(ctx,
		`SELECT to_regclass('argus_platform.services_upgrade') IS NOT NULL`).Scan(&doneTable); err != nil {
		return nil, err
	}
	out := make([]ServicePlan, 0, len(list))
	for i := range list {
		t := &list[i]
		if t.Global {
			continue
		}
		if t.IsDefault() {
			t = defaultTenantFrom(t)
		}
		p := s.planServices(ctx, t)
		if doneTable {
			if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM argus_platform.services_upgrade WHERE tenant_id = $1)`,
				t.ID).Scan(&p.Done); err != nil {
				return nil, err
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// backfillServices switches on, once per organization, every service it
// already uses. Runs at every start; an organization with a row in
// services_upgrade is never looked at again, so a service an administrator
// later switches off stays off. Organizations created after the upgrade get
// that row when they are created, and start with Assets alone.
func (s *Store) backfillServices(ctx context.Context) error {
	list, err := s.Tenants(ctx)
	if err != nil {
		return err
	}
	for i := range list {
		t := &list[i]
		if t.Global {
			continue
		}
		if t.IsDefault() {
			t = defaultTenantFrom(t)
		}
		var done bool
		if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM argus_platform.services_upgrade WHERE tenant_id = $1)`,
			t.ID).Scan(&done); err != nil {
			return err
		}
		if done {
			continue
		}
		if err := s.applyServicePlan(ctx, s.planServices(ctx, t)); err != nil {
			return fmt.Errorf("services for organization %s: %w", t.Slug, err)
		}
	}
	return nil
}

// applyServicePlan writes p in one transaction, marker included.
//
// It writes nothing to the organization's audit chain: an upgrade must leave
// the chain exactly as it was (TestMigrationsApplyToAPopulatedDatabase). Each
// switch it made says source 'upgrade', and the marker row keeps the list.
func (s *Store) applyServicePlan(ctx context.Context, p ServicePlan) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `INSERT INTO argus_platform.services_upgrade (tenant_id, enabled, failed, detail)
		VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
		p.Tenant.ID, servicesText(p.On), p.Err != "", p.Err)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return nil // another control server got there first
	}
	for _, svc := range p.On {
		if _, err := tx.Exec(ctx, `
			INSERT INTO argus_platform.tenant_services (tenant_id, service, enabled_by, source)
			VALUES ($1, $2, 'upgrade', 'upgrade') ON CONFLICT DO NOTHING`, p.Tenant.ID, string(svc)); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	return nil
}

func servicesText(list []Service) []string {
	out := make([]string, len(list))
	for i, s := range list {
		out[i] = string(s)
	}
	return out
}

// markServicesDone is called inside the transaction that creates an
// organization: it starts with Assets alone, and the upgrade never runs on it.
func markServicesDone(ctx context.Context, tx *caduceus.Tx, id string) error {
	_, err := tx.Exec(ctx, `INSERT INTO argus_platform.services_upgrade (tenant_id, enabled, failed, detail)
		VALUES ($1, '{}', false, 'created after services existed') ON CONFLICT DO NOTHING`, id)
	return err
}

// ServicesUpgradeFailures lists the organizations whose upgrade could not
// check what was in use and switched every service on instead, for the
// warning on Platform › Organizations.
func (s *Store) ServicesUpgradeFailures(ctx context.Context) (map[string]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT tenant_id, detail FROM argus_platform.services_upgrade WHERE failed`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, d string
		if err := rows.Scan(&id, &d); err != nil {
			return nil, err
		}
		out[id] = d
	}
	return out, rows.Err()
}

/* ── The cache the gate reads ──────────────────────────────────────────── */

// serviceCacheTTL is how long a control server trusts what it last read. A
// switch made on this server is seen at once; one made on another control
// server within this long.
const serviceCacheTTL = 10 * time.Second

// serviceCache holds each organization's switches. Keyed by organization id,
// which comes from the registry (scope resolved it), never from input, and
// bounded by the number of organizations.
type serviceCache struct {
	mu sync.Mutex
	m  map[string]serviceEntry
}

type serviceEntry struct {
	on map[Service]bool
	at time.Time
}

func (c *serviceCache) get(id string, now time.Time) (map[Service]bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[id]
	if !ok || now.Sub(e.at) > serviceCacheTTL {
		return nil, false
	}
	return e.on, true
}

func (c *serviceCache) put(id string, on map[Service]bool, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]serviceEntry{}
	}
	c.m[id] = serviceEntry{on: on, at: now}
}

func (c *serviceCache) forget(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, id)
}
