package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/control/cloud"
)

/*
Resizing a running instance in one change: stop, resize, start, with the
old size put back and started if the new one will not take or will not
start. Against the fake provider, whose power calls finish at once.
*/

// approveResize asks for a resize of the running instance on Production,
// where it waits, and has the approver approve it.
func (e changeEnv) approveResize(t *testing.T, size string) CloudChange {
	t.Helper()
	c := e.ask(t, "admin-token", e.body("resize", `,"spec":{"size":"`+size+`","restart":true}`), http.StatusAccepted)
	if c.State != "awaiting_approval" {
		t.Fatalf("a production resize must wait: %+v", c)
	}
	w := do(t, e.h, http.MethodPost, "/api/v1/cloud/changes/"+c.ID+"/approve", "approver-token", "")
	if w.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	var done CloudChange
	_ = json.Unmarshal(w.Body.Bytes(), &done)
	return done
}

func (e changeEnv) fakeInstance() cloud.Resource {
	for _, r := range e.fake.Resources["ap-southeast-3"] {
		if r.ID == e.instance() {
			return r
		}
	}
	return cloud.Resource{}
}

// calls are the fake's power and resize calls for the instance, in order.
func (e changeEnv) calls() []string {
	var out []string
	for _, c := range e.fake.CallLog() {
		if strings.HasPrefix(c, "stop ") || strings.HasPrefix(c, "start ") || strings.HasPrefix(c, "resize ") {
			out = append(out, c)
		}
	}
	return out
}

// Following a size suggestion on a running server used to dead-end: the
// dialog said to stop it first and kept its button off. Asking for the
// restart in so many words makes it one change, worded with the downtime,
// that stops, resizes and starts it as the person who asked.
func TestCloudResizeRunningStopsResizesAndStarts(t *testing.T) {
	e := changeAPI(t)
	c := e.approveResize(t, "m6i.2xlarge")
	if c.State != "applied" {
		t.Fatalf("resize did not apply: %+v", c)
	}
	if !strings.Contains(c.Summary, "Stop pay-api-01, change it from m6i.xlarge to m6i.2xlarge and start it again") ||
		!strings.Contains(c.Summary, "down for a few minutes") {
		t.Fatalf("the summary must say it stops and starts it: %q", c.Summary)
	}
	if r := e.fakeInstance(); r.Size != "m6i.2xlarge" || r.State != "running" {
		t.Fatalf("instance after: %s %s", r.Size, r.State)
	}
	want := []string{"stop " + e.instance() + " " + e.admin, "resize " + e.instance() + " m6i.2xlarge " + e.admin, "start " + e.instance() + " " + e.admin}
	if got := e.calls(); !slices.Equal(got, want) {
		t.Fatalf("steps: %v, want %v", got, want)
	}
	if !strings.Contains(string(c.Result), "started it again") {
		t.Fatalf("the result must say what was done: %s", c.Result)
	}
}

// A size the instance cannot take must not leave production down: Argus
// starts it again on its old size and says so.
func TestCloudResizeRefusedStartsTheOldSizeAgain(t *testing.T) {
	e := changeAPI(t)
	e.fake.ResizeErr = map[string]error{"m6i.2xlarge": errors.New("InvalidParameterCombination: not supported")}
	c := e.approveResize(t, "m6i.2xlarge")
	if c.State != "failed" || !strings.Contains(c.Error, "AWS refused m6i.2xlarge") ||
		!strings.Contains(c.Error, "started pay-api-01 again as m6i.xlarge") {
		t.Fatalf("a refused size must fail saying it is back: %+v", c)
	}
	if r := e.fakeInstance(); r.Size != "m6i.xlarge" || r.State != "running" {
		t.Fatalf("instance after: %s %s", r.Size, r.State)
	}
}

// The new size resizes but will not start (AWS has no capacity for it):
// the old size goes back and that is started.
func TestCloudResizeThatWillNotStartGoesBack(t *testing.T) {
	e := changeAPI(t)
	e.fake.StartErr = map[string]error{"m6i.2xlarge": errors.New("InsufficientInstanceCapacity")}
	c := e.approveResize(t, "m6i.2xlarge")
	if c.State != "failed" || !strings.Contains(c.Error, "could not start it: InsufficientInstanceCapacity") ||
		!strings.Contains(c.Error, "back as it was") {
		t.Fatalf("a size that will not start must fail saying it is back: %+v", c)
	}
	if r := e.fakeInstance(); r.Size != "m6i.xlarge" || r.State != "running" {
		t.Fatalf("instance after: %s %s", r.Size, r.State)
	}
	if got := e.calls(); len(got) != 5 || got[3] != "resize "+e.instance()+" m6i.xlarge "+e.admin {
		t.Fatalf("steps: %v", got)
	}
}

