package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"
	"sync"

	"github.com/gsoultan/argus/internal/tunnel"
)

// A backup's encrypted file, wherever it is kept. One kept only on its own
// server is read from the agent there as it is asked for, through the
// tunnel: nothing of it is written to the control plane's disk.

// openBackupFile reads b's file, from off its server when a copy is there.
func (a *API) openBackupFile(ctx context.Context, db Database, b DatabaseBackup, by, why string) (io.ReadCloser, error) {
	if b.storageKey == "" {
		return a.readFromServer(ctx, db, b, by, why)
	}
	files, done, err := a.backupFilesFor(ctx, b.TargetID)
	if err != nil {
		return nil, err
	}
	rc, err := files.Get(ctx, b.storageKey)
	if err != nil {
		done()
		return nil, err
	}
	return &closeBoth{rc, done}, nil
}

// closeBoth closes a file and then the storage it came from.
type closeBoth struct {
	io.ReadCloser
	done func()
}

func (c *closeBoth) Close() error {
	err := c.ReadCloser.Close()
	c.done()
	return err
}

// readFromServer has the agent on db's server send b's file. The reader
// ends with io.EOF only when the whole file came and hashes to what was
// recorded when the backup was taken.
func (a *API) readFromServer(ctx context.Context, db Database, b DatabaseBackup, by, why string) (io.ReadCloser, error) {
	if b.localPath == "" {
		return nil, errors.New("this backup's file is no longer kept anywhere")
	}
	grant, _, err := a.backupGrant(ctx, by, db, tunnel.GrantBackup{Job: tunnel.BackupJobRead, BackupID: b.ID, Reason: why})
	if err != nil {
		return nil, errors.New("could not sign the job's grant")
	}
	st, _, err := a.openBackupStream(ctx, db, grant)
	if err != nil {
		if strings.Contains(err.Error(), "unknown backup job") {
			return nil, fmt.Errorf("the agent on %s is too old to send a backup kept on its server; update the agent, then try again", db.Hostname)
		}
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	var wmu sync.Mutex
	stop := cancelOnDone(ctx, st, &wmu)
	pr, pw := io.Pipe()
	sum := &sumWriter{w: pw, h: sha256.New()}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		res, err := backupFrames(st, nil, func(p []byte) error {
			_, err := sum.Write(p)
			return err
		})
		switch {
		case err != nil:
		case !res.OK:
			err = fmt.Errorf("the agent on %s could not send the backup: %s", db.Hostname, res.Error)
		case hex.EncodeToString(sum.h.Sum(nil)) != b.SHA256:
			err = errors.New("the backup's hash is not what was recorded when it was taken; the file on " + db.Hostname + " was altered or is damaged")
		}
		_ = pw.CloseWithError(err)
	}()
	return &agentFile{PipeReader: pr, close: func() {
		_ = pr.Close()
		cancel()
		_ = st.Close()
		<-ended
		stop()
	}}, nil
}

// sumWriter hashes what it passes on.
type sumWriter struct {
	w io.Writer
	h hash.Hash
}

func (s *sumWriter) Write(p []byte) (int, error) {
	_, _ = s.h.Write(p)
	return s.w.Write(p)
}

// agentFile is a file being sent by an agent; closing it ends the job.
type agentFile struct {
	*io.PipeReader
	once  sync.Once
	close func()
}

func (f *agentFile) Close() error {
	f.once.Do(f.close)
	return nil
}
