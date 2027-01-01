package cloud

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

// Fake is an in-memory provider for tests. It records every call with the
// actor it ran for, so a test can assert the source identity as well as the
// result.
type Fake struct {
	mu sync.Mutex
	// Name is what Kind returns; "aws" when empty.
	Name string
	// BaseIdentity and BaseErr are what Base answers.
	BaseIdentity Base
	BaseErr      error
	// Roles maps a role ARN to the external id it requires. Verify and
	// Inventory refuse any other pair, as a trust policy would.
	Roles map[string]string
	// Regions is what Verify reports.
	Regions []string
	// Resources is the inventory, by region.
	Resources map[string][]Resource
	// RegionErr fails Inventory for one region.
	RegionErr map[string]error
	// Calls is every Verify and Inventory, as "verify <actor>" or
	// "inventory <region> <actor>".
	Calls []string
	// Now is the read time; time.Now when nil.
	Now func() time.Time
	// Protected is termination protection, by instance id.
	Protected map[string]bool
	// Labelled is every resource labelled by kind, as "kind id", for a
	// provider that labels that way.
	Labelled []string
	// Console is what each instance wrote to its console, by id.
	Console map[string]string
	// Configs is each instance's settings, by id, beyond termination
	// protection (which Protected holds).
	Configs map[string]InstanceConfig
	// LastUserData is what the last launch would have run at first boot.
	LastUserData string
	// LastLaunch is the last launch's spec, and LaunchErr fails launching
	// an instance of that name.
	LastLaunch LaunchSpec
	LaunchErr  map[string]error
	// PowerErr fails starting or stopping one instance, by id, in Power
	// and in any PowerMany that names it.
	PowerErr map[string]error
	// ResizeErr refuses a resize to a size, as AWS refuses a type the
	// instance cannot take.
	ResizeErr map[string]error
	// StartErr fails starting any instance of a size, as AWS does when it
	// has no capacity for that type.
	StartErr map[string]error
	// StateErr fails reading an instance's power state, by id.
	StateErr map[string]error
	// StorageErr fails the next storage call of an action.
	StorageErr map[Action]error
	// PriceBump is added to every quote's hourly price, as AWS changing it.
	PriceBump float64
	// Bought is every commitment bought, as its offer id.
	Bought []string
	// Missing is what ManageMissing answers.
	Missing []string
	// CostRows is what the account is billed, CostForecast its month-end
	// forecast, and CostErr a billing read's failure.
	CostRows     []CostRow
	CostForecast *float64
	CostErr      error
	// Stack is the argus-access stack DeployAccess makes.
	Stack FakeStack
	// AccountErr fails the account-wide read.
	AccountErr error
	// Floors is every Auto Scaling group made for a scale group, by name.
	Floors map[string]*FakeFloor

	reqs, launched, made int
}

// ErrAccessDenied is the fake's answer to a role it would not let in.
var ErrAccessDenied = errors.New("AccessDenied: not authorized to perform sts:AssumeRole")

func (f *Fake) Kind() string {
	if f.Name == "" {
		return "aws"
	}
	return f.Name
}

func (f *Fake) Base(context.Context) (Base, error) {
	if f.BaseErr != nil {
		return Base{}, f.BaseErr
	}
	return f.BaseIdentity, nil
}

func (f *Fake) admit(a Account) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	want, ok := f.Roles[a.RoleARN]
	if !ok || want != a.ExternalID {
		return ErrAccessDenied
	}
	return nil
}

// Grant lets roleARN in for externalID, as a trust policy naming it would.
// Tests use it rather than writing Roles directly: connecting an account
// starts a background sync that reads Roles under f.mu, so an unlocked write
// after any request that connects races with it.
func (f *Fake) Grant(roleARN, externalID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Roles == nil {
		f.Roles = map[string]string{}
	}
	f.Roles[roleARN] = externalID
}

func (f *Fake) Verify(_ context.Context, a Account, actor Actor) (Identity, error) {
	f.record("verify " + string(actor))
	if err := f.admit(a); err != nil {
		return Identity{}, err
	}
	return Identity{ARN: a.RoleARN, AccountID: a.AccountID, Regions: append([]string(nil), f.Regions...)}, nil
}

