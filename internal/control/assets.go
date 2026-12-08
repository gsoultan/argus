package control

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gsoultan/caduceus"
)

/*
The inventory, as the console owns it.

An asset exists because an administrator entered it here, and a person reaches
one because an administrator assigned it to them. Both facts live in this
package: the gateway reads them, it does not hold them.

Assignment is permission to ask, not permission to have. An elevated principal
still needs an approved access request behind it — see authorize_routes.go.
*/

// assetSelect is the one place the asset column list is written.
//
// Shared by every read so a column added to one query cannot go missing from
// another; scanAsset below is its other half and the two change together.
const assetSelect = `
	SELECT a.id::text, a.hostname, a.address, a.port, a.protocol, a.os, a.tags,
	       a.group_name, a.source, a.credential_ref, a.domain,
	       a.credential_mode, a.credential_rotated_at, a.rotation_interval_days,
	       a.host_key_state, a.host_key_fingerprint, a.host_key_pinned_at,
	       a.health, a.last_checked_at, a.principals,
	       a.agent_state, a.agent_last_seen_at, a.bypass_posture,
	       a.unmanaged_key_count, a.agent_console_only,
	       a.direct_ssh, a.agent_direct_ssh, a.agent_personal_accounts, a.direct_ssh_accounts,
	       a.desktop_mode, a.kind, a.control_mode, a.control_needs_approval, a.connect_ask,
	       COALESCE(a.agent_hostname, ''), a.control_host, a.alias,
	       EXISTS (SELECT 1 FROM agent_credentials c
	                WHERE lower(c.hostname) IN (lower(a.hostname), lower(a.agent_hostname))
	                  AND c.revoked_at IS NULL
	                  AND c.tunnel_seen_at > now() - interval '90 seconds') -- tunnelFreshFor
	FROM assets a`

func scanAsset(rows *caduceus.Rows) (Asset, error) {
	var a Asset
	err := rows.Scan(&a.ID, &a.Hostname, &a.Address, &a.Port, &a.Protocol, &a.OS,
		&a.Tags, &a.GroupName, &a.Source, &a.CredentialRef, &a.Domain,
		&a.CredentialMode, &a.CredentialRotatedAt, &a.RotationIntervalDays,
		&a.HostKeyState, &a.HostKeyFingerprint, &a.HostKeyPinnedAt,
		&a.Health, &a.LastCheckedAt, &a.Principals,
		&a.AgentState, &a.AgentLastSeenAt, &a.BypassPosture, &a.UnmanagedKeyCount,
		&a.AgentConsoleOnly, &a.DirectSSH, &a.AgentDirectSSH, &a.AgentPersonalAccounts, &a.DirectSSHAccounts,
		&a.DesktopMode, &a.Kind, &a.ControlMode, &a.ControlNeedsApproval, &a.ConnectAsk, &a.AgentHostname,
		&a.ControlHost, &a.Alias, &a.TunnelConnected)
	return a, err
}

// ErrAssetNotFound means no live asset has that id.
var ErrAssetNotFound = errors.New("asset not found")

// ErrInvalidAsset carries what an administrator has to change to be allowed.
type ErrInvalidAsset struct{ Reason string }

func (e ErrInvalidAsset) Error() string { return e.Reason }

/* ── Input ───────────────────────────────────────────────────────────────── */

// AssetInput is what the console submits to create or replace an asset.
//
// Deliberately not the Asset type. Everything an agent or a gateway reports —
// host-key state, agent liveness, bypass posture, unmanaged keys — is observed,
// and letting the console write those fields would let an administrator declare
// a host verified rather than have it verified.
type AssetInput struct {
	Hostname string `json:"hostname"`
	// Alias is the name the console shows in place of the hostname: free
	// text, any language, or empty to show the hostname. A label only; see
	// 077_asset_alias.sql.
	Alias      string   `json:"alias"`
	Address    string   `json:"address"`
	Port       int      `json:"port"`
	Protocol   string   `json:"protocol"`
	OS         string   `json:"os"`
	Tags       []string `json:"tags"`
	GroupName  string   `json:"groupName"`
	Principals []string `json:"principals"`

	CredentialMode string `json:"credentialMode"`
	// CredentialRef names a file (SSH) or a directory (RDP) inside the
	// gateway's vault. A name, never a path: see validate below for why.
	CredentialRef string `json:"credentialRef"`
	Domain        string `json:"domain"`
	// DesktopMode is how a server's desktop opens. On a Windows server,
	// "rdp" through its own Remote Desktop, or "screen", sharing the console
	// without it. On a Linux or Mac server (SSH), "screen" offers its screen
	// beside the terminal and "rdp", the default, offers none.
	DesktopMode string `json:"desktopMode"`
	// Kind is "server", "workstation" (a laptop or PC someone sits at,
	// stored and opened as a server is) or "android". A device is reached over the agent
	// tunnel like a Windows server set to screen sharing, so it is stored
	// as protocol rdp with desktop mode screen, whatever was sent.
	Kind string `json:"kind"`
	// ControlMode is "attended" or "unattended"; ControlNeedsApproval makes
	// the "control" principal need an approved access request. Devices only.
	ControlMode          string `json:"controlMode"`
	ControlNeedsApproval bool   `json:"controlNeedsApproval"`
	// ConnectAsk is empty or null to follow the type's rule, or never, ask
	// or tell. Not for a device, whose app asks as its control mode says.
	ConnectAsk *string `json:"connectAsk"`

	RotationIntervalDays *int `json:"rotationIntervalDays"`
}

