package agent

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"
)

/*
The agent keeps a little of its server's disk back, for the day the disk
fills.

A full disk stopped everything the agent does that writes a file: the record
of the control plane's last signed orders (so every order was refused,
including the log cleanup that would have freed the disk), the cleanup's own
plan, and every login's recording, which a login cannot go on without. A
server at 100% was then out of reach from the console and over SSH alike,
with the cleanup that would have fixed it waiting for ever.

So the agent holds ReserveFile, ReserveBytes long, in its state folder. When
the disk the folder is on has less than reserveLow free, the agent deletes
it: logins, orders and a cleanup then have room to start, and the cleanup
frees the rest. Once the disk has reserveHigh free again, the file comes
back. Only the agent's own file is ever deleted here.
*/

// ReserveFile is the space the agent keeps back, in its state folder.
const ReserveFile = "reserve.bin"

const (
	// ReserveBytes is what the agent keeps back: enough for a few logins'
	// recordings, the agent's own state and a cleanup's plan.
	ReserveBytes = 64 << 20
	// reserveLow is free space under which the reserve is given back.
	reserveLow = 32 << 20
	// reserveHigh is free space over which it is taken again: well above
	// the reserve, so a disk near full does not swing it back and forth.
	reserveHigh  = 1 << 30
	reserveEvery = 5 * time.Second
)

// Reserve keeps ReserveBytes of the state folder's disk back, and gives it
// up when that disk fills.
type Reserve struct {
	StateDir string
	Log      *slog.Logger

	// free reports the bytes free to the agent on the disk dir is on.
	// statFree, or a test's.
	free func(dir string) (int64, error)
	// fill makes path size bytes long, on disk. preallocate, or a test's.
	fill func(path string, size int64) error

	released atomic.Bool
}

// NewReserve keeps space back on the disk stateDir is on.
func NewReserve(stateDir string, log *slog.Logger) *Reserve {
	if log == nil {
		log = slog.Default()
	}
	return &Reserve{StateDir: stateDir, Log: log, free: statFree, fill: preallocate}
}

// Released reports whether the reserve has been given up: the disk is full.
func (r *Reserve) Released() bool { return r.released.Load() }

// Watch looks at free space every few seconds until ctx ends.
func (r *Reserve) Watch(ctx context.Context) {
	t := time.NewTicker(reserveEvery)
	defer t.Stop()
	for {
		r.Check()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Check gives the reserve up or takes it again, as free space says.
func (r *Reserve) Check() {
	free, err := r.free(r.StateDir)
	if err != nil {
		return
	}
	path := filepath.Join(r.StateDir, ReserveFile)
	fi, statErr := os.Stat(path)
	held := statErr == nil && fi.Size() >= ReserveBytes
	switch {
	case free < reserveLow && statErr == nil:
		if err := os.Remove(path); err != nil {
			r.Log.Error("disk full: cannot give back the space the agent keeps", "error", err)
			return
		}
		r.released.Store(true)
		r.Log.Warn("disk full: the agent gave back the space it keeps, so logins, orders and log cleanups "+
			"can still run; free some space", "bytes", fi.Size(), "free", free)
	case free < reserveLow:
		r.released.Store(true)
	case !held && free >= reserveHigh+ReserveBytes:
		if err := r.fill(path, ReserveBytes); err != nil {
			_ = os.Remove(path)
			r.Log.Warn("cannot keep space back for a full disk", "error", err)
			return
		}
		if r.released.Swap(false) {
			r.Log.Info("the disk has room again; the agent keeps its space back again")
		}
	case held:
		r.released.Store(false)
	}
}