func (f *Fake) Inventory(_ context.Context, a Account, region string, kinds []Kind) (Snapshot, error) {
	f.record("inventory " + region + " " + string(SyncActor))
	if err := f.admit(a); err != nil {
		return Snapshot{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.RegionErr[region]; err != nil {
		return Snapshot{}, err
	}
	want := map[Kind]bool{}
	for _, k := range kinds {
		want[k] = true
	}
	var out []Resource
	for _, r := range f.Resources[region] {
		if want[r.Kind] {
			out = append(out, r.copied())
		}
	}
	now := time.Now()
	if f.Now != nil {
		now = f.Now()
	}
	return Snapshot{Region: region, Kinds: kinds, Resources: out, ReadAt: now}, nil
}

// Edit changes the fake's fields under its lock, for a test that changes
// what the cloud holds while a read may still be going.
func (f *Fake) Edit(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *Fake) record(s string) {
	f.mu.Lock()
	f.Calls = append(f.Calls, s)
	f.mu.Unlock()
}

// CallLog returns a copy of the calls so far.
func (f *Fake) CallLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.Calls...)
}

// The fake as a Manager: changes edit Resources in place, so the next
// Inventory sees them, and every call is recorded with its actor.

func (f *Fake) find(region, id string) (int, error) {
	return f.findKind(region, KindInstance, id)
}

func (f *Fake) findKind(region string, kind Kind, id string) (int, error) {
	for i, r := range f.Resources[region] {
		if r.ID == id && r.Kind == kind {
			return i, nil
		}
	}
	return -1, fmt.Errorf("NotFound: no %s %s in %s", kind, id, region)
}

func (f *Fake) findAny(region, id string) (int, error) {
	for i, r := range f.Resources[region] {
		if r.ID == id {
			return i, nil
		}
	}
	return -1, errors.New("NotFound: no resource " + id + " in " + region)
}

func (f *Fake) request() string {
	f.reqs++
	return fmt.Sprintf("req-%04d", f.reqs)
}

func (f *Fake) Images(_ context.Context, a Account, actor Actor, region string) ([]Image, error) {
	f.record("images " + region + " " + string(actor))
	if err := f.admit(a); err != nil {
		return nil, err
	}
	return []Image{{Family: "ubuntu-24.04", Label: "Ubuntu 24.04 LTS", ID: "ami-ubuntu", Name: "ubuntu-noble", Linux: true}}, nil
}