// Device principals: a device has no accounts, so these two are fixed.
// "view" watches the screen and plays nothing; "control" drives it.
const (
	DeviceView    = "view"
	DeviceControl = "control"
)

var (
	// A DNS name, and nothing that could be read as anything else.
	reHostname = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
	// Hostname characters plus what a bracketed IPv6 literal needs: Asset.Addr
	// joins with a colon, so `[::1]` is the form that survives it.
	reAddress = regexp.MustCompile(`^[A-Za-z0-9.:\[\]_-]{1,253}$`)
	// An account name on the target. No colon: the SSH user string and the RDP
	// cookie are both `principal:target`, so a principal containing one would
	// be parsed as something else entirely.
	rePrincipal = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	// A vault entry name. No separator, no dot-dot, nothing that leaves the
	// directory it is resolved against.
	reCredentialRef = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	reTag           = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)
	reDomain        = regexp.MustCompile(`^[A-Za-z0-9.-]{1,253}$`)
)

const (
	maxPrincipals = 64
	maxTags       = 16
	maxAlias      = 64
)

// normalise trims, defaults and validates, returning the input as it will be
// stored. Rejections name the field and what would be accepted, because a
// refusal an administrator cannot act on just becomes a support ticket.
func (in AssetInput) normalise() (AssetInput, error) {
	bad := func(format string, args ...any) (AssetInput, error) {
		return AssetInput{}, ErrInvalidAsset{Reason: fmt.Sprintf(format, args...)}
	}

	in.Hostname = strings.ToLower(strings.TrimSpace(in.Hostname))
	in.Address = strings.TrimSpace(in.Address)
	in.Protocol = strings.ToLower(strings.TrimSpace(in.Protocol))
	in.CredentialMode = strings.TrimSpace(in.CredentialMode)
	in.CredentialRef = strings.TrimSpace(in.CredentialRef)
	in.Domain = strings.TrimSpace(in.Domain)
	in.DesktopMode = strings.ToLower(strings.TrimSpace(in.DesktopMode))
	in.OS = strings.TrimSpace(in.OS)
	in.GroupName = strings.TrimSpace(in.GroupName)
	in.Kind = strings.ToLower(strings.TrimSpace(in.Kind))
	in.ControlMode = strings.ToLower(strings.TrimSpace(in.ControlMode))
	in.Alias = strings.Join(strings.Fields(in.Alias), " ")
	if utf8.RuneCountInString(in.Alias) > maxAlias {
		return bad("the alias must be at most %d characters", maxAlias)
	}
	for _, r := range in.Alias {
		if !unicode.IsPrint(r) {
			return bad("the alias must be plain text, without control characters")
		}
	}
	if strings.EqualFold(in.Alias, strings.TrimSpace(in.Hostname)) {
		// The same name twice says nothing; the hostname is shown anyway.
		in.Alias = ""
	}

	if in.ConnectAsk != nil {
		v := strings.ToLower(strings.TrimSpace(*in.ConnectAsk))
		switch v {
		case "":
			in.ConnectAsk = nil
		case ConnectNever, ConnectAsk, ConnectTell:
			in.ConnectAsk = &v
		default:
			return bad("before connecting must be never, ask or tell")
		}
	}
	if in.Kind == "android" && in.ConnectAsk != nil {
		return bad("a device's app asks as its control mode says; it has no before-connecting setting")
	}

	switch in.Kind {
	case "", "server", "workstation":
		if in.Kind == "" {
			in.Kind = "server"
		}
		// "attended" without approval is what every server and workstation
		// is stored with, so an edit form that sends the asset back as it
		// read it must not be refused for it. Only a setting that would mean
		// something on a device is.
		if (in.ControlMode != "" && in.ControlMode != "attended") || in.ControlNeedsApproval {
			return bad("control mode and approval apply to a device, not a %s", in.Kind)
		}
		in.ControlMode = "attended"
	case "android":
		// A device opens the way a shared Windows console does, and the
		// rest of the row says so, so every path that reads protocol and
		// desktop mode treats it right without knowing about devices.
		in.Protocol, in.DesktopMode, in.CredentialMode = "rdp", "screen", "injected-password"
		in.Domain = ""
		if in.ControlMode == "" {
			in.ControlMode = "attended"
		}
		if in.ControlMode != "attended" && in.ControlMode != "unattended" {
			return bad("control mode must be attended or unattended")
		}
		if len(dedupe(in.Principals)) == 0 {
			in.Principals = []string{DeviceView, DeviceControl}
		}
		for _, p := range in.Principals {
			if p = strings.TrimSpace(p); p != "" && p != DeviceView && p != DeviceControl {
				return bad("a device has no accounts: its principals are %s and %s", DeviceView, DeviceControl)
			}
		}
	default:
		return bad("kind must be server, workstation or android")
	}

	if !reHostname.MatchString(in.Hostname) {
		return bad("hostname must be a DNS name: letters, digits, dots and hyphens")
	}
	if in.Address == "" {
		in.Address = in.Hostname
	}
	if !reAddress.MatchString(in.Address) {
		return bad("address must be a hostname or an IP; write an IPv6 literal in brackets, as [::1]")
	}

	switch in.Protocol {
	case "":
		in.Protocol = "ssh"
	case "ssh", "rdp":
	default:
		return bad("protocol must be ssh or rdp")
	}

	if in.Port == 0 {
		in.Port = 22
		if in.Protocol == "rdp" {
			in.Port = 3389
		}
	}
	if in.Port < 1 || in.Port > 65535 {
		return bad("port must be between 1 and 65535")
	}

	if in.GroupName == "" {
		in.GroupName = "ungrouped"
	}

	// Credential mode and protocol are not independent. A certificate is an SSH
	// construct and the gateway has no password path for SSH, so three of the
	// six combinations cannot open a session — better refused here than
	// discovered by an operator whose connection fails at the target.
	if in.CredentialMode == "" {
		if in.Protocol == "rdp" {
			in.CredentialMode = "injected-password"
		} else {
			in.CredentialMode = "injected-key"
		}
	}
	switch {
	case in.Protocol == "ssh" && in.CredentialMode == "injected-password":
		return bad("SSH assets use an injected key or a certificate; there is no password path")
	case in.Protocol == "rdp" && in.CredentialMode != "injected-password":
		return bad("Remote Desktop assets use an injected password")
	case in.CredentialMode != "injected-key" &&
		in.CredentialMode != "injected-password" &&
		in.CredentialMode != "ca-certificate":
		return bad("credential mode must be injected-key, injected-password or ca-certificate")
	}

	if in.CredentialMode == "ca-certificate" {
		// Nothing to point at. Keeping a stale name here would say the host has
		// a standing credential when the whole point of this mode is that it
		// does not.
		in.CredentialRef = ""
	} else if in.CredentialRef != "" {
		// Optional now. Sessions open on the server through its own agent,
		// which needs no vaulted key or password, so a server approved from
		// the console has none -- and requiring one made the first edit of
		// such a server fail until the admin invented a name for a file that
		// nothing reads.
		if !reCredentialRef.MatchString(in.CredentialRef) {
			return bad("the credential is a name inside the gateway's vault, not a path: " +
				"letters, digits, dot, underscore and hyphen only")
		}
		if in.CredentialRef == "." || in.CredentialRef == ".." {
			return bad("the credential name must name a file, not a directory")
		}
	}

	switch in.DesktopMode {
	case "", "rdp":
		in.DesktopMode = "rdp"
	case "screen":
		// Any server's screen: Windows' console, a Linux machine's X11
		// display or a Mac's, through the agent. On an SSH server it is
		// offered beside the terminal; there is no Remote Desktop to
		// replace.
	default:
		return bad("desktop mode must be rdp (Remote Desktop) or screen (screen sharing)")
	}

	if in.Domain != "" {
		if in.Protocol != "rdp" {
			return bad("a Windows domain only applies to a Remote Desktop asset")
		}
		if !reDomain.MatchString(in.Domain) {
			return bad("domain must be a DNS name")
		}
	}

	in.Principals = dedupe(in.Principals)
	if len(in.Principals) > maxPrincipals {
		return bad("an asset may list at most %d principals", maxPrincipals)
	}
	for _, p := range in.Principals {
		if !rePrincipal.MatchString(p) {
			return bad("principal %q is not an account name: letters, digits, dot, "+
				"underscore and hyphen, no colon", p)
		}
	}

	in.Tags = dedupe(in.Tags)
	if len(in.Tags) > maxTags {
		return bad("an asset may carry at most %d tags", maxTags)
	}
	for _, t := range in.Tags {
		if !reTag.MatchString(t) {
			return bad("tag %q is not a tag: letters, digits, dot, colon, underscore and hyphen", t)
		}
	}

	if in.RotationIntervalDays != nil && (*in.RotationIntervalDays < 1 || *in.RotationIntervalDays > 3650) {
		return bad("rotation interval must be between 1 and 3650 days")
	}
	if len(in.OS) > 128 || len(in.GroupName) > 64 {
		return bad("OS and group name must be shorter than 128 and 64 characters")
	}
	return in, nil
}

