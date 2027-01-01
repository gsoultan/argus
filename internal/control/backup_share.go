package control

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/gsoultan/argus/internal/smbshare"
	"github.com/gsoultan/argus/internal/storage"
	"github.com/gsoultan/argus/internal/tunnel"
)

/*
A share a database server writes its backups to, and reads them from, itself
(tunnel/backup_direct.go has the conversation).

The server opens the connection and passes on what the share asks; the
account's password answers it here (smbshare/signin.go). The password never
reaches the server, and neither does anything that would sign in a second
time. What does is the use of the account for as long as the connection
lasts: a server somebody took over could then read, change or delete what
the account can on that share. So a destination has to say that servers may
(BackupTarget.Direct, off unless an admin turns it on), only a job that is
writing to or reading from the share gets a sign-in, and each such job is in
the audit log.
*/

// directShare is a share servers write to themselves.
type directShare struct{ *storage.SMB }

// maxShareSignIns bounds one job's: each dropped connection takes one.
const maxShareSignIns = 200

// shareSizeWait is how long the control plane looks at a file a server says
// it wrote.
const shareSizeWait = 20 * time.Second

// shareSignIns answers a share's challenges for one job.
type shareSignIns struct {
	s *smbshare.Share
	// first is called at the first sign-in.
	first func()
	n     int
	asked int
	cur   smbshare.SignIn
}

// shareSignIns is files' when it is a share servers use themselves, or nil:
// host is the server, and by whom its job is for.
func (a *API) shareSignIns(ctx context.Context, files backupFiles, host, by, backup string) *shareSignIns {
	d, ok := files.(directShare)
	if !ok {
		return nil
	}
	return &shareSignIns{s: d.Share, first: func() {
		a.auditDB(ctx, "db.backup_share_signin", "notice", by, host,
			fmt.Sprintf("Signed %s in to %s as %s for backup %s. The password stayed on the control plane.",
				host, d.Name(), d.Account(), backup))
	}}
}

// file is key's place, as the agent is told it.
func (h *shareSignIns) file(key string) (*tunnel.ShareFile, error) {
	p, err := h.s.Path(key)
	if err != nil {
		return nil, err
	}
	f := &tunnel.ShareFile{Path: p}
	f.Host, f.Port, f.Share = h.s.Place()
	return f, f.Valid()
}

// answer answers one signin message: without a token it starts a sign-in,
// with one it answers the share's challenge, once.
func (h *shareSignIns) answer(m tunnel.BackupUpload) tunnel.BackupUpload {
	no := func(why string) tunnel.BackupUpload {
		h.cur = nil
		return tunnel.BackupUpload{Op: m.Op, N: m.N, Error: why}
	}
	if len(m.Token) == 0 {
		if h.asked++; h.asked > maxShareSignIns {
			return no("the connection to the share dropped too often")
		}
		if h.asked == 1 && h.first != nil {
			h.first()
		}
		h.cur, h.n = h.s.Signer(), m.N
		tok, err := h.cur.Hello()
		if err != nil {
			return no("the sign-in could not be started")
		}
		return tunnel.BackupUpload{Op: m.Op, OK: true, N: m.N, Token: tok}
	}
	if h.cur == nil || m.N != h.n {
		return no("no sign-in was started")
	}
	ans, err := h.cur.Answer(m.Token)
	h.cur = nil
	if err != nil {
		return no(err.Error())
	}
	return tunnel.BackupUpload{Op: m.Op, OK: true, N: m.N, Token: ans.Token, SessionKey: ans.Key, MIC: ans.MIC}
}

// beginShare tells the agent where on the share the file goes.
func (d *directUpload) beginShare(m tunnel.BackupUpload) error {
	if !m.Shares {
		return d.refuse(m, errors.New("its agent is too old to write to a share itself; update it"))
	}
	f, err := d.share.file(d.key)
	if err != nil {
		return d.refuse(m, err)
	}
	// The agent gives the file its name, so from here all of it can be
	// there.
	d.uploadID, d.completing = "share", true
	d.remember(unfinished{Key: d.key, Whole: true}.String())
	d.begun = tunnel.BackupUpload{Op: tunnel.UploadBegin, OK: true, Bytes: m.Bytes, SHA256: m.SHA256, Share: f}
	return d.reply(d.begun)
}

// completeShare takes the agent's word that the file is there, and looks.
func (d *directUpload) completeShare(m tunnel.BackupUpload) error {
	if d.uploadID == "" {
		return d.reply(tunnel.BackupUpload{Op: m.Op, Error: "no upload was begun"})
	}
	ctx, cancel := context.WithTimeout(d.ctx, shareSizeWait)
	defer cancel()
	size, err := d.share.s.Size(ctx, d.key)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return d.refuse(m, errors.New("the share does not have the file"))
	case err != nil:
		// The agent wrote it, and a check later reads it. That the control
		// plane cannot reach the share now says nothing about the file.
		d.a.log.Warn("backup: could not look at a file a server wrote to its share", "backup", d.row.ID, "error", err)
	case size != d.begun.Bytes:
		return d.refuse(m, fmt.Errorf("the share holds %d bytes, the file is %d", size, d.begun.Bytes))
	}
	d.stored = true
	return d.reply(tunnel.BackupUpload{Op: m.Op, OK: true, Key: d.key})
}
