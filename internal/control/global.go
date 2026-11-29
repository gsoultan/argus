package control

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/gsoultan/caduceus"
)

// Global: where Argus itself is managed.
//
// Updates, backups, the control plane's own settings and the list of
// organizations belong to no organization. They used to be reached through
// the default organization, which made whoever ran that organization the
// platform's administrator and made the platform's administrators members of
// that organization's fleet. Global separates the two.
//
// Global is a row in the organization registry with its own schema, so that
// its users sign in, enrol a second factor and switch organizations through
// the same code as everyone else. What makes it different:
//
//   - its users are the platform's: anyone with an enabled account in Global
//     may use the platform routes (platformOwner), and nobody else may;
//   - it holds no servers, people's teams, recordings or agents: scope refuses
//     every change there that is not about the platform (globalAllows);
//   - it is never listed among the organizations, never disabled, and never
//     somewhere a person can be shared into from an organization.
//
// A Global user is in no organization until they add themselves to one with
// a role (JoinOrganization), which that organization's audit log records.
//
// The upgrade that introduces Global creates it and moves the sign-in of the
// default organization's owners and admins into it, with the same password,
// second factor and recovery codes (upgradeToGlobal). Their rows in the
// default organization, and in every organization they were shared into,
// stay, with the same roles, now pointing to Global for the sign-in. Nothing
// else moves: the default organization keeps its id, its schema and every
// row it had, so agents, credentials and recordings are untouched.

// globalSlug is the short name Global is created with, unless an
// organization already answers to it.
const globalSlug = "global"

// errGlobalLastUser refuses removing the only user Global has.
var errGlobalLastUser = errors.New("global must always have at least one user")

// GlobalTenant returns Global, or ErrUnknownTenant before it exists.
func (s *Store) GlobalTenant(ctx context.Context) (*Tenant, error) {
	t, err := scanTenant(s.pool.QueryRow(ctx, `SELECT `+tenantColumns+`
		FROM argus_platform.tenants WHERE global`))
	if errors.Is(err, caduceus.ErrNoRows) {
		return nil, ErrUnknownTenant
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// ensureGlobal creates Global if the registry does not have it yet, then
// runs the one-time move of the platform's administrators into it. Run at
// every start, after every organization's migrations; both steps are
// serialised across replicas and do nothing the second time.
func (s *Store) ensureGlobal(ctx context.Context) error {
	g, err := s.GlobalTenant(ctx)
	if errors.Is(err, ErrUnknownTenant) {
		g, err = s.createGlobal(ctx)
	}
	if err != nil {
		return fmt.Errorf("global: %w", err)
	}
	if err := s.upgradeToGlobal(ctx, g); err != nil {
		return fmt.Errorf("global: move the platform's administrators: %w", err)
	}
	return nil
}

func (s *Store) createGlobal(ctx context.Context) (*Tenant, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('argus_platform.global'))`); err != nil {
		return nil, err
	}
	// Another replica may have made it while this one waited for the lock.
	if t, err := scanTenant(tx.QueryRow(ctx, `SELECT `+tenantColumns+`
		FROM argus_platform.tenants WHERE global`)); err == nil {
		return &t, nil
	} else if !errors.Is(err, caduceus.ErrNoRows) {
		return nil, err
	}
	id, err := newTenantID()
	if err != nil {
		return nil, err
	}
	slug := globalSlug
	for _, try := range []string{globalSlug, "argus-global", "global-" + id[:6]} {
		var taken bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM argus_platform.tenants WHERE slug = $1)`, try).Scan(&taken); err != nil {
			return nil, err
		}
		if !taken {
			slug = try
			break
		}
	}
	t := &Tenant{ID: id, Slug: slug, Name: "Global", Schema: "t_" + id, Global: true}
	if err := createTenantTx(ctx, tx, t, "system"); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	if _, err := s.AppendAudit(WithTenant(ctx, t), AuditEvent{
		Action: "tenant.created", Severity: "notice", ActorEmail: "system", Target: t.Slug,
		Detail: "Global created: where Argus itself is managed. It holds the platform's users " +
			"and no organization's servers, people or recordings.",
	}); err != nil {
		return t, err
	}
	return t, nil
}

