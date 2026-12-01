package control

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gsoultan/argus/internal/control/cloud"
	"github.com/gsoultan/argus/internal/control/cloud/aws"
	"github.com/gsoultan/argus/internal/control/cloud/azure"
	"github.com/gsoultan/argus/internal/control/cloud/gcp"
)

/*
Cloud, phase 1: connect an AWS account and read what is in it.

Who: an administrator, owner or auditor sees every connected account (the
same people who see the whole fleet); an administrator or owner connects
and disconnects them. Assignments by level come with changes, which is
where they decide something.
*/

// cloudState is the API's cloud providers and the syncs in flight.
type cloudState struct {
	mu sync.Mutex
	// identities is each provider's identities, in the order the console
	// lists them. At most MaxCloudIdentities each.
	identities map[string][]CloudIdentity
	// syncing holds the accounts being read now, so a "sync now" and the
	// loop never read one account twice at once. Bounded by the number of
	// connected accounts.
	syncing map[string]bool
	// settling holds, per account, the regions whose last read found
	// something between two states, so the loop reads just those again
	// sooner. Bounded by connected accounts times their regions.
	settling map[string][]string
	// follow holds, per account, the regions a change was just made in and
	// how many more reads each is owed; see syncCloudAfterChange. Bounded
	// like settling, and every entry counts down to nothing.
	follow map[string]map[string]int
	// bases caches each identity's answer from its provider for a few
	// minutes, by provider and identity id; bounded like identities.
	bases map[string]cachedBase
	// readsInline has the reads a connection, a change or a schedule asks
	// for run before the call that asked returns, rather than in the
	// background. Tests set it, once, before the API serves anything: their
	// provider is an in-memory fake they change between requests, and a
	// read still running in the background would race with that change.
	readsInline bool
}

type cachedBase struct {
	base CloudBase
	at   time.Time
}

// cloudBaseTTL is how long a provider's identity answer is reused.
const cloudBaseTTL = 5 * time.Minute

func (a *API) registerCloudRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/cloud/accounts", a.getCloudAccounts)
	mux.HandleFunc("POST /api/v1/cloud/accounts/prepare", a.postCloudPrepare)
	mux.HandleFunc("GET /api/v1/cloud/accounts/template", a.getCloudTemplate)
	mux.HandleFunc("POST /api/v1/cloud/accounts/deploy", a.postCloudDeploy)
	mux.HandleFunc("POST /api/v1/cloud/accounts/check", a.postCloudCheck)
	mux.HandleFunc("POST /api/v1/cloud/accounts", a.postCloudAccount)
	mux.HandleFunc("DELETE /api/v1/cloud/accounts/{id}", a.deleteCloudAccount)
	mux.HandleFunc("POST /api/v1/cloud/accounts/{id}/sync", a.postCloudSync)
	mux.HandleFunc("PUT /api/v1/cloud/accounts/{id}/manage", a.putCloudManage)
	mux.HandleFunc("POST /api/v1/cloud/accounts/{id}/identity/check", a.postCloudMoveCheck)
	mux.HandleFunc("PUT /api/v1/cloud/accounts/{id}/identity", a.putCloudIdentity)
	mux.HandleFunc("DELETE /api/v1/cloud/accounts/{id}/manage", a.deleteCloudManage)
	mux.HandleFunc("GET /api/v1/cloud/resources", a.getCloudResources)
	mux.HandleFunc("GET /api/v1/assets/{id}/cloud", a.getAssetCloud)
	mux.HandleFunc("GET /api/v1/assets/{id}/suggestion", a.getAssetSuggestion)
	mux.HandleFunc("GET /api/v1/cloud/suggestions", a.getCloudSuggestions)
}

var reAWSAccount = regexp.MustCompile(`^[0-9]{12}$`)

// cloudExternalID is the external id an account's role requires. Derived
// from the root secret, the organization, the provider and the account, so
// it is the same on every replica and after every restart, is never stored,
// and one organization's id is useless for another's account even on the
// same control plane.
func (a *API) cloudExternalID(ctx context.Context, provider, accountID string) (string, error) {
	if a.signer == nil {
		return "", errors.New("this control plane has no signing secret, which the external id is derived from")
	}
	sum := a.signer.Derive("cloud external id:" + tenantIDOf(ctx) + ":" + provider + ":" + accountID)
	return "argus-" + hex.EncodeToString(sum[:16]), nil
}

// cloudViewer authenticates someone who may see Cloud.
func (a *API) cloudViewer(w http.ResponseWriter, r *http.Request) (string, bool) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return "", false
	}
	if !seesWholeFleet(sess.Role) {
		writeErr(w, http.StatusForbidden, "Cloud is for administrators, owners and auditors")
		return "", false
	}
	return sess.Email, true
}

