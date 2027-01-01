package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/control/cloud"
	"github.com/gsoultan/argus/internal/control/cloud/azure"
	"github.com/gsoultan/argus/internal/control/cloud/gcp"
)

/*
Changing an instance's size. Every cloud Argus manages changes the size of a
stopped instance only (Azure can resize a running VM, but only by restarting
it). A stopped one is resized as it is. A running one can be too, when the
person asks for it in so many words: Argus then stops it, changes its size
and starts it again, as one change with one approval, so following a
suggestion does not mean three trips through Approvals. If the new size will
not take or will not start, Argus puts the old size back and starts that, so
the server is not left down by a change meant to fix its size.
*/

// How long each step of a resize of a running instance may take. AWS
// stops most instances within a minute or two; one that is busy flushing
// to disk can take longer, and Argus waits rather than forcing it.
const (
	resizeStopWait  = 10 * time.Minute
	resizeStartWait = 5 * time.Minute
	// resizeRestartTimeout bounds the whole change: the stop, the resize,
	// the start and, if need be, putting the old size back and starting that.
	resizeRestartTimeout = 25 * time.Minute
)

// resizePoll is how often Argus reads the instance's state while it waits.
var resizePoll = 5 * time.Second

// applyTimeout bounds one change's calls to the provider.
func applyTimeout(ch CloudChange) time.Duration {
	if ch.Action == cloud.ActionResize {
		var s cloudResizeSpec
		if json.Unmarshal(ch.Spec, &s) == nil && s.Restart {
			return resizeRestartTimeout
		}
	}
	return cloudApplyTimeout
}

// planResize checks a resize and words it for the approver.
func (a *API) planResize(r *http.Request, m cloudManaged, in *cloudChangeIn, inst cloud.Resource, ch CloudChange) (CloudChange, int, error) {
	provider := m.acct.Provider
	var s cloudResizeSpec
	if err := json.Unmarshal(in.Spec, &s); err != nil || !validSizeFor(provider, s.Size) {
		switch provider {
		case "gcp":
			return ch, http.StatusBadRequest, errors.New("pick a machine type, like e2-medium")
		case "azure":
			return ch, http.StatusBadRequest, errors.New("pick a VM size, like Standard_B2s")
		}
		return ch, http.StatusBadRequest, errors.New("pick an instance type, like t3.medium")
	}
	if strings.EqualFold(s.Size, inst.Size) {
		return ch, http.StatusBadRequest, errors.New(inst.Name + " is already " + inst.Size)
	}
	switch inst.State {
	case "stopped":
		// Nothing to stop, so nothing to start again either.
		s.Restart = false
	case "running":
		if !s.Restart {
			noun, thing := "size", "instance"
			if provider == "gcp" {
				noun = "machine type"
			}
			if provider == "gcp" || provider == "azure" {
				thing = "VM"
			}
			return ch, http.StatusConflict, errors.New(inst.Name + " is running, and " + cloudProviderName(provider) +
				" changes the " + noun + " of a stopped " + thing + " only. Ask for it to be stopped, changed and started again, or stop it first")
		}
		if _, ok := m.manager.(cloud.PowerStater); !ok {
			return ch, http.StatusNotImplemented, errors.New("Argus cannot stop, resize and start an instance in " + cloudProviderName(provider) + " as one change yet; stop it first")
		}
	default:
		return ch, http.StatusConflict, errors.New(inst.Name + " is " + inst.State + "; wait until it is running or stopped")
	}
	s.From = inst.Size
	ch.Spec, _ = json.Marshal(s)
	ch.Summary = "Change " + inst.Name + " from " + inst.Size + " to " + s.Size
	if s.Restart {
		ch.Summary = "Stop " + inst.Name + ", change it from " + inst.Size + " to " + s.Size + " and start it again (it is down for a few minutes" +
			a.addressWords(r.Context(), m, inst) + ")"
	}
	return ch, http.StatusOK, nil
}

func validSizeFor(provider, size string) bool {
	switch provider {
	case "gcp":
		return gcp.ValidMachineType(size)
	case "azure":
		return azure.ValidSize(size)
	}
	return cloud.ValidSize(size)
}

// addressWords says what a stop and start does to the instance's public
// address: one that is not reserved is given up and a new one is given.
func (a *API) addressWords(ctx context.Context, m cloudManaged, inst cloud.Resource) string {
	if inst.PublicIP == "" {
		return ""
	}
	if a.addressKept(ctx, m, inst.PublicIP) {
		return "; it keeps its public address " + inst.PublicIP
	}
	return "; its public address " + inst.PublicIP + " changes"
}

// addressKept is whether a public address survives a stop: an Elastic IP
// on AWS, a reserved address on Google Cloud, a static one on Azure.
func (a *API) addressKept(ctx context.Context, m cloudManaged, ip string) bool {
	list, err := a.store.CloudResources(ctx, cloud.KindAddress)
	if err != nil {
		return false
	}
	for _, it := range list {
		r := it.Resource
		if it.AccountID != m.acct.ID || r.PublicIP != ip {
			continue
		}
		// Every public address on Azure is a resource of its own; only a
		// static one is kept when the VM is deallocated.
		if m.acct.Provider == "azure" && r.Details["allocation"] != "static" {
			return false
		}
		return true
	}
	return false
}