func (f *Fake) Launch(_ context.Context, a Account, actor Actor, s LaunchSpec) (Result, error) {
	f.record("launch " + s.Name + " " + string(actor))
	if err := f.admit(a); err != nil {
		return Result{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Resources == nil {
		f.Resources = map[string][]Resource{}
	}
	if e := f.LaunchErr[s.Name]; e != nil {
		return Result{}, e
	}
	f.launched++
	id := fmt.Sprintf("i-fake%04d", f.launched)
	tags := map[string]string{"Name": s.Name}
	for k, v := range s.Tags {
		tags[k] = v
	}
	f.Resources[s.Region] = append(f.Resources[s.Region], Resource{Kind: KindInstance, ID: id, Name: s.Name,
		Region: s.Region, State: "pending", Size: s.Size, Tags: tags, Details: map[string]string{}})
	if s.Protect {
		if f.Protected == nil {
			f.Protected = map[string]bool{}
		}
		f.Protected[id] = true
	}
	f.LastUserData = s.UserData
	f.LastLaunch = s
	return Result{ResourceID: id, RequestID: f.request()}, nil
}

func (f *Fake) Power(_ context.Context, a Account, actor Actor, region, id string, act Action) (Result, error) {
	f.record(string(act) + " " + id + " " + string(actor))
	if err := f.admit(a); err != nil {
		return Result{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	i, err := f.find(region, id)
	if err != nil {
		return Result{}, err
	}
	if e := f.PowerErr[id]; e != nil {
		return Result{}, e
	}
	if (act == ActionStop || act == ActionHibernate) && f.Configs[id].StopProtect {
		return Result{}, ErrStopProtected
	}
	if e := f.StartErr[f.Resources[region][i].Size]; act == ActionStart && e != nil {
		return Result{}, e
	}
	switch act {
	case ActionStart:
		f.Resources[region][i].State = "running"
	case ActionStop:
		f.Resources[region][i].State = "stopped"
	case ActionHibernate:
		if !f.Configs[id].Hibernation {
			return Result{}, errors.New("UnsupportedHibernationConfiguration: the instance was not launched with hibernation on")
		}
		f.Resources[region][i].State = "stopped"
	}
	return Result{ResourceID: id, RequestID: f.request()}, nil
}

func (f *Fake) InstanceConfig(_ context.Context, a Account, actor Actor, region, id string) (InstanceConfig, error) {
	f.record("config " + id + " " + string(actor))
	if err := f.admit(a); err != nil {
		return InstanceConfig{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	i, err := f.find(region, id)
	if err != nil {
		return InstanceConfig{}, err
	}
	c := f.Configs[id]
	c.TerminationProtect = f.Protected[id]
	if Burstable(f.Resources[region][i].Size) && c.CreditMode == "" {
		c.CreditMode = "standard"
	}
	return c, nil
}

func (f *Fake) Configure(_ context.Context, a Account, actor Actor, region, id string, s InstanceSettings) (Result, error) {
	f.record("configure " + id + " " + string(actor))
	if err := f.admit(a); err != nil {
		return Result{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.find(region, id); err != nil {
		return Result{}, err
	}
	if f.Configs == nil {
		f.Configs = map[string]InstanceConfig{}
	}
	c := f.Configs[id]
	if s.StopProtect != nil {
		c.StopProtect = *s.StopProtect
	}
	if s.RequireTokens != nil {
		c.RequireTokens = *s.RequireTokens
	}
	if s.CreditMode != "" {
		c.CreditMode = s.CreditMode
	}
	f.Configs[id] = c
	return Result{ResourceID: id, RequestID: f.request()}, nil
}

// PowerMany is Power for many instances in one call, failing as a whole
// when any of them would fail.
func (f *Fake) PowerMany(_ context.Context, a Account, actor Actor, region string, ids []string, act Action) (Result, error) {
	f.record(string(act) + "-many " + strings.Join(ids, ",") + " " + string(actor))
	if err := f.admit(a); err != nil {
		return Result{}, err
	}
	if len(ids) == 0 || len(ids) > MaxBulkPower {
		return Result{}, fmt.Errorf("between 1 and %d instances", MaxBulkPower)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	idx := make([]int, len(ids))
	for n, id := range ids {
		i, err := f.find(region, id)
		if err != nil {
			return Result{}, err
		}
		if e := f.PowerErr[id]; e != nil {
			return Result{}, e
		}
		if act == ActionStop && f.Configs[id].StopProtect {
			return Result{}, ErrStopProtected
		}
		idx[n] = i
	}
	for _, i := range idx {
		switch act {
		case ActionStart:
			f.Resources[region][i].State = "running"
		case ActionStop:
			f.Resources[region][i].State = "stopped"
		}
	}
	return Result{RequestID: f.request()}, nil
}

func (f *Fake) Resize(_ context.Context, a Account, actor Actor, region, id, size string) (Result, error) {
	f.record("resize " + id + " " + size + " " + string(actor))
	if err := f.admit(a); err != nil {
		return Result{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	i, err := f.find(region, id)
	if err != nil {
		return Result{}, err
	}
	if f.Resources[region][i].State != "stopped" {
		return Result{}, errors.New("IncorrectInstanceState: the instance must be stopped to change its type")
	}
	if e := f.ResizeErr[size]; e != nil {
		return Result{}, e
	}
	f.Resources[region][i].Size = size
	return Result{ResourceID: id, RequestID: f.request()}, nil
}

// PowerState is the instance's state in the fake's inventory, which a
// power call changes at once.
func (f *Fake) PowerState(_ context.Context, a Account, actor Actor, region, id string) (string, error) {
	f.record("state " + id + " " + string(actor))
	if err := f.admit(a); err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if e := f.StateErr[id]; e != nil {
		return "", e
	}
	i, err := f.find(region, id)
	if err != nil {
		return "", err
	}
	return f.Resources[region][i].State, nil
}

func (f *Fake) SetTags(_ context.Context, a Account, actor Actor, region, id string, set map[string]string, remove []string) (Result, error) {
	f.record("tags " + id + " " + string(actor))
	if err := f.admit(a); err != nil {
		return Result{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	i, err := f.findAny(region, id)
	if err != nil {
		return Result{}, err
	}
	r := &f.Resources[region][i]
	if r.Tags == nil {
		r.Tags = map[string]string{}
	}
	for k, v := range set {
		r.Tags[k] = v
	}
	for _, k := range remove {
		delete(r.Tags, k)
	}
	r.Name = Name(r.Tags, r.ID)
	return Result{ResourceID: id, RequestID: f.request()}, nil
}

func (f *Fake) Protect(_ context.Context, a Account, actor Actor, region, id string, on bool) (Result, error) {
	f.record(fmt.Sprintf("protect %s %v %s", id, on, actor))
	if err := f.admit(a); err != nil {
		return Result{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.find(region, id); err != nil {
		return Result{}, err
	}
	if f.Protected == nil {
		f.Protected = map[string]bool{}
	}
	f.Protected[id] = on
	return Result{ResourceID: id, RequestID: f.request()}, nil
}

func (f *Fake) PlanRemove(_ context.Context, a Account, actor Actor, region, id string) (RemovePlan, error) {
	f.record("plan-remove " + id + " " + string(actor))
	if err := f.admit(a); err != nil {
		return RemovePlan{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	i, err := f.find(region, id)
	if err != nil {
		return RemovePlan{}, err
	}
	r := f.Resources[region][i]
	p := RemovePlan{ID: r.ID, Name: r.Name, State: r.State, Size: r.Size, Protected: f.Protected[id],
		PublicIP: r.PublicIP, Volumes: []Volume{}}
	p.ManagedBy = ManagedBy(r.Tags)
	for _, l := range r.Links {
		if l.Kind == KindVolume {
			p.Volumes = append(p.Volumes, Volume{ID: l.ID, Device: l.Name, SizeGB: 8, Deleted: true})
		}
	}
	return p, nil
}

func (f *Fake) Remove(_ context.Context, a Account, actor Actor, region, id string, finalSnapshots bool) (Result, error) {
	f.record(fmt.Sprintf("remove %s snapshots=%v %s", id, finalSnapshots, actor))
	if err := f.admit(a); err != nil {
		return Result{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	i, err := f.find(region, id)
	if err != nil {
		return Result{}, err
	}
	if f.Protected[id] {
		return Result{}, ErrProtected
	}
	out := Result{ResourceID: id, RequestID: f.request()}
	if finalSnapshots {
		out.Snapshots = map[string]string{}
		for _, l := range f.Resources[region][i].Links {
			if l.Kind == KindVolume {
				out.Snapshots[l.ID] = "snap-" + l.ID
			}
		}
	}
	f.Resources[region][i].State = "shutting-down"
	return out, nil
}

var (
	_ Manager   = (*Fake)(nil)
	_ BulkPower = (*Fake)(nil)
)

// FakeStack is the fake's argus-access stack: what DeployAccess was given
// and where it stands.
type FakeStack struct {
	State    StackState
	Template string
	Actor    Actor
	// DeployErr fails the next DeployAccess.
	DeployErr error
}

// DeployAccess makes the stack in the fake's home account, the account of
// its base identity, and nowhere else. The test admits the roles itself.
func (f *Fake) DeployAccess(_ context.Context, accountID, template string, _ bool, actor Actor) (StackState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if HomeAccount(f.BaseIdentity.Principal) != accountID {
		return StackState{}, ErrNotHomeAccount
	}
	if f.Stack.DeployErr != nil {
		err := f.Stack.DeployErr
		f.Stack.DeployErr = nil
		return StackState{}, err
	}
	f.Calls = append(f.Calls, "deploy "+string(actor))
	f.Stack.Template, f.Stack.Actor = template, actor
	f.Stack.State = StackState{Status: "CREATE_IN_PROGRESS"}
	return f.Stack.State, nil
}

// AccessStack reports the fake's stack.
func (f *Fake) AccessStack(_ context.Context, accountID string) (StackState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if HomeAccount(f.BaseIdentity.Principal) != accountID {
		return StackState{}, ErrNotHomeAccount
	}
	return f.Stack.State, nil
}

var _ Deployer = (*Fake)(nil)

// AccountInventory answers the account-wide kinds from Resources under
// GlobalRegion, and AccountErr when set. It is not in Calls, so tests of
// the regional read see only the calls they always did.
func (f *Fake) AccountInventory(_ context.Context, a Account, _ []string) (Snapshot, error) {
	if err := f.admit(a); err != nil {
		return Snapshot{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.AccountErr != nil {
		return Snapshot{Region: GlobalRegion}, f.AccountErr
	}
	now := time.Now()
	if f.Now != nil {
		now = f.Now()
	}
	return Snapshot{Region: GlobalRegion, Kinds: append(slices.Clone(AccountKinds), ReservationKinds...), Resources: copiedAll(f.Resources[GlobalRegion]), ReadAt: now}, nil
}

// copied is r with its own slices and maps, as a provider's answer is: the
// fake goes on changing its resources after a read, while the reader may
// still be looking at what it got.
func (r Resource) copied() Resource {
	r.Addresses = slices.Clone(r.Addresses)
	r.Links = slices.Clone(r.Links)
	r.Rules = slices.Clone(r.Rules)
	r.Tags = maps.Clone(r.Tags)
	r.Details = maps.Clone(r.Details)
	return r
}

func copiedAll(rs []Resource) []Resource {
	var out []Resource
	for _, r := range rs {
		out = append(out, r.copied())
	}
	return out
}

func (f *Fake) ConsoleOutput(_ context.Context, a Account, actor Actor, region, id string) (ConsoleText, error) {
	f.record("console " + id + " " + string(actor))
	if err := f.admit(a); err != nil {
		return ConsoleText{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.find(region, id); err != nil {
		return ConsoleText{}, err
	}
	now := time.Now()
	if f.Now != nil {
		now = f.Now()
	}
	return ConsoleText{Text: f.Console[id], At: &now}, nil
}
