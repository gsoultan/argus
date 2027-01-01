package control

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/gsoultan/argus/internal/storage"
	"github.com/gsoultan/argus/internal/tunnel"
)

/*
A backup sent straight from the database's server to an S3 destination
(tunnel/backup_direct.go has the conversation).

Why: the copy used to come up the tunnel to the control plane, wait in its
temp folder to be hashed, and go out again to the bucket. For a server in
the same cloud as its bucket that is the file leaving the cloud and coming
back, paid for twice, and a control plane disk the size of the largest
backup. Now the server uploads it itself when it can reach the bucket.

What does not change: the control plane holds the bucket's key; the agent
gets one signed link per part, bound to that part's number and MD5, valid
for linkTTL. The file is the same .argusdump, encrypted on the server before
it touched a disk. The control plane checks the object's size once the parts
are put together, and the hash and size the agent reports are the ones it
reported for the file it wrote and read back; a verify later hashes the copy
in the bucket itself (RunBackupVerify), as it does for any destination copy.

A share takes one the same way when its destination lets servers write to
it themselves (BackupTarget.Direct): the server opens the connection, and
this side answers the share's challenge with the account's password, which
stays here (backup_share.go).

When the server cannot reach the bucket, or the bucket refuses a part, the
agent says why and streams the file up as before: the backup still lands,
and its note says it went through the control plane and why.
*/

// directLinkTTL is how long a part's signed link is good for. The agent
// asks for each link just before it sends the part, so this only has to
// outlive one part's upload and its retries.
const directLinkTTL = time.Hour

// directCompleteWait bounds putting the parts together: under the ten
// minutes after which a backup nothing reports on counts as lost.
const directCompleteWait = 8 * time.Minute

// Sent-from values on database_backups.sent_from: how the copy off the
// server reached where it is kept.
const (
	sentFromServer  = "server"
	sentFromControl = "control"
)

// directUpload is the control plane's half of one direct upload. Every
// agent that can send one is asked to, whatever the destination: what it
// says it will send names the file and sizes the copy that is passed on
// from here (backup_stream.go) when it does not go direct.
type directUpload struct {
	a   *API
	ctx context.Context
	// up is the destination's when it is a bucket, share when it is a share
	// servers write to themselves. Neither is one that takes no direct
	// upload.
	up    storage.Direct
	share *shareSignIns
	// copied is the copy that comes through here, when one does.
	copied *streamedCopy
	files  backupFiles
	db     Database
	row    DatabaseBackup
	st     tunnel.Stream
	wmu    *sync.Mutex

	begun tunnel.BackupUpload
	// size is the file's, once the agent has said it.
	size     int64
	key      string
	uploadID string
	// stored is set once the bucket holds the whole file under key; kept
	// once the backup's row names it. What is stored and not kept goes.
	stored, kept bool
	// completing is set once the bucket was asked to put the file together.
	completing bool
	// why is the last reason the file did not go direct, for the note.
	why string
}

// canSendDirect says whether files can take an upload from the server.
func canSendDirect(files backupFiles) (storage.Direct, bool) {
	if !storage.CanDirect(files) {
		return nil, false
	}
	up, ok := files.(storage.Direct)
	return up, ok
}

func (d *directUpload) reply(m tunnel.BackupUpload) error {
	d.wmu.Lock()
	defer d.wmu.Unlock()
	_ = d.st.SetDeadline(time.Now().Add(30 * time.Second))
	defer d.st.SetDeadline(time.Time{})
	if err := tunnel.WriteFrame(d.st, tunnel.FrameBackupUpload, tunnel.EncodeBackupMessage(m)); err != nil {
		return agentLost{err}
	}
	return nil
}

// refuse answers m with why, and drops whatever upload was begun.
func (d *directUpload) refuse(m tunnel.BackupUpload, why error) error {
	d.why = why.Error()
	d.abandon()
	return d.reply(tunnel.BackupUpload{Op: m.Op, N: m.N, Error: why.Error()})
}