// upgradeToGlobal moves the default organization's enabled owners and admins
// into Global, once. The marker row is written in the same transaction as
// the move, so a start that fails half way moves nobody and the next start
// tries again.
func (s *Store) upgradeToGlobal(ctx context.Context, g *Tenant) error {
	var done bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM argus_platform.global_upgrade)`).Scan(&done); err != nil {
		return err
	}
	if done {
		return nil
	}
	def, err := s.TenantByID(ctx, DefaultTenantID)
	if err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('argus_platform.global'))`); err != nil {
		return err
	}
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM argus_platform.global_upgrade)`).Scan(&done); err != nil || done {
		return err
	}
	dschema := caduceus.Identifier{def.Schema}.Sanitize()
	rows, err := tx.Query(ctx, `
		SELECT lower(email), role FROM `+dschema+`.users
		 WHERE role IN ('owner', 'admin') AND disabled_at IS NULL
		   AND password_hash IS NOT NULL AND home_tenant IS NULL
		 ORDER BY lower(email)`)
	if err != nil {
		return err
	}
	type person struct{ email, role string }
	var people []person
	for rows.Next() {
		var p person
		if err := rows.Scan(&p.email, &p.role); err != nil {
			rows.Close()
			return err
		}
		people = append(people, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	moved := make([]string, 0, len(people))
	for _, p := range people {
		if err := moveToGlobalTx(ctx, tx, g, def, p.email, "upgrade"); err != nil {
			return fmt.Errorf("%s: %w", p.email, err)
		}
		moved = append(moved, p.email)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO argus_platform.global_upgrade (moved) VALUES ($1)`, moved); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	for _, p := range people {
		s.auditMovedToGlobal(ctx, g, def, p.email, p.role, "system",
			"at the upgrade that introduced Global")
	}
	return nil
}

// adoptFirstAccount makes the install's first account a Global user too,
// when Global has none: a fresh install, set up after Global was created,
// would otherwise have nobody who can update it.
func (s *Store) adoptFirstAccount(ctx context.Context, email string) error {
	g, err := s.GlobalTenant(ctx)
	if err != nil {
		return err
	}
	src := TenantOf(ctx)
	if src == nil || src.Global {
		return nil
	}
	if src.IsDefault() {
		if src, err = s.TenantByID(ctx, DefaultTenantID); err != nil {
			return err
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('argus_platform.global'))`); err != nil {
		return err
	}
	var any bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM `+
		caduceus.Identifier{g.Schema}.Sanitize()+`.users WHERE password_hash IS NOT NULL)`).Scan(&any); err != nil {
		return err
	}
	if any {
		return nil
	}
	var role string
	if err := tx.QueryRow(ctx, `SELECT role FROM `+caduceus.Identifier{src.Schema}.Sanitize()+
		`.users WHERE lower(email) = $1`, normaliseEmail(email)).Scan(&role); err != nil {
		return err
	}
	if err := moveToGlobalTx(ctx, tx, g, src, normaliseEmail(email), "first account"); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	s.auditMovedToGlobal(ctx, g, src, normaliseEmail(email), role, "system",
		"as the install's first account")
	return nil
}

