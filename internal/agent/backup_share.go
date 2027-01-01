package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"time"

	"github.com/gsoultan/argus/internal/smbshare"
	"github.com/gsoultan/argus/internal/tunnel"
)

// A backup's copy written to, and read from, a share by this server itself.
// The control plane answers what the share asks of whoever signs in, so the
// account's password is never here (tunnel/backup_direct.go).

const (
	// shareReach is how long to look for a share that never answered: one
	// this server has no way to should not hold the backup up.
	shareReach = 15 * time.Second
	// signInAnswer is how long the control plane has to answer for the
	// account; the share is waiting.
	signInAnswer = 15 * time.Second
)

// sharePatience is how long a share may be away in the middle of a file.
var sharePatience = smbshare.Patience

// shareSignIn asks the control plane to sign in, once.
type shareSignIn struct {
	j   *backupJob
	ctx context.Context
	n   int
}

func (s *shareSignIn) ask(m tunnel.BackupUpload) (tunnel.BackupUpload, error) {
	ctx, cancel := context.WithTimeout(s.ctx, signInAnswer)
	defer cancel()
	m.Op, m.N = tunnel.ShareSignIn, s.n
	ans, err := s.j.askUpload(ctx, m)
	if err != nil {
		return ans, fmt.Errorf("the control plane did not sign this server in: %w", err)
	}
	return ans, nil
}

func (s *shareSignIn) Hello() ([]byte, error) {
	ans, err := s.ask(tunnel.BackupUpload{})
	return ans.Token, err
}

func (s *shareSignIn) Answer(challenge []byte) (smbshare.Answer, error) {
	ans, err := s.ask(tunnel.BackupUpload{Token: challenge})
	return smbshare.Answer{Token: ans.Token, Key: ans.SessionKey, MIC: ans.MIC}, err
}

// share is f's share, signed in to through the control plane.
func (j *backupJob) share(ctx context.Context, f *tunnel.ShareFile) (*smbshare.Share, error) {
	if err := f.Valid(); err != nil {
		return nil, err
	}
	var n atomic.Int64
	return smbshare.NewSignedIn(f.Host, f.Port, f.Share, func(cctx context.Context) smbshare.SignIn {
		// The transfer's own end ends a sign-in too, not only the dial's.
		if ctx.Err() != nil {
			cctx = ctx
		}
		return &shareSignIn{j: j, ctx: cctx, n: int(n.Add(1))}
	})
}

// sendToShare writes the backup to its place on the share.
func (j *backupJob) sendToShare(ctx context.Context, res tunnel.BackupResult, begun tunnel.BackupUpload) error {
	s, err := j.share(ctx, begun.Share)
	if err != nil {
		return err
	}
	host, path := begun.Share.Host, begun.Share.Path
	f, err := os.Open(res.LocalPath)
	if err != nil {
		return err
	}
	defer f.Close()
	j.progress("uploading", "straight to "+host+": checking that this server can reach it", 0)
	var sent int64
	u, err := s.Start(ctx, path, smbshare.Options{Patience: sharePatience, Reach: shareReach, Size: res.Bytes,
		OnWait: func(why error) {
			j.log.Warn("tunnel: waiting for a backup's share to come back", "backup", j.b.BackupID, "error", why)
			j.progress("uploading", "straight to "+host+": waiting for it to come back", sent)
		}})
	if err != nil {
		return fmt.Errorf("this server cannot write to %s: %w", host, err)
	}
	stored := false
	defer func() {
		if stored {
			return
		}
		if err := u.Abort(); err != nil {
			j.log.Warn("tunnel: an unfinished backup may still be on its share", "backup", j.b.BackupID, "error", err)
		}
	}()
	buf := make([]byte, 1<<20)
	for sent < res.Bytes {
		if ctx.Err() != nil {
			return errors.New("cancelled")
		}
		n, err := f.Read(buf)
		if n > 0 {
			if _, werr := u.Write(buf[:n]); werr != nil {
				return fmt.Errorf("writing to %s: %w", host, werr)
			}
			sent += int64(n)
			j.progress("uploading", fmt.Sprintf("straight to %s: %s of %s", host, humanBytes(sent), humanBytes(res.Bytes)), sent)
		}
		if err != nil {
			if sent == res.Bytes {
				break
			}
			return fmt.Errorf("reading the backup: %w", err)
		}
	}
	if err := u.Commit(); err != nil {
		return fmt.Errorf("writing to %s: %w", host, err)
	}
	if u.Reconnected() {
		if err := j.sameOnShare(ctx, s, path, res); err != nil {
			return err
		}
	}
	if _, err := j.askUpload(ctx, tunnel.BackupUpload{Op: tunnel.UploadDone}); err != nil {
		return err
	}
	stored = true
	return nil
}

// sameOnShare reads back a file written over more than one connection: a
// share that lost power may not have had on disk what it said it took.
func (j *backupJob) sameOnShare(ctx context.Context, s *smbshare.Share, path string, res tunnel.BackupResult) error {
	j.progress("uploading", "reading the copy back, because its connection dropped", -1)
	rc, err := s.Get(ctx, path)
	if err != nil {
		return fmt.Errorf("the copy could not be read back: %w", err)
	}
	defer rc.Close()
	h := sha256.New()
	if _, err := io.Copy(h, rc); err != nil {
		return fmt.Errorf("the copy could not be read back: %w", err)
	}
	if hex.EncodeToString(h.Sum(nil)) != res.SHA256 {
		return errors.New("the share went away while the backup was written, and its copy is not what was sent")
	}
	return nil
}

// fetchFromShare is fetch for a file on a share.
func (j *backupJob) fetchFromShare(ctx context.Context, m tunnel.BackupUpload, data chan<- []byte) (int64, error) {
	s, err := j.share(ctx, m.Share)
	if err != nil {
		return 0, err
	}
	rc, err := s.Get(ctx, m.Share.Path)
	if err != nil {
		return 0, fmt.Errorf("this server cannot read from %s: %w", m.Share.Host, err)
	}
	defer rc.Close()
	var got int64
	for got < m.Bytes {
		p := make([]byte, min(1<<20, m.Bytes-got))
		n, err := rc.Read(p)
		if n > 0 {
			select {
			case data <- p[:n]:
			case <-ctx.Done():
				return got, ctx.Err()
			}
			got += int64(n)
		}
		if err != nil && got < m.Bytes {
			return got, fmt.Errorf("the file on %s ended early: %w", m.Share.Host, err)
		}
	}
	return got, nil
}