// abandon drops what the bucket holds of an upload the backup does not
// keep: the parts of one not completed, or the whole file of one whose job
// then failed. A completion that errored may still have happened there.
func (d *directUpload) abandon() {
	if d.uploadID == "" || d.kept {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(d.ctx), 30*time.Second)
	defer cancel()
	var err error
	if d.completing {
		err = d.files.Delete(ctx, d.key)
	}
	if !d.stored {
		err = errors.Join(err, d.files.DiscardUpload(ctx, d.key, d.uploadID))
	}
	if err != nil {
		d.a.log.Warn("backup: an unfinished upload is still in its bucket; it will be removed later", "backup", d.row.ID, "key", d.key, "error", err)
	} else {
		d.remember("")
	}
	d.uploadID, d.begun, d.stored, d.completing = "", tunnel.BackupUpload{}, false, false
}

// remember writes down what the bucket holds and the backup does not keep
// yet, for the sweep to remove if this program ends first.
func (d *directUpload) remember(what string) {
	if err := d.a.store.SetBackupUnfinished(context.WithoutCancel(d.ctx), d.row.ID, what); err != nil {
		d.a.log.Warn("backup: could not record an unfinished upload", "backup", d.row.ID, "error", err)
	}
}

// handle answers one 'u' frame. An error ends the job; a refusal is an
// answer, after which the agent streams the file up instead.
func (d *directUpload) handle(p []byte) error {
	var m tunnel.BackupUpload
	if err := json.Unmarshal(p, &m); err != nil {
		return errors.New("the agent sent an upload message that could not be read")
	}
	switch m.Op {
	case tunnel.UploadBegin:
		return d.beginUpload(m)
	case tunnel.UploadPart:
		return d.partLink(m)
	case tunnel.UploadDone:
		if d.share != nil {
			return d.completeShare(m)
		}
		return d.complete(m)
	case tunnel.ShareSignIn:
		if d.share == nil || d.uploadID == "" || d.stored {
			return d.reply(tunnel.BackupUpload{Op: m.Op, N: m.N, Error: "nothing is being written to a share"})
		}
		return d.reply(d.share.answer(m))
	case tunnel.UploadAbort:
		if d.copied != nil && d.copied.up != nil {
			return nil // it goes on through here
		}
		d.why = cmp.Or(m.Error, "the server gave up on it")
		d.abandon()
		return nil
	}
	return fmt.Errorf("the agent sent an upload message %q", m.Op)
}

func (d *directUpload) beginUpload(m tunnel.BackupUpload) error {
	if d.stored && m.Bytes == d.begun.Bytes && m.SHA256 == d.begun.SHA256 {
		// It was all there when the agent's connection dropped.
		return d.reply(tunnel.BackupUpload{Op: m.Op, OK: true, Key: d.key})
	}
	if d.uploadID != "" {
		return d.refuse(m, errors.New("an upload was already begun"))
	}
	if m.Bytes <= 0 || len(m.SHA256) != 64 {
		return d.refuse(m, errors.New("an upload needs the file's size and hash"))
	}
	if c := d.copied; c != nil && c.up != nil {
		c.ended = false
		return d.reply(tunnel.BackupUpload{Op: m.Op, Offset: c.n, Error: "the rest goes through the control plane, as the start did"})
	}
	// The file's name can say its kind, which the agent knows now.
	d.row.Kind, d.size = cmp.Or(m.Kind, d.row.Kind), m.Bytes
	if d.key == "" {
		d.key = d.a.backupFileKey(d.ctx, d.files, d.db, d.row)
	}
	if d.share != nil {
		return d.beginShare(m)
	}
	if d.up == nil {
		return d.reply(tunnel.BackupUpload{Op: m.Op, Error: "the destination is not a bucket; the control plane passes the file on"})
	}
	if m.Bytes > int64(tunnel.UploadMaxParts)*tunnel.UploadPartLimit {
		return d.refuse(m, errors.New("the file is larger than a bucket takes in one upload"))
	}
	id, err := d.up.BeginUpload(d.ctx, d.key)
	if err != nil {
		return d.refuse(m, fmt.Errorf("the bucket would not start an upload: %w", err))
	}
	d.uploadID = id
	d.remember(unfinished{Key: d.key, Ref: id}.String())
	// A link for the endpoint only: the agent dials it before anything
	// else, which is how it finds out whether it can reach the bucket.
	u, _, err := d.up.PartLink(d.ctx, d.key, id, 1, "AAAAAAAAAAAAAAAAAAAAAA==", time.Minute)
	if err != nil {
		return d.refuse(m, fmt.Errorf("could not sign a link: %w", err))
	}
	ep, err := tunnel.UploadEndpoint(u.String())
	if err != nil {
		return d.refuse(m, err)
	}
	d.begun = tunnel.BackupUpload{Op: tunnel.UploadBegin, OK: true, Bytes: m.Bytes, SHA256: m.SHA256,
		Endpoint: ep, PartSize: tunnel.UploadPartSize(m.Bytes)}
	return d.reply(d.begun)
}