// moveToGlobalTx moves one person's sign-in from src to Global inside tx.
//
// Global gets a users row carrying their password, second factor and
// recovery codes. src's row keeps its id, role, teams and history and becomes
// a shared row pointing to Global, the shape AddSharedMember gives one. Every
// other organization that had them shared in from src now has them from
// Global, with the same role, and Global allows each one so that nobody
// loses an organization they were in.
//
// Schema-qualified throughout, on the registry's connection, so the whole
// move is one transaction across organizations.
func moveToGlobalTx(ctx context.Context, tx *caduceus.Tx, g, src *Tenant, email, by string) error {
	gs := caduceus.Identifier{g.Schema}.Sanitize()
	ss := caduceus.Identifier{src.Schema}.Sanitize()
	var oldID, role string
	if err := tx.QueryRow(ctx, `SELECT id::text, role FROM `+ss+`.users
		 WHERE lower(email) = $1 AND home_tenant IS NULL AND password_hash IS NOT NULL
		 FOR UPDATE`, email).Scan(&oldID, &role); err != nil {
		return fmt.Errorf("their account in %s: %w", src.Slug, err)
	}
	var newID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO `+gs+`.users (email, display_name, role, password_hash, totp_secret,
		       totp_pending_secret, totp_last_step, mfa_enrolled, mfa_enrolled_at,
		       password_change_required, password_expires_at, sessions_valid_after, created_at)
		SELECT lower(email), display_name, 'owner', password_hash, totp_secret,
		       totp_pending_secret, totp_last_step, mfa_enrolled, mfa_enrolled_at,
		       password_change_required, password_expires_at, sessions_valid_after, created_at
		  FROM `+ss+`.users WHERE id = $1
		ON CONFLICT (email) DO NOTHING
		RETURNING id::text`, oldID).Scan(&newID); err != nil {
		if errors.Is(err, caduceus.ErrNoRows) {
			return errors.New("global already has an account for this address")
		}
		return fmt.Errorf("their account in Global: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO `+gs+`.recovery_codes (user_id, code_hash, created_at, used_at)
		SELECT $1::uuid, code_hash, created_at, used_at FROM `+ss+`.recovery_codes WHERE user_id = $2::uuid`,
		newID, oldID); err != nil {
		return fmt.Errorf("move recovery codes: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM `+ss+`.recovery_codes WHERE user_id = $1::uuid`, oldID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE `+ss+`.users
		   SET home_tenant = $2, password_hash = NULL, password_change_required = false,
		       password_expires_at = NULL, totp_secret = NULL, totp_pending_secret = NULL,
		       mfa_enrolled_at = NULL, shareable = false
		 WHERE id = $1::uuid`, oldID, g.ID); err != nil {
		return fmt.Errorf("point %s to Global: %w", src.Slug, err)
	}

	// Every organization src had allowed to have them: the same rows there,
	// now pointing to Global, and Global allowing each.
	rows, err := tx.Query(ctx, `
		SELECT t.id, t.schema_name FROM argus_platform.share_allowances a
		  JOIN argus_platform.tenants t ON t.id = a.tenant_id
		 WHERE a.email = $1 AND a.home_tenant = $2`, email, src.ID)
	if err != nil {
		return err
	}
	type other struct{ id, schema string }
	var others []other
	for rows.Next() {
		var o other
		if err := rows.Scan(&o.id, &o.schema); err != nil {
			rows.Close()
			return err
		}
		others = append(others, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, o := range others {
		if !validSchemaName(o.schema) && o.id != DefaultTenantID {
			continue
		}
		if _, err := tx.Exec(ctx, `UPDATE `+caduceus.Identifier{o.schema}.Sanitize()+`.users
			   SET home_tenant = $2 WHERE lower(email) = $1 AND home_tenant = $3`,
			email, g.ID, src.ID); err != nil {
			return fmt.Errorf("point organization %s to Global: %w", o.id, err)
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO argus_platform.share_allowances (email, home_tenant, tenant_id, granted_by, granted_at)
		SELECT email, $2, tenant_id, granted_by, granted_at FROM argus_platform.share_allowances
		 WHERE email = $1 AND home_tenant = $3 AND tenant_id <> $2
		ON CONFLICT DO NOTHING`, email, g.ID, src.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM argus_platform.share_allowances
		 WHERE email = $1 AND home_tenant = $2`, email, src.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO argus_platform.share_allowances (email, home_tenant, tenant_id, granted_by)
		VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`, email, g.ID, src.ID, by); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE argus_platform.memberships SET home_tenant = $2
		 WHERE email = $1 AND home_tenant = $3`, email, g.ID, src.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO argus_platform.memberships (email, tenant_id, home_tenant) VALUES ($1, $2, $2)
		ON CONFLICT (email, tenant_id) DO UPDATE SET home_tenant = EXCLUDED.home_tenant`,
		email, g.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO argus_platform.global_grants (email, granted_by, from_tenant, from_role)
		VALUES ($1, $2, $3, $4) ON CONFLICT (email) DO NOTHING`, email, by, src.ID, role); err != nil {
		return err
	}
	return nil
}

// auditMovedToGlobal records a move in Global's chain and in the
// organization the person came from. After the commit: an audit write that
// fails is logged, and the move stands.
func (s *Store) auditMovedToGlobal(ctx context.Context, g, src *Tenant, email, role, actor, when string) {
	if _, err := s.AppendAudit(WithTenant(ctx, g), AuditEvent{
		Action: "global.user_added", Severity: "notice", ActorEmail: actor, Target: email,
		Detail: email + " became one of Global's users " + when + ", with the password and second " +
			"factor they had in " + src.Name + " (" + src.Slug + ").",
	}); err != nil {
		s.logAuditFailure(err)
	}
	if _, err := s.AppendAudit(WithTenant(ctx, src), AuditEvent{
		Action: "user.moved_to_global", Severity: "notice", ActorEmail: actor, Target: email,
		Detail: email + "'s sign-in moved to Global " + when + ". They keep the " + role +
			" role here; their password and second factor are the same and now live in Global.",
	}); err != nil {
		s.logAuditFailure(err)
	}
}

func (s *Store) logAuditFailure(err error) {
	slog.Default().Error("audit append failed", "error", err)
}

/* ── Global's users ──────────────────────────────────────────────────────── */

// GlobalUser is one row of Global › Users.
type GlobalUser struct {
	Email       string           `json:"email"`
	DisplayName string           `json:"displayName"`
	MFAEnrolled bool             `json:"mfaEnrolled"`
	Disabled    bool             `json:"disabled"`
	GrantedAt   time.Time        `json:"grantedAt"`
	GrantedBy   string           `json:"grantedBy"`
	FromRole    string           `json:"fromRole,omitempty"`
	FromOrg     *OrgRef          `json:"fromOrg,omitempty"`
	Roles       []GlobalUserRole `json:"roles"`
}

// OrgRef names an organization.
type OrgRef struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// GlobalUserRole is one organization a Global user is in, and as what.
type GlobalUserRole struct {
	OrgRef
	Role string `json:"role"`
}

// GlobalUsers lists Global's enabled users and the organizations each is in.
// ctx must be scoped to Global.
func (s *Store) GlobalUsers(ctx context.Context) ([]GlobalUser, error) {
	g := TenantOf(ctx)
	if g == nil || !g.Global {
		return nil, errNoTenant
	}
	rows, err := s.db(ctx).Query(ctx, `
		SELECT lower(u.email), u.display_name, u.mfa_enrolled_at IS NOT NULL, u.created_at,
		       COALESCE(gg.granted_by, ''), COALESCE(gg.granted_at, u.created_at),
		       COALESCE(gg.from_tenant, ''), COALESCE(gg.from_role, '')
		  FROM users u
		  LEFT JOIN argus_platform.global_grants gg ON gg.email = lower(u.email)
		 WHERE u.disabled_at IS NULL AND u.password_hash IS NOT NULL
		 ORDER BY lower(u.display_name), lower(u.email)`)
	if err != nil {
		return nil, err
	}
	var out []GlobalUser
	var from []string
	for rows.Next() {
		var u GlobalUser
		var created time.Time
		var fromID string
		if err := rows.Scan(&u.Email, &u.DisplayName, &u.MFAEnrolled, &created,
			&u.GrantedBy, &u.GrantedAt, &fromID, &u.FromRole); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, u)
		from = append(from, fromID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if from[i] != "" {
			if t, err := s.tenantByIDOrDefault(ctx, from[i]); err == nil {
				out[i].FromOrg = &OrgRef{ID: t.ID, Slug: t.Slug, Name: t.Name}
			}
		}
		out[i].Roles = []GlobalUserRole{}
		list, err := s.OrganizationsFor(ctx, out[i].Email)
		if err != nil {
			return nil, err
		}
		for _, m := range list {
			if m.Global {
				continue
			}
			out[i].Roles = append(out[i].Roles, GlobalUserRole{
				OrgRef: OrgRef{ID: m.ID, Slug: m.Slug, Name: m.Name}, Role: m.Role})
		}
	}
	return out, nil
}

// CreateGlobalUser gives Global a new user with their own password. ctx
// must be scoped to Global. They are in no organization until they join one.
func (s *Store) CreateGlobalUser(ctx context.Context, email, name, password, by string) error {
	g := TenantOf(ctx)
	if g == nil || !g.Global {
		return errNoTenant
	}
	email = normaliseEmail(email)
	if a, err := s.Account(ctx, email); err == nil && !a.Disabled {
		return ErrAccountExists
	}
	if _, err := s.CreateAccountWith(ctx, NewAccount{
		Email: email, DisplayName: strings.TrimSpace(name), Role: "owner", Password: password,
	}); err != nil {
		return err
	}
	// Re-adding someone who was removed turns their account back on.
	if _, err := s.db(ctx).Exec(ctx, `UPDATE users SET disabled_at = NULL, disabled_by = NULL
		 WHERE lower(email) = $1`, email); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO argus_platform.global_grants (email, granted_by, granted_at) VALUES ($1, $2, now())
		ON CONFLICT (email) DO UPDATE SET granted_by = EXCLUDED.granted_by, granted_at = now(),
		       from_tenant = '', from_role = ''`, email, by)
	return err
}