// applyResizeRestart stops a running instance, changes its size and starts
// it again. If the new size will not take or will not start, it puts the
// old size back and starts that, and the change fails saying so.
func (a *API) applyResizeRestart(ctx context.Context, m cloudManaged, ch CloudChange, s cloudResizeSpec) (cloud.Result, error) {
	ps, ok := m.manager.(cloud.PowerStater)
	if !ok {
		return cloud.Result{}, errors.New("Argus cannot read the instance's state in " + cloudProviderName(m.acct.Provider) + "; nothing was changed")
	}
	rs := resizeRun{m: m, ps: ps, actor: cloud.Actor(ch.RequestedBy), region: ch.Region, id: ch.ResourceID,
		name: ch.ResourceName, word: cloudProviderName(m.acct.Provider)}
	st, err := ps.PowerState(ctx, m.target, rs.actor, rs.region, rs.id)
	if err != nil {
		return cloud.Result{}, fmt.Errorf("Argus could not read whether %s is running, so it changed nothing: %w", rs.name, err)
	}
	stopped := false
	switch st {
	case "stopped":
		// Someone stopped it since this was asked for. Resize it, and leave
		// it as they left it.
	case "running":
		if _, err := m.manager.Power(ctx, m.target, rs.actor, rs.region, rs.id, cloud.ActionStop); err != nil {
			return cloud.Result{}, fmt.Errorf("%s did not stop %s, so nothing was changed: %w", rs.word, rs.name, err)
		}
		stopped = true
		if err := rs.wait(ctx, "stopped", resizeStopWait); err != nil {
			// It may still be stopping. Starting it now would race the stop,
			// so nothing more is done, and the person is told what to do.
			return cloud.Result{}, fmt.Errorf("%s was asked to stop but %v; its size was not changed. Once it has stopped, start it from its panel", rs.name, err)
		}
	default:
		return cloud.Result{}, fmt.Errorf("%s is %s, so Argus changed nothing; ask again once it is running or stopped", rs.name, st)
	}
	res, err := m.manager.Resize(ctx, m.target, rs.actor, rs.region, rs.id, s.Size)
	if err != nil {
		why := fmt.Sprintf("%s refused %s: %v", rs.word, s.Size, err)
		if !stopped {
			return cloud.Result{}, fmt.Errorf("%s. %s is still %s, and stopped", why, rs.name, s.From)
		}
		return cloud.Result{}, rs.bringBack(ctx, why, "", s.From)
	}
	if !stopped {
		res.Detail = rs.name + " was already stopped, so Argus changed its size and left it stopped"
		return res, nil
	}
	if err := rs.start(ctx); err != nil {
		why := fmt.Sprintf("%s changed it to %s but could not start it: %v", rs.word, s.Size, err)
		if errors.Is(err, errStillStarting) {
			// It may yet come up; changing it under a start would race it.
			return res, fmt.Errorf("%s. Look at it in a few minutes; if it stopped, start it from its panel", why)
		}
		return res, rs.bringBack(ctx, why, s.From, s.From)
	}
	res.Detail = "Stopped " + rs.name + ", changed it to " + s.Size + " and started it again"
	return res, nil
}

// resizeRun is one resize of a running instance, for its steps.
type resizeRun struct {
	m                      cloudManaged
	ps                     cloud.PowerStater
	actor                  cloud.Actor
	region, id, name, word string
}

var errStillStarting = errors.New("it had not finished starting")

// start starts the instance and waits until it runs.
func (rs resizeRun) start(ctx context.Context) error {
	if _, err := rs.m.manager.Power(ctx, rs.m.target, rs.actor, rs.region, rs.id, cloud.ActionStart); err != nil {
		return err
	}
	return rs.wait(ctx, "running", resizeStartWait)
}

// bringBack starts the instance again after a step failed, first putting
// size back when it is set, and words the failure with what it did.
func (rs resizeRun) bringBack(ctx context.Context, why, size, from string) error {
	if size != "" {
		if _, err := rs.m.manager.Resize(ctx, rs.m.target, rs.actor, rs.region, rs.id, size); err != nil {
			return fmt.Errorf("%s. Putting %s back failed too (%v), so %s is stopped; change its size and start it from its panel", why, size, err, rs.name)
		}
	}
	if err := rs.start(ctx); err != nil {
		return fmt.Errorf("%s. It is %s again, but starting it failed too (%v); start it from its panel", why, from, err)
	}
	return fmt.Errorf("%s. Argus started %s again as %s, so it is back as it was", why, rs.name, from)
}

// wait reads the instance's state until it is want, for at most bound.
// Reading the state may fail for a moment; only the last failure is told.
func (rs resizeRun) wait(ctx context.Context, want string, bound time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	last, moved := "", false
	var lastErr error
	for {
		st, err := rs.ps.PowerState(ctx, rs.m.target, rs.actor, rs.region, rs.id)
		if err == nil {
			if st == want {
				return nil
			}
			if st == "terminated" || st == "shutting-down" {
				return fmt.Errorf("it is %s", st)
			}
			// A start the cloud gives up on ends stopped again, as AWS does
			// when it has no room for the size after all.
			if want == "running" && st == "stopped" && moved {
				return errors.New("it stopped again instead of running")
			}
			if st != last && last != "" {
				moved = true
			}
			if st == "pending" || st == "stopping" {
				moved = true
			}
			last = st
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			if want == "running" && last != "stopped" {
				return errStillStarting
			}
			if last != "" {
				return fmt.Errorf("it was still %s after %s", last, bound)
			}
			return fmt.Errorf("Argus could not read its state for %s: %v", bound, lastErr)
		case <-time.After(resizePoll):
		}
	}
}