func (d *directUpload) partLink(m tunnel.BackupUpload) error {
	if d.uploadID == "" {
		return d.reply(tunnel.BackupUpload{Op: tunnel.UploadPart, N: m.N, Error: "no upload was begun"})
	}
	if err := tunnel.ValidPartRequest(d.begun, m); err != nil {
		return d.refuse(m, err)
	}
	u, h, err := d.up.PartLink(d.ctx, d.key, d.uploadID, m.N, m.MD5, directLinkTTL)
	if err != nil {
		return d.refuse(m, fmt.Errorf("could not sign part %d's link: %w", m.N, err))
	}
	hdr := make(map[string]string, len(h))
	for k := range h {
		hdr[k] = h.Get(k)
	}
	return d.reply(tunnel.BackupUpload{Op: tunnel.UploadPart, OK: true, N: m.N, URL: u.String(), Header: hdr})
}

func (d *directUpload) complete(m tunnel.BackupUpload) error {
	if d.uploadID == "" {
		return d.reply(tunnel.BackupUpload{Op: tunnel.UploadDone, Error: "no upload was begun"})
	}
	want := int((d.begun.Bytes + d.begun.PartSize - 1) / d.begun.PartSize)
	if len(m.Parts) != want {
		return d.refuse(m, fmt.Errorf("the upload has %d parts, the file needs %d", len(m.Parts), want))
	}
	parts := make([]storage.UploadedPart, len(m.Parts))
	for i, p := range m.Parts {
		if p.N != i+1 || p.ETag == "" {
			return d.refuse(m, fmt.Errorf("part %d is missing", i+1))
		}
		parts[i] = storage.UploadedPart{N: p.N, ETag: p.ETag}
	}
	d.completing = true
	d.remember(unfinished{Key: d.key, Ref: d.uploadID, Whole: true}.String())
	cctx, cancel := context.WithTimeout(d.ctx, directCompleteWait)
	defer cancel()
	size, err := d.up.CompleteUpload(cctx, d.key, d.uploadID, parts)
	if err != nil {
		return d.refuse(m, err)
	}
	d.stored = true
	if size != d.begun.Bytes {
		return d.refuse(m, fmt.Errorf("the bucket holds %d bytes, the file is %d", size, d.begun.Bytes))
	}
	return d.reply(tunnel.BackupUpload{Op: tunnel.UploadDone, OK: true, Key: d.key})
}

// matches says whether the agent's result is the file that was uploaded.
func (d *directUpload) matches(res tunnel.BackupResult) bool {
	return d.stored && res.Bytes == d.begun.Bytes && res.SHA256 == d.begun.SHA256
}

// directStream is a job's stream to an agent that can fetch a backup
// straight from its bucket (tunnel.Answer.Direct).
type directStream struct {
	tunnel.Stream
	// shares is the same for a share it signs in to through us.
	shares bool
	host   string
}

// directFetchTTL is how long a download's link is good for: a connection
// that drops hours into a large file is resumed with the same link.
const directFetchTTL = 12 * time.Hour

