package agent

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// A dump whose stream to the control plane dropped. It can have run for
// hours, so it goes on by itself, and its file is kept a while: the control
// plane asks for it with a send job once the agent is connected again. One
// that failed meanwhile answers that with why.

// unsentFor is how long such a file is kept. The control plane looks for
// its agent for ten minutes.
var unsentFor = 30 * time.Minute

// unsentDump is a written dump and what its job said of it.
type unsentDump struct {
	id          string
	destination string
	res         tunnel.BackupResult
	// manifest is what the next backup of a chain builds on. A job that
	// fails removes its own.
	manifestPath string
	manifest     []byte
	// kept is that the control plane may have recorded it as on this
	// server.
	kept  bool
	timer *time.Timer
}

type unsentDumps struct {
	mu sync.Mutex
	m  map[string]*unsentDump
}

// outlives says whether the job goes on when its stream ends.
func (j *backupJob) outlives() bool { return j.b.Ack && j.b.Job == tunnel.BackupJobDump }

// unsentOf is the dump j just wrote.
func (j *backupJob) unsentOf(res tunnel.BackupResult) *unsentDump {
	d := &unsentDump{id: j.b.BackupID, destination: j.b.Destination, res: res}
	if j.b.DatabaseID != "" {
		d.manifestPath = j.manifestPath(j.b.BackupID)
		d.manifest, _ = os.ReadFile(d.manifestPath)
	}
	return d
}

func (d *unsentDump) remove() {
	if d.res.LocalPath == "" {
		return
	}
	_ = os.Remove(d.res.LocalPath)
	if d.manifest != nil {
		_ = os.Remove(d.manifestPath)
	}
}

func (u *unsentDumps) put(d *unsentDump) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.m == nil {
		u.m = map[string]*unsentDump{}
	}
	u.m[d.id] = d
	d.timer = time.AfterFunc(unsentFor, func() {
		if u.take(d.id) == d && !d.kept {
			d.remove()
		}
	})
}

// take hands a dump over to whoever sends it, or nil.
func (u *unsentDumps) take(id string) *unsentDump {
	u.mu.Lock()
	defer u.mu.Unlock()
	d := u.m[id]
	if d != nil {
		d.timer.Stop()
		delete(u.m, id)
	}
	return d
}

// judge passes on what the control plane says became of the dump.
func (j *backupJob) judge(what string) {
	select {
	case j.verdict <- what:
	default:
	}
}

// resend is a send job: the dump kept from before, on its way again.
func (j *backupJob) resend(ctx context.Context) tunnel.BackupResult {
	d := j.unsent.take(j.b.BackupID)
	if d == nil {
		return j.fail("uploading", errors.New("this server no longer has the backup, so it cannot be sent again"))
	}
	j.written = d
	if !d.res.OK {
		return d.res
	}
	if d.manifest != nil {
		_ = os.WriteFile(d.manifestPath, d.manifest, 0o600)
	}
	return j.ship(ctx, d.res)
}

// settle waits to hear what became of a dump that was shipped, and keeps or
// removes the file on this server accordingly. res is what the job said, and
// told that it was sent.
func (j *backupJob) settle(res tunnel.BackupResult, told bool) {
	d := j.written
	if d == nil {
		if res.OK || !j.outlives() {
			return
		}
		d = &unsentDump{id: j.b.BackupID, res: res}
	}
	if !j.b.Ack {
		// An older control plane says nothing. A failed backup's file is
		// nobody's: the next one writes its own.
		if !res.OK {
			d.remove()
		}
		return
	}
	verdict := ""
	t := time.NewTimer(unsentFor)
	defer t.Stop()
	select {
	case verdict = <-j.verdict:
	case <-t.C:
	case <-j.gone:
		// The verdict can have come just before the end.
		select {
		case verdict = <-j.verdict:
		default:
		}
	}
	switch verdict {
	case "kept":
		if d.destination == tunnel.BackupDestControl {
			_ = os.Remove(d.res.LocalPath)
		}
	case "dropped":
		d.remove()
	default:
		d.kept = d.kept || told && res.OK && d.destination != tunnel.BackupDestControl
		j.unsent.put(d)
	}
}
