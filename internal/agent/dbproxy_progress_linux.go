//go:build linux

package agent

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// The steps of replacing a PgBouncer, as the console shows them while they
// run. A replacement takes up to a couple of minutes (PgBouncer is given 30
// seconds to finish its transactions), and a spinner on a button said
// nothing about where it was.
const (
	stepLookup = "lookup"
	stepBeside = "beside"
	stepStop   = "stop"
	stepMove   = "move"
	stepCheck  = "check"
)

var stepText = map[string]string{
	stepLookup: "Set up Argus’s sign-in check in Postgres",
	stepBeside: "Start the pool beside PgBouncer",
	stepStop:   "Let PgBouncer finish its queries and stop",
	stepMove:   "Move the pool onto PgBouncer’s port",
	stepCheck:  "Check the pool can sign in to Postgres",
}

// bouncerSteps are an operation's steps, in order.
func bouncerSteps(op string) []string {
	switch op {
	case tunnel.PgBouncerRehearse:
		return []string{stepLookup, stepBeside}
	case tunnel.PgBouncerCutover:
		return []string{stepStop, stepMove, stepCheck}
	case tunnel.PgBouncerReplace:
		return []string{stepLookup, stepBeside, stepStop, stepMove, stepCheck}
	}
	return nil
}

// progressKeep is how long an ended replacement's steps stay to be read.
const progressKeep = 10 * time.Minute

// bouncerProgress is one PgBouncer's replacement as it runs. Every method
// is safe on nil, so a step that runs outside a tracked operation (tests,
// a cutover called by a replace) needs no check.
type bouncerProgress struct {
	mu  sync.Mutex
	p   tunnel.PgBouncerProgress
	end time.Time
}

var (
	progressMu sync.Mutex
	progresses = map[string]*bouncerProgress{}
)

// startProgress tracks op on the PgBouncer at config, replacing what was
// tracked for it before.
func startProgress(config, op string) *bouncerProgress {
	ids := bouncerSteps(op)
	if len(ids) == 0 {
		return nil
	}
	p := &bouncerProgress{p: tunnel.PgBouncerProgress{Op: op, Started: now3339()}}
	for _, id := range ids {
		p.p.Steps = append(p.p.Steps, tunnel.PgBouncerStep{ID: id, Text: stepText[id], State: "waiting"})
	}
	progressMu.Lock()
	progresses[config] = p
	progressMu.Unlock()
	return p
}

// progressOf is a copy of what is tracked for config, if anything is.
func progressOf(config string) *tunnel.PgBouncerProgress {
	progressMu.Lock()
	p := progresses[config]
	progressMu.Unlock()
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.end.IsZero() && time.Since(p.end) > progressKeep {
		return nil
	}
	out := p.p
	out.Steps = slices.Clone(p.p.Steps)
	return &out
}

// step starts step id with detail: the one running before it is done.
func (p *bouncerProgress) step(id, detail string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.p.Steps {
		s := &p.p.Steps[i]
		switch {
		case s.ID == id:
			s.State, s.Detail, s.Started = "running", detail, now3339()
			return
		case s.State == "running":
			s.State = "done"
		}
	}
}

// skip marks step id as not needed, with why.
func (p *bouncerProgress) skip(id, why string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.p.Steps {
		if s := &p.p.Steps[i]; s.ID == id {
			s.State, s.Detail = "skipped", why
		}
	}
}

// detail says what the running step is doing now.
func (p *bouncerProgress) detail(detail string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.p.Steps {
		if s := &p.p.Steps[i]; s.State == "running" {
			s.Detail = detail
		}
	}
}

// finish ends the operation: the running step done, or failed with err.
func (p *bouncerProgress) finish(err error) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.p.Steps {
		if s := &p.p.Steps[i]; s.State == "running" {
			s.State = "done"
			if err != nil {
				s.State = "failed"
			}
		}
	}
	if err != nil {
		p.p.Error = err.Error()
	}
	p.end = time.Now()
	p.p.Finished = p.end.UTC().Format(time.RFC3339)
}

func now3339() string { return time.Now().UTC().Format(time.RFC3339) }

type progressKey struct{}

// withProgress is ctx carrying p, for the steps below it to report to.
func withProgress(ctx context.Context, p *bouncerProgress) context.Context {
	return context.WithValue(ctx, progressKey{}, p)
}

// progressFrom is the replacement ctx belongs to, or nil.
func progressFrom(ctx context.Context) *bouncerProgress {
	p, _ := ctx.Value(progressKey{}).(*bouncerProgress)
	return p
}