// dedupe trims, drops empties and sorts, so two inputs that mean the same thing
// are stored the same way.
func dedupe(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

/* ── Asset writes ────────────────────────────────────────────────────────── */

// CreateAsset adds an asset the console owns.
//
// A hostname that already exists is an error rather than an update: an
// administrator who types a name that is already in the fleet is either
// looking at a different host or has lost track of one, and silently
// overwriting the existing row would hide both.
func (s *Store) CreateAsset(ctx context.Context, in AssetInput) (Asset, error) {
	v, err := in.normalise()
	if err != nil {
		return Asset{}, err
	}

	var id string
	err = s.db(ctx).QueryRow(ctx, `
		INSERT INTO assets (hostname, address, port, protocol, os, tags, group_name,
			principals, credential_mode, credential_ref, domain,
			rotation_interval_days, desktop_mode, kind, control_mode, control_needs_approval, connect_ask,
			alias, source, health, host_key_state)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,'console','reachable','unpinned')
		RETURNING id::text`,
		v.Hostname, v.Address, v.Port, v.Protocol, v.OS, v.Tags, v.GroupName,
		v.Principals, v.CredentialMode, v.CredentialRef, v.Domain,
		v.RotationIntervalDays, v.DesktopMode, v.Kind, v.ControlMode, v.ControlNeedsApproval, v.ConnectAsk,
		v.Alias).Scan(&id)
	if err != nil {
		if isUniqueViolation(err) {
			return Asset{}, ErrInvalidAsset{
				Reason: v.Hostname + " is already in the inventory",
			}
		}
		return Asset{}, err
	}
	return s.AssetByID(ctx, id)
}

// UpdateAsset replaces the fields an administrator owns.
//
// Observed state is untouched: host-key pins, agent liveness and posture are
// facts reported by something that looked, not settings.
func (s *Store) UpdateAsset(ctx context.Context, id string, in AssetInput) (Asset, error) {
	asset, _, err := s.updateAsset(ctx, id, in)
	return asset, err
}

// AssetRename is what renaming a server carried over to its new name.
type AssetRename struct {
	// From is the hostname before the edit; empty when it did not change.
	From string
	// Agent is the name the server's agent still goes by, or empty when it
	// has none or goes by the new hostname.
	Agent string
	// Requests is how many open access requests now name the new hostname.
	Requests int64
}

// updateAsset is UpdateAsset, saying what a rename carried over.
//
// Renaming a server in Argus does not rename the machine. Its agent was
// enrolled under the old name, holds its credential under it, checks every
// grant against it and keeps its tunnel open under it, so a rename that only
// rewrote the hostname cut the server off from its own agent: terminals,
// desktops, files and databases all failed with "not connected", and an
// approved access request for it stopped applying. The agent's name is kept
// in agent_hostname instead, which every path that reaches the agent already
// resolves through (see AgentHostname), and the open access requests follow
// the new name. Sessions and the audit chain keep the name they were made
// under: that is what happened at the time.
func (s *Store) updateAsset(ctx context.Context, id string, in AssetInput) (Asset, AssetRename, error) {
	v, err := in.normalise()
	if err != nil {
		return Asset{}, AssetRename{}, err
	}

	tx, err := s.db(ctx).Begin(ctx)
	if err != nil {
		return Asset{}, AssetRename{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// The agent's name before the edit: one set by hand or by discovery, else
	// a live credential or an agent that reported under the hostname or its
	// short form, the same three ways a heartbeat finds its asset.
	var old, agentName string
	err = tx.QueryRow(ctx, `
		SELECT a.hostname, COALESCE(NULLIF(a.agent_hostname, ''), c.hostname, g.hostname, '')
		  FROM assets a
		  LEFT JOIN LATERAL (
		       SELECT c.hostname FROM agent_credentials c
		        WHERE c.revoked_at IS NULL
		          AND lower(c.hostname) IN (lower(a.hostname), lower(split_part(a.hostname, '.', 1)))
		        ORDER BY lower(c.hostname) = lower(a.hostname) DESC, c.created_at DESC
		        LIMIT 1) c ON true
		  LEFT JOIN LATERAL (
		       SELECT g.hostname FROM agents g
		        WHERE lower(g.hostname) IN (lower(a.hostname), lower(split_part(a.hostname, '.', 1)))
		        ORDER BY lower(g.hostname) = lower(a.hostname) DESC, g.last_seen_at DESC
		        LIMIT 1) g ON true
		 WHERE a.id = $1::uuid AND a.archived_at IS NULL
		   FOR UPDATE OF a`, id).Scan(&old, &agentName)
	if errors.Is(err, caduceus.ErrNoRows) {
		return Asset{}, AssetRename{}, ErrAssetNotFound
	}
	if err != nil {
		return Asset{}, AssetRename{}, err
	}

	var rename AssetRename
	renamed := !strings.EqualFold(old, v.Hostname)
	if renamed {
		rename.From = old
		if agentName != "" && !strings.EqualFold(agentName, v.Hostname) {
			rename.Agent = agentName
		}
	}

	tag, err := tx.Exec(ctx, `
		UPDATE assets SET
			hostname = $2, address = $3, port = $4, protocol = $5, os = $6,
			tags = $7, group_name = $8, principals = $9, credential_mode = $10,
			credential_ref = $11, domain = $12, rotation_interval_days = $13,
			desktop_mode = $14, kind = $15, control_mode = $16, control_needs_approval = $17,
			connect_ask = $18, source = 'console', updated_at = now(),
			agent_hostname = CASE WHEN $19 THEN NULLIF($20, '') ELSE agent_hostname END,
			alias = $21
		WHERE id = $1::uuid AND archived_at IS NULL`,
		id, v.Hostname, v.Address, v.Port, v.Protocol, v.OS, v.Tags, v.GroupName,
		v.Principals, v.CredentialMode, v.CredentialRef, v.Domain,
		v.RotationIntervalDays, v.DesktopMode, v.Kind, v.ControlMode, v.ControlNeedsApproval, v.ConnectAsk,
		renamed, rename.Agent, v.Alias)
	if err != nil {
		if isUniqueViolation(err) {
			if strings.Contains(err.Error(), "assets_agent_hostname_idx") {
				return Asset{}, AssetRename{}, ErrInvalidAsset{
					Reason: "another server in the inventory is already reached through the agent " +
						rename.Agent + "; remove that one first, or rename this one back",
				}
			}
			return Asset{}, AssetRename{}, ErrInvalidAsset{Reason: s.hostnameTaken(ctx, v.Hostname)}
		}
		return Asset{}, AssetRename{}, err
	}
	if tag.RowsAffected() == 0 {
		return Asset{}, AssetRename{}, ErrAssetNotFound
	}

	if renamed {
		// A request names its hosts by hostname, and a grant is checked by
		// the name the console opens it under. Left on the old name, an
		// approval given for this server an hour ago would stop opening it.
		// Decided-and-over requests keep the name they were decided under.
		tag, err := tx.Exec(ctx, `
			UPDATE access_requests
			   SET asset_hostnames = array_replace(asset_hostnames, $1::text, $2::text)
			 WHERE $1::text = ANY(asset_hostnames)
			   AND (state = 'pending'
			        OR (state = 'approved' AND (expires_at IS NULL OR expires_at > now())))`,
			old, v.Hostname)
		if err != nil {
			return Asset{}, AssetRename{}, err
		}
		rename.Requests = tag.RowsAffected()
	}

	if err := tx.Commit(ctx); err != nil {
		return Asset{}, AssetRename{}, err
	}
	asset, err := s.AssetByID(ctx, id)
	return asset, rename, err
}

// ArchiveAsset retires an asset without deleting it.
//
// It leaves the inventory, the console and every gateway's next sync. Its
// sessions and audit entries keep pointing at a row that still exists, because
// the history of a host is the part of it that matters after it is gone.
func (s *Store) ArchiveAsset(ctx context.Context, id string) error {
	tag, err := s.db(ctx).Exec(ctx,
		`UPDATE assets SET archived_at = now(), updated_at = now()
		 WHERE id = $1::uuid AND archived_at IS NULL`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrAssetNotFound
	}
	return nil
}

// AssetByID reads one live asset.
func (s *Store) AssetByID(ctx context.Context, id string) (Asset, error) {
	rows, err := s.db(ctx).Query(ctx, assetSelect+`
		WHERE a.id = $1::uuid AND a.archived_at IS NULL`, id)
	if err != nil {
		return Asset{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return Asset{}, err
		}
		return Asset{}, ErrAssetNotFound
	}
	return scanAsset(rows)
}

// hostnameTaken says why hostname cannot be used. A server removed from Argus
// keeps its row, and its name, so its sessions and audit entries still name
// it; "already in the inventory" about a server nobody can see sent the
// administrator looking for one that is not there.
func (s *Store) hostnameTaken(ctx context.Context, hostname string) string {
	var archived bool
	err := s.db(ctx).QueryRow(ctx,
		`SELECT archived_at IS NOT NULL FROM assets WHERE hostname = $1`, hostname).Scan(&archived)
	if err == nil && archived {
		return hostname + " was the name of a server removed from Argus, and its recordings " +
			"and activity still go by it; pick another name"
	}
	return hostname + " is already in the inventory"
}

func isUniqueViolation(err error) bool {
	return strings.Contains(err.Error(), "SQLSTATE 23505")
}

/* ── Assignment ──────────────────────────────────────────────────────────── */

// Assignment is one person's access to one asset.
type Assignment struct {
	AssetID    string   `json:"assetId"`
	Hostname   string   `json:"hostname"`
	UserEmail  string   `json:"userEmail"`
	Principals []string `json:"principals"`
	// PersonalAccounts is nil when this person's own account here follows
	// their teams; true or false is their own setting, which replaces their
	// teams' on this server, with Sudo and DirectSSH as for a team.
	PersonalAccounts *bool     `json:"personalAccounts"`
	Sudo             bool      `json:"sudo"`
	DirectSSH        string    `json:"directSsh"`
	GrantedBy        string    `json:"grantedBy"`
	GrantedAt        time.Time `json:"grantedAt"`
}

// PersonAccess is what one person is given on one server by name. The same
// as TeamAccess, except that PersonalAccounts may be nil: no setting of their
// own, so their teams decide.
type PersonAccess struct {
	Principals       []string
	PersonalAccounts *bool
	Sudo             bool
	DirectSSH        string
}

// heldAssignmentsSQL is every (asset, principals) a person holds, given to
// them by name or through a team they are in. $1 is their email.
//
// Every question about what one person may reach goes through this, so the
// console's list, the Overview's counts and the check a session start makes
// cannot disagree about a team member. A second copy of the union somewhere
// would be the place a removed member kept their access.
const heldAssignmentsSQL = `
	SELECT asset_id, principals FROM asset_assignments WHERE user_email = lower($1)
	UNION ALL
	SELECT ta.asset_id, ta.principals
	  FROM asset_team_assignments ta
	  JOIN team_members m ON m.team_id = ta.team_id
	 WHERE m.user_email = lower($1)`

// Assignments lists who may reach one asset.
func (s *Store) Assignments(ctx context.Context, assetID string) ([]Assignment, error) {
	rows, err := s.db(ctx).Query(ctx, `
		SELECT g.asset_id::text, a.hostname, g.user_email, g.principals,
		       g.personal_accounts, g.sudo, g.direct_ssh, g.granted_by, g.granted_at
		FROM asset_assignments g JOIN assets a ON a.id = g.asset_id
		WHERE g.asset_id = $1::uuid
		ORDER BY g.user_email`, assetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Assignment{}
	for rows.Next() {
		var g Assignment
		if err := rows.Scan(&g.AssetID, &g.Hostname, &g.UserEmail, &g.Principals,
			&g.PersonalAccounts, &g.Sudo, &g.DirectSSH, &g.GrantedBy, &g.GrantedAt); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// SetAssignment records which principals a person may assume on an asset.
//
// Principals are checked against the asset's own list: assigning an account the
// asset does not permit would produce access that looks granted in the console
// and is refused at the gateway, which is the worst of both.
//
// An empty principal list is a removal, not an assignment of nothing. "Assigned
// but able to do nothing" is a state with no meaning and one more way for a
// list of who-can-reach-what to be misread.
func (s *Store) SetAssignment(
	ctx context.Context, assetID, email string, principals []string, actor string,
) error {
	return s.SetPersonAccess(ctx, assetID, email, PersonAccess{Principals: principals}, actor)
}

// SetPersonAccess records what one person is given on an asset: shared
// accounts, and optionally a setting of their own for their personal
// account, which replaces their teams' on this server. Giving neither is a
// removal.
func (s *Store) SetPersonAccess(
	ctx context.Context, assetID, email string, in PersonAccess, actor string,
) error {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return ErrInvalidAsset{Reason: "an assignment needs an account to assign to"}
	}
	principals := dedupe(in.Principals)
	if len(principals) == 0 && in.PersonalAccounts == nil {
		return s.RemoveAssignment(ctx, assetID, email)
	}
	switch in.DirectSSH {
	case "":
		in.DirectSSH = DirectSSHOff
	case DirectSSHOff, DirectSSHApprove, DirectSSHAllow:
	default:
		return ErrInvalidAsset{Reason: `direct SSH must be "off", "approve" or "allow"`}
	}
	if (in.Sudo || in.DirectSSH != DirectSSHOff) && (in.PersonalAccounts == nil || !*in.PersonalAccounts) {
		return ErrInvalidAsset{Reason: "sudo and direct SSH apply to personal accounts; turn those on first"}
	}
	if len(principals) > maxPrincipals {
		return ErrInvalidAsset{Reason: fmt.Sprintf(
			"an assignment may name at most %d principals", maxPrincipals)}
	}

	asset, err := s.AssetByID(ctx, assetID)
	if err != nil {
		return err
	}
	if err := checkPrincipalsAllowed(asset, principals); err != nil {
		return err
	}

	_, err = s.db(ctx).Exec(ctx, `
		INSERT INTO asset_assignments
		       (asset_id, user_email, principals, personal_accounts, sudo, direct_ssh, granted_by)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (asset_id, user_email) DO UPDATE SET
			principals        = EXCLUDED.principals,
			personal_accounts = EXCLUDED.personal_accounts,
			sudo              = EXCLUDED.sudo,
			direct_ssh        = EXCLUDED.direct_ssh,
			granted_by        = EXCLUDED.granted_by,
			granted_at        = now()`,
		assetID, email, principals, in.PersonalAccounts, in.Sudo, in.DirectSSH, strings.ToLower(actor))
	if err != nil {
		return err
	}
	if in.PersonalAccounts != nil && *in.PersonalAccounts {
		return s.ensurePersonalLoginNames(ctx)
	}
	return nil
}

// RemoveAssignment ends a person's access to an asset.
func (s *Store) RemoveAssignment(ctx context.Context, assetID, email string) error {
	_, err := s.db(ctx).Exec(ctx,
		`DELETE FROM asset_assignments WHERE asset_id = $1::uuid AND user_email = $2`,
		assetID, strings.ToLower(strings.TrimSpace(email)))
	return err
}

// AssetsForUser lists the assets assigned to one person.
//
// Each asset's principal list is narrowed to what that person may actually
// assume, so the console shows them the accounts they can use rather than every
// account the host has. An administrator removing a principal from the asset
// takes it away here too, without having to revisit every assignment: the
// intersection is computed, not stored.
func (s *Store) AssetsForUser(ctx context.Context, email string) ([]Asset, error) {
	rows, err := s.db(ctx).Query(ctx, assetSelect+`
		WHERE a.archived_at IS NULL
		  AND a.id IN (SELECT asset_id FROM (`+heldAssignmentsSQL+`) g)
		ORDER BY a.hostname`, email)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	assets := []Asset{}
	for rows.Next() {
		a, err := scanAsset(rows)
		if err != nil {
			return nil, err
		}
		assets = append(assets, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	granted, err := s.grantedPrincipals(ctx, email)
	if err != nil {
		return nil, err
	}
	personal, err := s.personalPrincipals(ctx, email)
	if err != nil {
		return nil, err
	}
	for i := range assets {
		assets[i].Principals = intersect(assets[i].Principals, granted[assets[i].ID])
		// Their own account is not on the asset's list: it exists because
		// they do, and the team's assignment is what put it there.
		if name, ok := personal[assets[i].ID]; ok {
			assets[i].Principals = dedupe(append(assets[i].Principals, name))
		}
	}
	return assets, nil
}

func (s *Store) grantedPrincipals(ctx context.Context, email string) (map[string][]string, error) {
	rows, err := s.db(ctx).Query(ctx,
		`SELECT asset_id::text, principals FROM (`+heldAssignmentsSQL+`) g`, email)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string][]string{}
	for rows.Next() {
		var id string
		var ps []string
		if err := rows.Scan(&id, &ps); err != nil {
			return nil, err
		}
		// Held both directly and through a team, or through two teams: what
		// they may assume is everything any of those gave them.
		out[id] = dedupe(append(out[id], ps...))
	}
	return out, rows.Err()
}

func intersect(a, b []string) []string {
	in := map[string]bool{}
	for _, v := range b {
		in[v] = true
	}
	out := []string{}
	for _, v := range a {
		if in[v] {
			out = append(out, v)
		}
	}
	return out
}

// AssignmentAllows reports whether a person may open a session as a principal
// on a host.
//
// Both lists have to contain the principal: the assignment names what the
// person was given, and the asset names what it permits at all. Checking only
// the assignment would let an account removed from the asset survive in
// whatever assignments still mention it.
//
// The one exception is a person's own personal account, which no asset lists:
// it is allowed where a team of theirs holds the asset with personal accounts.
//
// The target may be the stored hostname or its short form, matching how the
// gateway resolves a target typed at an ssh(1) command line.
func (s *Store) AssignmentAllows(ctx context.Context, email, target, principal string) (bool, error) {
	var ok bool
	err := s.db(ctx).QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM assets a
			JOIN (`+heldAssignmentsSQL+`) g ON g.asset_id = a.id
			WHERE a.archived_at IS NULL
			  AND (a.hostname = lower($2) OR split_part(a.hostname, '.', 1) = lower($2))
			  AND $3 = ANY(g.principals)
			  AND $3 = ANY(a.principals)
		) OR EXISTS (
			SELECT 1 FROM assets a
			JOIN (`+personalPrincipalsSQL+`) p ON p.asset_id = a.id
			WHERE a.archived_at IS NULL
			  AND (a.hostname = lower($2) OR split_part(a.hostname, '.', 1) = lower($2))
			  AND p.login_name = $3
		)`, email, target, principal).Scan(&ok)
	return ok, err
}

// AssetIsManaged reports whether a live asset exists for a target.
//
// Used to tell "you are not assigned this host" apart from "this host is not in
// the inventory". They need different answers: one is a question for an
// administrator, the other is a host Argus does not broker at all.
func (s *Store) AssetIsManaged(ctx context.Context, target string) (bool, error) {
	var ok bool
	err := s.db(ctx).QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM assets a
			WHERE a.archived_at IS NULL
			  AND (a.hostname = lower($1) OR split_part(a.hostname, '.', 1) = lower($1))
		)`, target).Scan(&ok)
	return ok, err
}

// AssetDesktopOpen is how a target's screen opens: its kind ("server" or
// "android") and desktop mode ("rdp" or "screen"). A target with no live
// asset is a server over "rdp", which is how a desktop opened before the
// settings existed.
func (s *Store) AssetDesktopOpen(ctx context.Context, target string) (kind, mode string, err error) {
	err = s.db(ctx).QueryRow(ctx, `
		SELECT a.kind, a.desktop_mode FROM assets a
		WHERE a.archived_at IS NULL
		  AND (a.hostname = lower($1) OR split_part(a.hostname, '.', 1) = lower($1))
		ORDER BY (a.hostname = lower($1)) DESC
		LIMIT 1`, target).Scan(&kind, &mode)
	if errors.Is(err, caduceus.ErrNoRows) {
		return "server", "rdp", nil
	}
	return kind, mode, err
}

// ControlNeedsApproval reports whether target is a device whose settings
// make the "control" principal need an approved access request. A target
// with no live asset needs none: it has no such setting to read.
func (s *Store) ControlNeedsApproval(ctx context.Context, target string) (bool, error) {
	var needs bool
	err := s.db(ctx).QueryRow(ctx, `
		SELECT a.kind = 'android' AND a.control_needs_approval FROM assets a
		WHERE a.archived_at IS NULL
		  AND (a.hostname = lower($1) OR split_part(a.hostname, '.', 1) = lower($1))
		ORDER BY (a.hostname = lower($1)) DESC
		LIMIT 1`, target).Scan(&needs)
	if errors.Is(err, caduceus.ErrNoRows) {
		return false, nil
	}
	return needs, err
}

/* ── The agent behind a name ─────────────────────────────────────────────── */

// agentNameSQL is the name the agent on asset a goes by, for a query that
// has the asset as a.
//
// The agent checks every grant against the name it was enrolled under and
// keeps its tunnel under it. That is the hostname, unless the server was
// renamed in Argus (agent_hostname keeps the old one) or added from
// discovery under its full name while its agent knows only the short one.
// A live credential decides between them, so a server whose old agent was
// replaced by one enrolled under the new name reaches the new one.
const agentNameSQL = `COALESCE(
	(SELECT c.hostname FROM agent_credentials c
	  WHERE c.revoked_at IS NULL AND lower(c.hostname) = lower(NULLIF(a.agent_hostname, ''))),
	(SELECT c.hostname FROM agent_credentials c
	  WHERE c.revoked_at IS NULL AND lower(c.hostname) = lower(a.hostname)),
	(SELECT c.hostname FROM agent_credentials c
	  WHERE c.revoked_at IS NULL AND lower(c.hostname) = lower(split_part(a.hostname, '.', 1))),
	NULLIF(a.agent_hostname, ''), a.hostname)`

// AliasFor is the alias of the server Argus calls hostname, for naming it
// in a message; "" when it has none or there is no such server. A label
// only: nothing that decides access reads it.
func (s *Store) AliasFor(ctx context.Context, hostname string) string {
	var alias string
	_ = s.db(ctx).QueryRow(ctx, `
		SELECT alias FROM assets
		 WHERE archived_at IS NULL AND hostname = lower($1)
		 LIMIT 1`, hostname).Scan(&alias)
	return alias
}

// AgentNameFor is the name the agent on target goes by (see agentNameSQL),
// for signing a grant it will accept and finding its tunnel.
//
// target is a name the console opens a session under: the server's hostname,
// its short form, or the agent's own name. A target that names no live
// server is its own answer, as it was before servers could be renamed.
func (s *Store) AgentNameFor(ctx context.Context, target string) (string, error) {
	var name string
	err := s.db(ctx).QueryRow(ctx, `
		SELECT `+agentNameSQL+`
		  FROM assets a
		 WHERE a.archived_at IS NULL
		   AND (a.hostname = lower($1) OR a.agent_hostname = $1
		        OR split_part(a.hostname, '.', 1) = lower($1))
		 ORDER BY (a.hostname = lower($1)) DESC, (a.agent_hostname = $1) DESC NULLS LAST
		 LIMIT 1`, target).Scan(&name)
	if errors.Is(err, caduceus.ErrNoRows) {
		return target, nil
	}
	return name, err
}