// RemoveGlobalUser disables a Global user's account. Their sign-in lives in
// Global, so it stops working everywhere, including in every organization
// they joined; those organizations keep their rows and history. Refused for
// the last one, so Global is never left without anyone to update Argus.
func (s *Store) RemoveGlobalUser(ctx context.Context, email, by string) error {
	g := TenantOf(ctx)
	if g == nil || !g.Global {
		return errNoTenant
	}
	email = normaliseEmail(email)
	tx, err := s.db(ctx).Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('argus_platform.global_users'))`); err != nil {
		return err
	}
	var others int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM users
		 WHERE disabled_at IS NULL AND password_hash IS NOT NULL AND lower(email) <> $1`, email).Scan(&others); err != nil {
		return err
	}
	if others == 0 {
		return errGlobalLastUser
	}
	tag, err := tx.Exec(ctx, `UPDATE users SET disabled_at = now(), disabled_by = $2,
		       sessions_valid_after = now()
		 WHERE lower(email) = $1 AND disabled_at IS NULL`, email, by)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNoAccount
	}
	return tx.Commit(ctx)
}

// IsGlobalUser reports whether email has an enabled account in Global.
func (s *Store) IsGlobalUser(ctx context.Context, email string) (bool, error) {
	g, err := s.GlobalTenant(ctx)
	if errors.Is(err, ErrUnknownTenant) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	a, err := s.Account(WithTenant(ctx, g), email)
	if errors.Is(err, ErrNoAccount) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !a.Disabled && !a.Shared() && a.PasswordHash != "", nil
}