// cloudAdmin authenticates someone who may connect and disconnect accounts.
func (a *API) cloudAdmin(w http.ResponseWriter, r *http.Request, what string) (string, bool) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return "", false
	}
	if !a.privileged(w, sess, what, "admin", "owner") {
		return "", false
	}
	return sess.Email, true
}

// CloudBase is what the console shows about one of this control plane's
// own identities in a provider.
type CloudBase struct {
	Provider string `json:"provider"`
	// Identity is the identity's id, Name what people call it.
	Identity string `json:"identity"`
	Name     string `json:"name"`
	// Default is the one a new connection starts with.
	Default   bool   `json:"default"`
	Principal string `json:"principal,omitempty"`
	Source    string `json:"source,omitempty"`
	Error     string `json:"error,omitempty"`
}

type cloudAccountsView struct {
	Accounts []CloudAccount `json:"accounts"`
	Bases    []CloudBase    `json:"bases"`
}

func (a *API) getCloudAccounts(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.cloudViewer(w, r); !ok {
		return
	}
	list, err := a.store.CloudAccounts(r.Context())
	if err != nil {
		a.fail(w, "cloud accounts", err)
		return
	}
	// Only the identities this organization may use: an account on any
	// other is shown as having lost its identity.
	out := cloudAccountsView{Accounts: list, Bases: []CloudBase{}}
	ids := map[string][]CloudIdentity{}
	for _, kind := range CloudProviders {
		ids[kind] = a.cloudIdentitiesFor(r.Context(), kind)
		out.Bases = append(out.Bases, a.cloudBases(r.Context(), kind, ids[kind])...)
	}
	for n := range out.Accounts {
		c := &out.Accounts[n]
		c.IdentityMissing = !slices.ContainsFunc(ids[c.Provider], func(i CloudIdentity) bool { return i.ID == c.Identity })
		switch c.Provider {
		case "gcp":
			c.Actions = gcp.SupportedActions()
			c.TagKinds = gcp.TaggableKinds
		case "azure":
			c.Actions = azure.SupportedActions()
			c.TagKinds = azure.TaggableKinds
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

type cloudPrepareIn struct {
	Provider  string `json:"provider"`
	AccountID string `json:"accountId"`
	// Manage asks for the template that also makes the manage role.
	Manage bool `json:"manage"`
	// Identity is who the roles will trust. Empty is the identity the
	// account already uses when it is connected, else the default.
	Identity string `json:"identity"`
	// Keep is an identity the roles go on trusting as well, while an
	// account moves from it to Identity.
	Keep string `json:"keep"`
}

// CloudPrepared is what the person needs to make the role in their
// account.
type CloudPrepared struct {
	Provider   string `json:"provider"`
	AccountID  string `json:"accountId"`
	ExternalID string `json:"externalId"`
	Principal  string `json:"principal"`
	Source     string `json:"source"`
	// Identity is the identity the roles trust, IdentityName its name.
	Identity     string `json:"identity"`
	IdentityName string `json:"identityName"`
	// Kept is the principal the roles also go on trusting during a move.
	Kept     string `json:"kept,omitempty"`
	RoleName string `json:"roleName"`
	// ManageRoleName is set when the template makes the manage role too.
	ManageRoleName string `json:"manageRoleName,omitempty"`
	// ReadRoleARN and ManageRoleARN are where the roles will be: their
	// names are fixed, so nobody copies them out of the stack.
	ReadRoleARN   string `json:"readRoleArn"`
	ManageRoleARN string `json:"manageRoleArn,omitempty"`
	Template      string `json:"template"`
	Command       string `json:"command"`
	// CanDeploy is an account argus-control's own identity is in, where
	// Argus can try to make the stack itself.
	CanDeploy bool `json:"canDeploy"`
	// DeployRights is the policy that identity needs for that, for an
	// administrator to attach to it.
	DeployRights string `json:"deployRights,omitempty"`
}

// cloudRoleARN is where a role the template makes is in an account.
func cloudRoleARN(accountID, name string) string {
	return "arn:aws:iam::" + accountID + ":role/" + name
}

// CloudProviders is every cloud an account can be connected in, in the
// order the console offers them.
var CloudProviders = []string{"aws", "gcp", "azure"}

// cloudProviderName is a provider as people call it.
func cloudProviderName(p string) string {
	switch p {
	case "gcp":
		return "Google Cloud"
	case "azure":
		return "Azure"
	}
	return "AWS"
}

// cloudAccountWord is what a provider calls an account.
func cloudAccountWord(p string) string {
	switch p {
	case "gcp":
		return "project"
	case "azure":
		return "subscription"
	}
	return "account"
}

// checkCloudAccountID refuses an id that cannot be an account in provider.
func checkCloudAccountID(provider, id string) error {
	switch provider {
	case "aws":
		if !reAWSAccount.MatchString(id) {
			return errors.New("an AWS account id is 12 digits")
		}
	case "gcp":
		if !gcp.ValidProject(id) {
			return errors.New("a Google Cloud project id is 6 to 30 lower case letters, digits and dashes, starting with a letter")
		}
	case "azure":
		if !azure.ValidSubscription(id) {
			return errors.New("an Azure subscription id is a GUID in lower case, like 6b1f2c0e-8a44-4f0b-9d55-0c2a7e4d1a90")
		}
	default:
		return errors.New("Argus connects AWS accounts, Google Cloud projects and Azure subscriptions")
	}
	return nil
}

// cloudPrepare works out the roles an account needs, or says why it cannot.
func (a *API) cloudPrepare(ctx context.Context, in cloudPrepareIn) (CloudPrepared, int, error) {
	provider, accountID := in.Provider, in.AccountID
	if err := checkCloudAccountID(provider, accountID); err != nil {
		return CloudPrepared{}, http.StatusBadRequest, err
	}
	if in.Identity == "" {
		// An account already connected keeps the identity it uses: its
		// template, to allow changes or to update the roles, trusts that one.
		if c, err := a.store.CloudAccountByAccountID(ctx, provider, accountID); err == nil {
			in.Identity = c.Identity
		} else if !errors.Is(err, ErrCloudAccountNotFound) {
			return CloudPrepared{}, http.StatusInternalServerError, err
		}
	}
	ident, err := a.cloudIdentity(ctx, provider, in.Identity)
	if err != nil {
		return CloudPrepared{}, identityStatus(err), err
	}
	base := a.cloudBase(ctx, provider, ident)
	if base.Error != "" {
		return CloudPrepared{}, http.StatusConflict, errors.New("argus-control's " + cloudProviderName(provider) + " identity " + ident.Name +
			" does not answer: " + base.Error + ". " + cloudIdentityNextStep(ctx, provider))
	}
	principals := []string{base.Principal}
	var kept string
	if in.Keep != "" && in.Keep != ident.ID {
		old, err := a.cloudIdentity(ctx, provider, in.Keep)
		if err != nil {
			return CloudPrepared{}, identityStatus(err), err
		}
		ob := a.cloudBase(ctx, provider, old)
		if ob.Error == "" && ob.Principal != base.Principal {
			kept = ob.Principal
			principals = append(principals, kept)
		}
	}
	ext, err := a.cloudExternalID(ctx, provider, accountID)
	if err != nil {
		return CloudPrepared{}, http.StatusInternalServerError, err
	}
	if provider == "gcp" {
		sa := gcp.AccountEmail(accountID, gcp.ReadAccountName)
		out := CloudPrepared{
			Provider: provider, AccountID: accountID, ExternalID: ext, Principal: base.Principal, Source: base.Source,
			Identity: ident.ID, IdentityName: ident.Name, Kept: kept,
			RoleName: gcp.ReadAccountName, ReadRoleARN: sa, Command: gcp.SetupCommandFor(accountID, principals, ext, in.Manage),
		}
		if in.Manage {
			out.ManageRoleName = gcp.ManageAccountName
			out.ManageRoleARN = gcp.AccountEmail(accountID, gcp.ManageAccountName)
		}
		return out, http.StatusOK, nil
	}
	if provider == "azure" {
		// Reading makes nothing in the subscription but a role assignment:
		// the "role" is Azure's own Reader, held there by argus-control.
		// Allowing changes makes one custom role and assigns it too.
		out := CloudPrepared{
			Provider: provider, AccountID: accountID, ExternalID: ext, Principal: base.Principal, Source: base.Source,
			Identity: ident.ID, IdentityName: ident.Name, Kept: kept,
			RoleName: azure.ReadRoleName, ReadRoleARN: azure.RoleID(accountID, azure.ReaderRoleID),
			Command: azure.SetupCommandFor(accountID, principals, ext, in.Manage),
		}
		if in.Manage {
			out.ManageRoleName = azure.ManageRoleName
			out.ManageRoleARN = azure.RoleID(accountID, azure.ManageRoleID(accountID))
		}
		return out, http.StatusOK, nil
	}
	out := CloudPrepared{
		Provider: provider, AccountID: accountID, ExternalID: ext, Principal: base.Principal, Source: base.Source,
		Identity: ident.ID, IdentityName: ident.Name, Kept: kept,
		RoleName: aws.ReadRoleName, ReadRoleARN: cloudRoleARN(accountID, aws.ReadRoleName),
		Template: aws.TemplateFor(accountID, principals, ext, in.Manage), Command: aws.DeployCommandFor(accountID, principals, ext, in.Manage),
	}
	if in.Manage {
		out.ManageRoleName = aws.ManageRoleName
		out.ManageRoleARN = cloudRoleARN(accountID, aws.ManageRoleName)
	}
	if _, ok := ident.Provider.(cloud.Deployer); ok && cloud.HomeAccount(base.Principal) == accountID {
		out.CanDeploy = true
		out.DeployRights = aws.DeployRights(accountID, base.Principal)
	}
	return out, http.StatusOK, nil
}

// cloudIdentityNextStep is who fixes an identity that does not answer: the
// identities are edited in Global, by the users who manage Argus.
func cloudIdentityNextStep(ctx context.Context, provider string) string {
	const who = "One of the users who manage Argus "
	if provider == "azure" {
		if platformScope(ctx) {
			return "Run argus-control on an Azure VM with a managed identity, " +
				"or set cloud.azure in its config to an app registration: tenant_id, client_id and a credentials_file holding its client secret"
		}
		return who + "gives argus-control an Azure identity in its config"
	}
	if provider == "gcp" {
		if platformScope(ctx) {
			return "Run argus-control on a Google Cloud VM with a service account and the cloud-platform access scope, " +
				"or set cloud.gcp.credentials_file in its config to a service account key"
		}
		return who + "gives argus-control a Google Cloud identity in its config"
	}
	const fix = "run argus-control on EC2 with an instance profile, or give the identity an IAM user's access key"
	if platformScope(ctx) {
		return "Fix it under Global › Cloud identities: " + fix
	}
	return who + "fixes it under Global › Cloud identities: " + fix
}

func (a *API) postCloudPrepare(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.cloudAdmin(w, r, "connecting a cloud account"); !ok {
		return
	}
	var in cloudPrepareIn
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	in.AccountID = strings.TrimSpace(in.AccountID)
	out, code, err := a.cloudPrepare(r.Context(), in)
	if err != nil {
		writeErr(w, code, err.Error())
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// getCloudTemplate serves the template as a file to upload in the
// CloudFormation console.
func (a *API) getCloudTemplate(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.cloudAdmin(w, r, "connecting a cloud account"); !ok {
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("accountId"))
	manage := r.URL.Query().Get("manage") == "1"
	q := r.URL.Query()
	out, code, err := a.cloudPrepare(r.Context(), cloudPrepareIn{Provider: "aws", AccountID: id, Manage: manage,
		Identity: q.Get("identity"), Keep: q.Get("keep")})
	if err != nil {
		writeErr(w, code, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/x-yaml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="argus-access-`+id+`.yaml"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(out.Template))
}

type cloudAccountIn struct {
	Provider  string `json:"provider"`
	Name      string `json:"name"`
	AccountID string `json:"accountId"`
	RoleARN   string `json:"roleArn"`
	// ManageRoleARN, when set, lets Argus make changes in the account.
	ManageRoleARN string `json:"manageRoleArn"`
	// Manage without ManageRoleARN asks for the role the template makes.
	Manage      bool   `json:"manage"`
	Environment string `json:"environment"`
	// Identity is who Argus connects as; empty is the default.
	Identity string `json:"identity"`
}

func (in *cloudAccountIn) validate() error {
	in.Name, in.AccountID, in.RoleARN = strings.TrimSpace(in.Name), strings.TrimSpace(in.AccountID), strings.TrimSpace(in.RoleARN)
	in.ManageRoleARN = strings.TrimSpace(in.ManageRoleARN)
	// The template's roles have fixed names, so an empty ARN is the one it
	// made; a role made some other way can still be named.
	if reAWSAccount.MatchString(in.AccountID) {
		if in.RoleARN == "" {
			in.RoleARN = cloudRoleARN(in.AccountID, aws.ReadRoleName)
		}
		if in.Manage && in.ManageRoleARN == "" {
			in.ManageRoleARN = cloudRoleARN(in.AccountID, aws.ManageRoleName)
		}
	}
	if in.Name == "" || len(in.Name) > 64 {
		return errors.New("give the account a name of up to 64 characters")
	}
	if err := checkCloudAccountID(in.Provider, in.AccountID); err != nil {
		return err
	}
	if in.Provider == "gcp" {
		return in.validateGCP()
	}
	if in.Provider == "azure" {
		return in.validateAzure()
	}
	if !aws.ValidRoleARN(in.RoleARN) {
		return errors.New("that is not an IAM role ARN; it looks like arn:aws:iam::" + in.AccountID + ":role/" + aws.ReadRoleName)
	}
	if strings.Split(in.RoleARN, ":")[4] != in.AccountID {
		return errors.New("that role is in another account than " + in.AccountID)
	}
	if err := checkManageRole(in.ManageRoleARN, in.AccountID, in.RoleARN); err != nil {
		return err
	}
	return in.checkEnvironment()
}

// validateGCP checks a project: argus-read, or another service account in
// the same project, and read only.
func (in *cloudAccountIn) validateGCP() error {
	if in.RoleARN == "" {
		in.RoleARN = gcp.AccountEmail(in.AccountID, gcp.ReadAccountName)
	}
	if !gcp.ValidAccountEmail(in.RoleARN) {
		return errors.New("that is not a service account; it looks like " + gcp.AccountEmail(in.AccountID, gcp.ReadAccountName))
	}
	if gcp.ProjectOf(in.RoleARN) != in.AccountID {
		return errors.New("that service account is in another project than " + in.AccountID)
	}
	if in.Manage && in.ManageRoleARN == "" {
		in.ManageRoleARN = gcp.AccountEmail(in.AccountID, gcp.ManageAccountName)
	}
	if err := checkGCPManage(in.ManageRoleARN, in.AccountID, in.RoleARN); err != nil {
		return err
	}
	return in.checkEnvironment()
}

// validateAzure checks a subscription. The roles are not the person's to
// name: reading is always Azure's own Reader at the subscription, and
// changes always the subscription's Argus manage role.
func (in *cloudAccountIn) validateAzure() error {
	reader := azure.RoleID(in.AccountID, azure.ReaderRoleID)
	if in.RoleARN == "" {
		in.RoleARN = reader
	}
	if in.RoleARN != reader {
		return errors.New("Argus reads a subscription through Azure's Reader role at the subscription, and no other")
	}
	if in.Manage && in.ManageRoleARN == "" {
		in.ManageRoleARN = azure.RoleID(in.AccountID, azure.ManageRoleID(in.AccountID))
	}
	if err := checkAzureManage(in.ManageRoleARN, in.AccountID, in.RoleARN); err != nil {
		return err
	}
	return in.checkEnvironment()
}

// checkEnvironment defaults the environment and refuses one Argus has no
// rules for.
func (in *cloudAccountIn) checkEnvironment() error {
	if in.Environment == "" {
		in.Environment = "production"
	}
	for _, e := range CloudEnvironments {
		if in.Environment == e {
			return nil
		}
	}
	return errors.New("the environment is production, staging or development")
}

// postCloudAccount connects an account: the role is assumed as the person
// connecting it, so the first entry CloudTrail has for Argus names them.
func (a *API) postCloudAccount(w http.ResponseWriter, r *http.Request) {
	actor, ok := a.cloudAdmin(w, r, "connecting a cloud account")
	if !ok {
		return
	}
	var in cloudAccountIn
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := in.validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	ident, err := a.cloudIdentity(r.Context(), in.Provider, strings.TrimSpace(in.Identity))
	if err != nil {
		a.refuseCloudIdentity(r, actor, cloudTarget(in.Provider, in.AccountID, in.Name), in.Identity, err)
		writeErr(w, identityStatus(err), err.Error())
		return
	}
	p := ident.Provider
	ext, err := a.cloudExternalID(r.Context(), in.Provider, in.AccountID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	acct := cloud.Account{Provider: in.Provider, AccountID: in.AccountID, RoleARN: in.RoleARN, ExternalID: ext}
	vctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	id, err := p.Verify(vctx, acct, cloud.Actor(actor))
	cancel()
	if err != nil {
		a.auditAsset(r, AuditEvent{Action: "cloud.account.refused", Severity: "notice", ActorEmail: actor,
			Target: cloudTarget(in.Provider, in.AccountID, in.Name),
			Detail: "Could not connect " + in.RoleARN + ": " + err.Error()})
		next := ". Check the stack finished and the template came from this Argus."
		what := in.RoleARN
		if in.Provider == "gcp" {
			next = ". Check the command from this page finished without an error."
		}
		if in.Provider == "azure" {
			what = "subscription " + in.AccountID
			next = ". Check the command from this page finished without an error; Azure can take a few minutes to apply a new role."
		}
		writeErr(w, http.StatusUnprocessableEntity, "Argus could not use "+what+": "+err.Error()+next)
		return
	}
	access := "read only"
	if in.ManageRoleARN != "" {
		macct := acct
		macct.RoleARN = in.ManageRoleARN
		vctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		_, err := p.Verify(vctx, macct, cloud.Actor(actor))
		cancel()
		if err != nil {
			a.auditAsset(r, AuditEvent{Action: "cloud.account.refused", Severity: "notice", ActorEmail: actor,
				Target: cloudTarget(in.Provider, in.AccountID, in.Name),
				Detail: "Could not use the manage role " + in.ManageRoleARN + ": " + err.Error()})
			next := ". Check the stack was made from the read-and-change template, or connect read only."
			if in.Provider == "gcp" || in.Provider == "azure" {
				next = ". Check the command from this page, with changes allowed, finished without an error, or connect read only."
			}
			writeErr(w, http.StatusUnprocessableEntity, "Argus could read the account but not use the manage role: "+err.Error()+next)
			return
		}
		access = "read and change through " + in.ManageRoleARN
	}
	c, err := a.store.CreateCloudAccount(r.Context(), CloudAccount{
		Provider: in.Provider, Name: in.Name, AccountID: in.AccountID, RoleARN: in.RoleARN, ManageRoleARN: in.ManageRoleARN,
		Environment: in.Environment, IdentityARN: id.ARN, Regions: id.Regions, ConnectedBy: actor, Identity: ident.ID,
	})
	if errors.Is(err, ErrCloudAccountExists) {
		writeErr(w, http.StatusConflict, cloudAccountWord(in.Provider)+" "+in.AccountID+" is already connected")
		return
	}
	if err != nil {
		a.fail(w, "connect cloud account", err)
		return
	}
	a.auditAsset(r, AuditEvent{Action: "cloud.account.connected", Severity: "notice", ActorEmail: actor,
		Target: cloudTarget(c.Provider, c.AccountID, c.Name),
		Detail: "Connected " + access + " with the identity " + ident.Name + " (" + ident.ID + "), reading through " + c.RoleARN + " as " + id.ARN + ", " + c.Environment + ", " +
			strconv.Itoa(len(id.Regions)) + " regions."})
	a.syncCloudAccountSoon(r.Context(), c)
	writeJSON(w, http.StatusCreated, c)
}

func (a *API) deleteCloudAccount(w http.ResponseWriter, r *http.Request) {
	actor, ok := a.cloudAdmin(w, r, "disconnecting a cloud account")
	if !ok {
		return
	}
	c, err := a.store.ArchiveCloudAccount(r.Context(), r.PathValue("id"), actor)
	if errors.Is(err, ErrCloudAccountNotFound) {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		a.fail(w, "disconnect cloud account", err)
		return
	}
	a.auditAsset(r, AuditEvent{Action: "cloud.account.disconnected", Severity: "notice", ActorEmail: actor,
		Target: cloudTarget(c.Provider, c.AccountID, c.Name),
		Detail: "Disconnected. Argus no longer reads or changes it, and nothing in the account was changed by disconnecting: " +
			"its instances, disks and tags are as they were. Changes still waiting for a decision were cancelled. " +
			cloudLeftBehind(c.Provider)})
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) postCloudSync(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.cloudAdmin(w, r, "reading a cloud account again"); !ok {
		return
	}
	c, err := a.store.CloudAccount(r.Context(), r.PathValue("id"))
	if errors.Is(err, ErrCloudAccountNotFound) {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		a.fail(w, "cloud account", err)
		return
	}
	a.syncCloudAccountSoon(r.Context(), c)
	writeJSON(w, http.StatusAccepted, map[string]string{"state": "reading"})
}

func (a *API) getCloudResources(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.cloudViewer(w, r); !ok {
		return
	}
	kind := cloud.Kind(r.URL.Query().Get("kind"))
	if !cloud.ValidKind(kind) {
		writeErr(w, http.StatusBadRequest, "kind is one of instance, volume, firewall, network, subnet, address")
		return
	}
	items, err := a.store.CloudResources(r.Context(), kind)
	if err != nil {
		a.fail(w, "cloud resources", err)
		return
	}
	if kind == cloud.KindInstance {
		assets, err := a.store.Assets(r.Context())
		if err != nil {
			a.fail(w, "cloud resources", err)
			return
		}
		reported, err := a.store.AgentAddresses(r.Context())
		if err != nil {
			a.fail(w, "cloud resources", err)
			return
		}
		instances, err := a.store.AgentInstances(r.Context())
		if err != nil {
			a.fail(w, "cloud resources", err)
			return
		}
		matchServers(items, assets, reported, instances)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// matchServers links instances to servers: first by what each server's agent
// read from the cloud's metadata service, then by address, then by name. The
// console says which.
//
// A reported instance counts only in the account and region the agent named,
// and only when one server reports it: two servers claiming one instance link
// neither by report, since one of them is wrong. A server whose agent reports
// an instance is never matched to a different instance by address or name.
//
// An address is the server's own (the one sessions go to) or any its agent
// reports on its interfaces: a server added by its public name, or behind
// NAT, still reports its private address, which is what EC2 lists. The
// server's own address wins; a reported address two servers share links
// neither, rather than the wrong one. A
// name is the server's hostname or its first label, so ip-10-0-0-5 and
// web-01.example.com both match an instance named that.
func matchServers(items []CloudItem, assets []Asset, reported map[string][]AssetAddress, instances map[string]HostCloud) {
	byID := map[string]Asset{}
	claimed := map[string]int{}
	pinned := map[string]bool{} // assets whose agent named their instance
	for _, s := range assets {
		c, ok := instances[s.ID]
		if !ok {
			continue
		}
		k := c.Provider + "/" + c.Account + "/" + c.Region + "/" + c.ID
		claimed[k]++
		byID[k] = s
		pinned[s.ID] = true
	}
	for i := range items {
		it := items[i]
		k := it.Provider + "/" + it.ProviderAccount + "/" + it.Resource.Region + "/" + it.Resource.ID
		if s, ok := byID[k]; ok && claimed[k] == 1 {
			items[i].Server = &CloudServerMatch{ID: s.ID, Hostname: s.Hostname, By: "agent"}
		}
	}

	byAddr, byReport, byName := map[string]Asset{}, map[string]Asset{}, map[string]Asset{}
	shared := map[string]bool{}
	for _, s := range assets {
		if pinned[s.ID] {
			continue
		}
		if s.Address != "" {
			byAddr[s.Address] = s
		}
		for _, a := range reported[s.ID] {
			if o, ok := byReport[a.Address]; ok && o.ID != s.ID {
				shared[a.Address] = true
			}
			byReport[a.Address] = s
		}
		h := strings.ToLower(s.Hostname)
		byName[h] = s
		if short, _, ok := strings.Cut(h, "."); ok && short != "" {
			if _, taken := byName[short]; !taken {
				byName[short] = s
			}
		}
	}
	for i := range items {
		if items[i].Server != nil {
			continue
		}
		r := items[i].Resource
		ips := append(append([]string{}, r.Addresses...), r.PublicIP)
		for _, ip := range ips {
			if s, ok := byAddr[ip]; ok && ip != "" {
				items[i].Server = &CloudServerMatch{ID: s.ID, Hostname: s.Hostname, By: "address"}
				break
			}
		}
		for _, ip := range ips {
			if items[i].Server != nil {
				break
			}
			if s, ok := byReport[ip]; ok && ip != "" && !shared[ip] {
				items[i].Server = &CloudServerMatch{ID: s.ID, Hostname: s.Hostname, By: "address"}
			}
		}
		if items[i].Server == nil && r.Name != r.ID {
			if s, ok := byName[strings.ToLower(r.Name)]; ok {
				items[i].Server = &CloudServerMatch{ID: s.ID, Hostname: s.Hostname, By: "name"}
			}
		}
	}
}

// cloudLeftBehind says what disconnecting leaves in the account, for
// whoever has to remove it there.
func cloudLeftBehind(provider string) string {
	switch provider {
	case "gcp":
		return "The service accounts in the project are still there until someone deletes them."
	case "azure":
		return "argus-control's role assignments in the subscription, and the Argus manage role if it was made, are still there until someone removes them under Access control (IAM)."
	}
	return "The roles in the account are still there until someone deletes their stack."
}

func cloudTarget(provider, accountID, name string) string {
	return provider + " account " + accountID + " (" + name + ")"
}

// checkManageRole checks a manage role ARN beside the read role: in the
// same account, and not the read role itself.
func checkManageRole(arn, accountID, readRole string) error {
	if arn == "" {
		return nil
	}
	if !aws.ValidRoleARN(arn) {
		return errors.New("the manage role is not an IAM role ARN; it looks like arn:aws:iam::" + accountID + ":role/" + aws.ManageRoleName)
	}
	if strings.Split(arn, ":")[4] != accountID {
		return errors.New("the manage role is in another account than " + accountID)
	}
	if arn == readRole {
		return errors.New("the manage role must be a different role from the read role")
	}
	return nil
}

// checkGCPManage refuses a manage account that is not a service account in
// the project, or is the read account. Empty is read only.
func checkGCPManage(email, project, read string) error {
	if email == "" {
		return nil
	}
	if !gcp.ValidAccountEmail(email) {
		return errors.New("the manage account is not a service account; it looks like " + gcp.AccountEmail(project, gcp.ManageAccountName))
	}
	if gcp.ProjectOf(email) != project {
		return errors.New("the manage account is in another project than " + project)
	}
	if email == read {
		return errors.New("the manage account must be a different service account from the read one")
	}
	return nil
}

// checkAzureManage checks a manage role beside Reader: the subscription's
// own Argus manage role, and no other.
func checkAzureManage(role, subscription, _ string) error {
	if role == "" {
		return nil
	}
	if role != azure.RoleID(subscription, azure.ManageRoleID(subscription)) {
		return errors.New("Argus changes a subscription through its " + azure.ManageRoleName + " role, made by the command on the Cloud page, and no other")
	}
	return nil
}

// putCloudManage lets Argus change an account that was read only: the
// person deployed the manage template over the stack and pastes the new
// role, which Argus assumes as them before keeping it.
func (a *API) putCloudManage(w http.ResponseWriter, r *http.Request) {
	actor, ok := a.cloudAdmin(w, r, "allowing changes in a cloud account")
	if !ok {
		return
	}
	var in struct {
		RoleARN string `json:"roleArn"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	c, err := a.store.CloudAccount(r.Context(), r.PathValue("id"))
	if errors.Is(err, ErrCloudAccountNotFound) {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		a.fail(w, "cloud account", err)
		return
	}
	in.RoleARN = strings.TrimSpace(in.RoleARN)
	check := checkManageRole
	if c.Provider == "gcp" {
		if in.RoleARN == "" {
			in.RoleARN = gcp.AccountEmail(c.AccountID, gcp.ManageAccountName)
		}
		check = checkGCPManage
	} else if c.Provider == "azure" {
		if in.RoleARN == "" {
			in.RoleARN = azure.RoleID(c.AccountID, azure.ManageRoleID(c.AccountID))
		}
		check = checkAzureManage
	} else if in.RoleARN == "" {
		in.RoleARN = cloudRoleARN(c.AccountID, aws.ManageRoleName)
	}
	if err := check(in.RoleARN, c.AccountID, c.RoleARN); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	p, err := a.cloudProviderFor(r.Context(), c)
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	ext, err := a.cloudExternalID(r.Context(), c.Provider, c.AccountID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	vctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	_, err = p.Verify(vctx, cloud.Account{Provider: c.Provider, AccountID: c.AccountID, RoleARN: in.RoleARN, ExternalID: ext}, cloud.Actor(actor))
	cancel()
	if err != nil {
		a.auditAsset(r, AuditEvent{Action: "cloud.account.refused", Severity: "notice", ActorEmail: actor,
			Target: cloudTarget(c.Provider, c.AccountID, c.Name),
			Detail: "Could not use the manage role " + in.RoleARN + ": " + err.Error()})
		next := ". Check the stack update finished."
		switch c.Provider {
		case "gcp":
			next = ". Check the command finished without an error."
		case "azure":
			next = ". Check the command finished without an error; Azure can take a few minutes to apply a new role."
		}
		writeErr(w, http.StatusUnprocessableEntity, "Argus could not use that role: "+err.Error()+next)
		return
	}
	c, err = a.store.SetCloudManageRole(r.Context(), c.ID, in.RoleARN)
	if err != nil {
		a.fail(w, "cloud account", err)
		return
	}
	a.auditAsset(r, AuditEvent{Action: "cloud.account.manage_allowed", Severity: "notice", ActorEmail: actor,
		Target: cloudTarget(c.Provider, c.AccountID, c.Name),
		Detail: "Argus may now make changes in this account, through " + in.RoleARN + "."})
	// Read what the role may do now, as an update to the stack changes it.
	a.syncCloudAccountSoon(r.Context(), c)
	writeJSON(w, http.StatusOK, c)
}

// deleteCloudManage makes an account read only again. The role stays in
// the account until someone deploys the read-only template over it.
func (a *API) deleteCloudManage(w http.ResponseWriter, r *http.Request) {
	actor, ok := a.cloudAdmin(w, r, "making a cloud account read only")
	if !ok {
		return
	}
	c, err := a.store.SetCloudManageRole(r.Context(), r.PathValue("id"), "")
	if errors.Is(err, ErrCloudAccountNotFound) {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		a.fail(w, "cloud account", err)
		return
	}
	a.auditAsset(r, AuditEvent{Action: "cloud.account.manage_removed", Severity: "notice", ActorEmail: actor,
		Target: cloudTarget(c.Provider, c.AccountID, c.Name),
		Detail: "Argus no longer changes anything in this account. The manage role is still in it until the read-only template is deployed over the stack."})
	writeJSON(w, http.StatusOK, c)
}