// A stop refused (stop protection) changes nothing at all.
func TestCloudResizeStopRefusedChangesNothing(t *testing.T) {
	e := changeAPI(t)
	e.fake.Configs = map[string]cloud.InstanceConfig{e.instance(): {StopProtect: true}}
	c := e.approveResize(t, "m6i.2xlarge")
	if c.State != "failed" || !strings.Contains(c.Error, "nothing was changed") {
		t.Fatalf("a refused stop must fail changing nothing: %+v", c)
	}
	if r := e.fakeInstance(); r.Size != "m6i.xlarge" || r.State != "running" {
		t.Fatalf("instance after: %s %s", r.Size, r.State)
	}
	if got := e.calls(); len(got) != 1 {
		t.Fatalf("only the stop may have been tried: %v", got)
	}
}

// Stopped by someone between the ask and the approval: it is resized and
// left stopped, as they left it.
func TestCloudResizeStoppedMeanwhileStaysStopped(t *testing.T) {
	e := changeAPI(t)
	c := e.ask(t, "admin-token", e.body("resize", `,"spec":{"size":"m6i.2xlarge","restart":true}`), http.StatusAccepted)
	e.fake.Resources["ap-southeast-3"][0].State = "stopped"
	w := do(t, e.h, http.MethodPost, "/api/v1/cloud/changes/"+c.ID+"/approve", "approver-token", "")
	var done CloudChange
	_ = json.Unmarshal(w.Body.Bytes(), &done)
	if done.State != "applied" || !strings.Contains(string(done.Result), "left it stopped") {
		t.Fatalf("resize of a stopped instance: %+v", done)
	}
	if r := e.fakeInstance(); r.Size != "m6i.2xlarge" || r.State != "stopped" {
		t.Fatalf("instance after: %s %s", r.Size, r.State)
	}
}

// Its state cannot be read: nothing is stopped on a guess.
func TestCloudResizeUnreadableStateChangesNothing(t *testing.T) {
	e := changeAPI(t)
	e.fake.StateErr = map[string]error{e.instance(): errors.New("RequestLimitExceeded")}
	c := e.approveResize(t, "m6i.2xlarge")
	if c.State != "failed" || !strings.Contains(c.Error, "changed nothing") || len(e.calls()) != 0 {
		t.Fatalf("an unreadable state must change nothing: %+v %v", c, e.calls())
	}
}

// Without the restart asked for, a running instance is still refused, with
// words that say what to ask for instead.
func TestCloudResizeRunningWithoutRestartIsRefused(t *testing.T) {
	e := changeAPI(t)
	w := do(t, e.h, http.MethodPost, "/api/v1/cloud/changes", "admin-token", e.body("resize", `,"spec":{"size":"m6i.2xlarge"}`))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "stopped, changed and started again") {
		t.Fatalf("resize without restart: %d %s", w.Code, w.Body)
	}
}

// scripted answers PowerState from a list, then repeats the last answer.
type scripted struct {
	states []string
	n      int
}

func (s *scripted) PowerState(context.Context, cloud.Account, cloud.Actor, string, string) (string, error) {
	st := s.states[min(s.n, len(s.states)-1)]
	s.n++
	return st, nil
}

// How a wait ends, as a real cloud moves through its states: a start that
// goes back to stopped (AWS out of room for the size) is a failure, not a
// wait to the deadline; one still starting at the deadline is told apart,
// so Argus does not change the size under a start that may yet finish.
func TestCloudResizeWaits(t *testing.T) {
	old := resizePoll
	resizePoll = time.Millisecond
	t.Cleanup(func() { resizePoll = old })
	cases := []struct {
		name   string
		states []string
		want   string
		bound  time.Duration
		expect string // "" for success
	}{
		{"stops", []string{"running", "stopping", "stopped"}, "stopped", time.Second, ""},
		{"starts", []string{"stopped", "pending", "running"}, "running", time.Second, ""},
		{"start given up", []string{"pending", "pending", "stopped"}, "running", time.Second, "stopped again"},
		{"still stopping", []string{"stopping"}, "stopped", 20 * time.Millisecond, "still stopping"},
		{"still starting", []string{"pending"}, "running", 20 * time.Millisecond, errStillStarting.Error()},
		{"never moved", []string{"stopped"}, "running", 20 * time.Millisecond, "still stopped"},
		{"gone", []string{"shutting-down"}, "stopped", time.Second, "shutting-down"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rs := resizeRun{ps: &scripted{states: c.states}}
			err := rs.wait(t.Context(), c.want, c.bound)
			if c.expect == "" && err != nil || c.expect != "" && (err == nil || !strings.Contains(err.Error(), c.expect)) {
				t.Fatalf("got %v, want %q", err, c.expect)
			}
		})
	}
}