// offerDirect offers the agent on st a link to b's file, or its place on a
// share, when it can take one and the file is where servers may fetch it. all is that it has the whole file; else
// it has the first sent bytes, and the rest is the caller's to send. An
// error is the job's end.
func (a *API) offerDirect(ctx context.Context, st tunnel.Stream, wmu *sync.Mutex, files backupFiles, b DatabaseBackup,
	onSent func(int64)) (sent int64, all bool, err error) {
	ds, can := st.(directStream)
	if !can {
		return 0, false, nil
	}
	get := tunnel.BackupUpload{Op: tunnel.DownloadGet, Bytes: b.Bytes}
	d, ok := canSendDirect(files)
	sh := a.shareSignIns(ctx, files, ds.host, "system", b.ID)
	switch {
	case ok:
		u, err := d.FileLink(ctx, b.storageKey, directFetchTTL)
		if err != nil {
			a.log.Warn("backup: could not sign a link to the file", "backup", b.ID, "error", err)
			return 0, false, nil
		}
		get.URL = u.String()
	case sh != nil && ds.shares:
		if get.Share, err = sh.file(b.storageKey); err != nil {
			return 0, false, nil
		}
	default:
		return 0, false, nil
	}
	wmu.Lock()
	err = tunnel.WriteFrame(st, tunnel.FrameBackupUpload, tunnel.EncodeBackupMessage(get))
	wmu.Unlock()
	if err != nil {
		return 0, false, fmt.Errorf("the agent stopped taking the backup: %w", err)
	}
	fr := tunnel.NewFrameReader(st)
	for {
		typ, p, err := fr.Next()
		if err != nil {
			if ctx.Err() != nil {
				return 0, false, errors.New("cancelled")
			}
			return 0, false, fmt.Errorf("the agent went away before it had the backup: %w", err)
		}
		switch typ {
		case tunnel.FrameBackupProgress:
			var pr tunnel.BackupProgress
			if json.Unmarshal(p, &pr) == nil {
				onSent(pr.Bytes)
			}
		case tunnel.FrameBackupUpload:
			var m tunnel.BackupUpload
			bad := json.Unmarshal(p, &m) != nil
			if !bad && m.Op == tunnel.ShareSignIn && get.Share != nil {
				wmu.Lock()
				err := tunnel.WriteFrame(st, tunnel.FrameBackupUpload, tunnel.EncodeBackupMessage(sh.answer(m)))
				wmu.Unlock()
				if err != nil {
					return 0, false, fmt.Errorf("the agent stopped taking the backup: %w", err)
				}
				continue
			}
			if bad || m.Op != tunnel.DownloadGet || m.Bytes < 0 || m.Bytes > b.Bytes {
				return 0, false, errors.New("the agent's answer about the backup could not be read")
			}
			if !m.OK {
				a.log.Info("backup: the agent could not fetch the file from where it is kept; sending it from here", "backup", b.ID,
					"sent", m.Bytes, "error", m.Error)
			}
			return m.Bytes, m.OK, nil
		case tunnel.FrameBackupResult:
			// The job ended without the file: no room for it, or a cancel.
			var res tunnel.BackupResult
			_ = json.Unmarshal(p, &res)
			return 0, false, errors.New(cmp.Or(res.Error, "the agent ended the job before it had the backup"))
		}
	}
}

// skipTo moves r on to byte n, without fetching what comes before it where
// the store can.
func skipTo(r io.Reader, n int64) error {
	if s, ok := r.(io.Seeker); ok {
		_, err := s.Seek(n, io.SeekStart)
		return err
	}
	_, err := io.CopyN(io.Discard, r, n)
	return err
}

// errNotDirect is a file the agent could not hash where it is kept.
var errNotDirect = errors.New("the server cannot fetch it from where it is kept")

// hashDirect has the agent on db's server hash b's copy in its bucket, so a
// copy that never has to leave its cloud is not brought here to be checked.
// Any error means nothing was learnt about the copy: hash it here.
func (a *API) hashDirect(ctx context.Context, db Database, b DatabaseBackup, by string, onRead func(int64)) (int64, string, error) {
	files, done, err := a.backupFilesFor(ctx, b.TargetID)
	if err != nil {
		return 0, "", err
	}
	defer done()
	if _, ok := canSendDirect(files); !ok && a.shareSignIns(ctx, files, db.Hostname, "system", b.ID) == nil {
		return 0, "", errNotDirect
	}
	grant, _, err := a.backupGrant(ctx, by, db, tunnel.GrantBackup{Job: tunnel.BackupJobHash, BackupID: b.ID, Reason: "verify a backup"})
	if err != nil {
		return 0, "", err
	}
	st, _, err := a.openBackupStream(ctx, db, grant)
	if err != nil {
		return 0, "", err
	}
	defer st.Close()
	var wmu sync.Mutex
	defer cancelOnDone(ctx, st, &wmu)()
	if _, all, err := a.offerDirect(ctx, st, &wmu, files, b, onRead); err != nil || !all {
		return 0, "", cmp.Or(err, errNotDirect)
	}
	res, err := backupFrames(st, nil, nil)
	if err != nil {
		return 0, "", err
	}
	if !res.OK || len(res.SHA256) != 64 {
		return 0, "", errNotDirect
	}
	return res.Bytes, res.SHA256, nil
}