// JoinOrganization adds a Global user to target with role, signing in with
// their Global account. ctx must be scoped to Global. Returns the row target
// now has for them.
func (s *Store) JoinOrganization(ctx context.Context, email string, target *Tenant, role, by string) (*Account, error) {
	g := TenantOf(ctx)
	if g == nil || !g.Global {
		return nil, errNoTenant
	}
	if target.Global {
		return nil, ErrUnknownTenant
	}
	if _, err := s.AllowShare(ctx, by, email, target); err != nil {
		return nil, err
	}
	a, _, err := s.AddSharedMember(WithTenant(ctx, target), SharedMember{
		Email: email, Role: role, HomeSlug: g.Slug,
	})
	if err != nil {
		return nil, err
	}
	return a, nil
}

// LeaveOrganization takes a Global user out of target: Global stops allowing
// it and target's row for them is switched off, keeping its history.
func (s *Store) LeaveOrganization(ctx context.Context, email string, target *Tenant, by string) error {
	g := TenantOf(ctx)
	if g == nil || !g.Global {
		return errNoTenant
	}
	tctx := WithTenant(ctx, target)
	a, err := s.Account(tctx, email)
	if err != nil || a.HomeTenant != g.ID || a.Disabled {
		return ErrNotMember
	}
	// SetAccountDisabledBy refuses taking away an organization's last owner
	// or admin; checked before the allowance goes, so a refusal changes nothing.
	if err := s.SetAccountDisabledBy(tctx, email, true, by); err != nil {
		return err
	}
	if err := s.RevokeShare(ctx, email, target); err != nil && !errors.Is(err, ErrAlreadyInState) {
		return err
	}
	return nil
}

// CredentialsContext is the context in which email's password and second
// factor are kept: Global for one of its users, the organization they
// belong to for anyone else. For the recovery commands on the host, which
// must change a password where it is checked, not on a row that points
// elsewhere.
func (s *Store) CredentialsContext(ctx context.Context, email string) (context.Context, error) {
	if ok, err := s.IsGlobalUser(ctx, email); err != nil {
		return nil, err
	} else if ok {
		g, err := s.GlobalTenant(ctx)
		if err != nil {
			return nil, err
		}
		return WithTenant(ctx, g), nil
	}
	return s.homeContext(ctx, email)
}

// GlobalContext scopes ctx to Global, for what the platform does on its own
// (an update finishing, an outage found) and records in Global's audit log.
// Before Global exists, as in a store that failed to create it, the default
// organization, where those events used to go.
func (s *Store) GlobalContext(ctx context.Context) context.Context {
	if g, err := s.GlobalTenant(ctx); err == nil {
		return WithTenant(ctx, g)
	}
	return PlatformContext(ctx)
}
