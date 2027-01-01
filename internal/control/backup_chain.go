package control

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// readGrant fills g with what a restore or test of b reads: the one
// archive and its key and hash, or, for a whole-server backup, every
// backup of its chain from the full to b, each with its own. It returns
// where the archive is (local or stream) for the grant's restore or test,
// and the backups the control plane streams down after the agent accepts,
// in order.
func (a *API) readGrant(ctx context.Context, b DatabaseBackup, g *tunnel.GrantBackup) (string, []DatabaseBackup, error) {
	return a.readGrantFor(ctx, b, g, false)
}

// readGrantFor is readGrant for a job that may run on another server than
// the backup's (remote): there the server's own copy is not on that disk,
// so the backup always streams from where it is kept off the server.
func (a *API) readGrantFor(ctx context.Context, b DatabaseBackup, g *tunnel.GrantBackup, remote bool) (string, []DatabaseBackup, error) {
	if remote && (tunnel.Chained(b.Format) || b.storageKey == "" && b.localPath == "") {
		return "", nil, errors.New("this backup is not kept anywhere another server can read it from")
	}
	if !tunnel.Chained(b.Format) {
		key, err := unwrapDataKey(ctx, a, b)
		if err != nil {
			return "", nil, err
		}
		g.DataKey, g.SHA256 = base64.StdEncoding.EncodeToString(key), b.SHA256
		clear(key)
		if b.localPath == "" || remote {
			return "stream", []DatabaseBackup{b}, nil
		}
		return "local", nil, nil
	}
	chain, err := a.store.BackupChain(ctx, b)
	if err != nil {
		return "", nil, err
	}
	var stream []DatabaseBackup
	for i, p := range chain {
		if p.State != "done" || (p.localPath == "" && p.storageKey == "") {
			return "", nil, fmt.Errorf("the %s backup of %s, which this one needs (%d of %d), is no longer available",
				p.Kind, p.StartedAt.UTC().Format(time.RFC3339), i+1, len(chain))
		}
		key, err := unwrapDataKey(ctx, a, p)
		if err != nil {
			return "", nil, err
		}
		part := tunnel.GrantPart{BackupID: p.ID, DataKey: base64.StdEncoding.EncodeToString(key), SHA256: p.SHA256, Source: "local"}
		clear(key)
		if p.localPath == "" {
			part.Source = "stream"
			stream = append(stream, p)
		}
		g.Parts = append(g.Parts, part)
	}
	return "local", stream, nil
}

// streamParts sends each backup down in turn, each ending in its own end
// frame, as the agent reads a chain's parts.
func (a *API) streamParts(ctx context.Context, st tunnel.Stream, wmu *sync.Mutex, parts []DatabaseBackup, onSent func(int64)) error {
	var before int64
	for _, p := range parts {
		if p.storageKey == "" && p.localPath == "" {
			return errors.New("a backup of the chain is neither on the server nor in the control plane's storage")
		}
		if err := a.streamDown(ctx, st, wmu, p, func(n int64) { onSent(before + n) }); err != nil {
			return err
		}
		before += p.Bytes
	}
	return nil
}
