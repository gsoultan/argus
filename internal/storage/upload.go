package storage

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/minio/minio-go/v7"
)

// UploadOptions is what an upload knows before its first byte, and how it
// treats a destination that goes away.
type UploadOptions struct {
	// Size is how large the file will be; 0 is not known.
	Size int64
	// Patience is how long the destination may be away before the upload
	// fails; 0 fails at the first error.
	Patience time.Duration
	// OnWait hears each time the upload waits to try again.
	OnWait func(why error)
}

// Upload is a file on its way to where it is kept, written as it arrives:
// nothing of it waits on this machine's disk. Nobody finds it under its key
// before Commit.
type Upload interface {
	// Write takes the next bytes, in order.
	Write(p []byte) (int, error)
	// Commit puts the whole file under its key.
	Commit() error
	// Abort removes what was written, committed or not. An error is that
	// some of it may still be there.
	Abort() error
	// Key is what the file is read back with.
	Key() string
	// Ref is what DiscardUpload needs, beside the key, to remove an
	// unfinished upload after this program ended in the middle of it.
	Ref() string
	// Reconnected says the destination went away and came back while the
	// file was written, so the file should be read back.
	Reconnected() bool
}

// Uploader is a place files are written to as they arrive.
type Uploader interface {
	StartUpload(ctx context.Context, key string, opt UploadOptions) (Upload, error)
	// DiscardUpload removes what an unfinished upload of key left behind.
	DiscardUpload(ctx context.Context, key, ref string) error
}

var (
	_ Uploader = (*SMB)(nil)
	_ Uploader = (*BucketFolder)(nil)
	_ Uploader = (*Client)(nil)
	_ Uploader = (*Azure)(nil)
	_ Uploader = (*Dir)(nil)
	_ Uploader = (*Layered)(nil)
	_ Uploader = (*Scoped)(nil)
)

// abortWait bounds removing an upload that will not be kept.
const abortWait = 30 * time.Second

// Waits between tries at a part. Variables so a test does not wait as long.
var (
	partRetryMin = 2 * time.Second
	partRetryMax = 30 * time.Second
)

/* ── In parts: a bucket or a container ───────────────────────────────────── */

// Sizes of the parts an upload holds in memory, one at a time. A bucket
// takes 10,000 parts (an Azure blob 50,000 blocks) and some want every part
// but the last the same size, so the size is settled at the start: for a
// file whose size is not known, one that reaches 625 GB.
const (
	partMin     = 16 << 20
	partUnknown = 64 << 20
	partMost    = 10000
)

func partSize(size int64) int {
	if size <= 0 {
		return partUnknown
	}
	n := max(partMin, (size+partMost-1)/partMost)
	return int((n + 1<<20 - 1) &^ (1<<20 - 1))
}

// partUpload writes a file in parts through put, finish and abort.
type partUpload struct {
	ctx       context.Context
	opt       UploadOptions
	key, ref  string
	size      int
	buf       []byte
	n         int
	put       func(ctx context.Context, n int, p []byte) error
	finish    func(ctx context.Context) error
	abort     func(ctx context.Context) error
	remove    func(ctx context.Context) error
	again     func(err error) bool
	finishing bool
}

func (u *partUpload) Key() string { return u.key }
func (u *partUpload) Ref() string { return u.ref }

// Reconnected is false however often a part was sent again: the service
// checks each part, and answers for it once it is stored.
func (u *partUpload) Reconnected() bool { return false }

func (u *partUpload) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		k := min(u.size-len(u.buf), len(p))
		u.buf = append(u.buf, p[:k]...)
		p = p[k:]
		if len(u.buf) == u.size {
			if err := u.flush(); err != nil {
				return n, err
			}
		}
		n += k
	}
	return n, nil
}

func (u *partUpload) flush() error {
	n := u.n + 1
	if n > partMost {
		return fmt.Errorf("the file is larger than the %d parts of %d MB its upload can take", partMost, u.size>>20)
	}
	if err := u.patiently(func() error { return u.put(u.ctx, n, u.buf) }); err != nil {
		return fmt.Errorf("upload %s: part %d: %w", u.key, n, err)
	}
	u.n, u.buf = n, u.buf[:0]
	return nil
}

// patiently runs fn until it works, fails for good, or has failed for
// longer than the upload's patience.
func (u *partUpload) patiently(fn func() error) error {
	var since time.Time
	for wait := partRetryMin; ; wait = min(2*wait, partRetryMax) {
		err := fn()
		if err == nil || u.ctx.Err() != nil || !u.again(err) {
			return err
		}
		if since.IsZero() {
			since = time.Now()
		}
		if time.Since(since)+wait > u.opt.Patience {
			return err
		}
		if u.opt.OnWait != nil {
			u.opt.OnWait(err)
		}
		select {
		case <-time.After(wait):
		case <-u.ctx.Done():
			return u.ctx.Err()
		}
	}
}

func (u *partUpload) Commit() error {
	if len(u.buf) > 0 || u.n == 0 {
		if err := u.flush(); err != nil {
			return err
		}
	}
	u.finishing = true
	if err := u.patiently(func() error { return u.finish(u.ctx) }); err != nil {
		return fmt.Errorf("finish the upload of %s: %w", u.key, err)
	}
	return nil
}

func (u *partUpload) Abort() error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(u.ctx), abortWait)
	defer cancel()
	// A finish that failed may still have happened there.
	if u.finishing {
		if err := u.remove(ctx); err != nil {
			return err
		}
	}
	return u.abort(ctx)
}

// StartUpload begins a multipart upload of key.
func (c *Client) StartUpload(ctx context.Context, key string, opt UploadOptions) (Upload, error) {
	if c == nil {
		return nil, ErrNotConfigured
	}
	core := minio.Core{Client: c.mc}
	u := &partUpload{ctx: ctx, opt: opt, key: key, size: partSize(opt.Size), again: s3Again}
	err := u.patiently(func() (err error) { u.ref, err = c.BeginUpload(ctx, key); return err })
	if err != nil {
		return nil, err
	}
	var parts []minio.CompletePart
	var total int64
	u.put = func(ctx context.Context, n int, p []byte) error {
		got, err := core.PutObjectPart(ctx, c.bucket, key, u.ref, n, bytes.NewReader(p), int64(len(p)), minio.PutObjectPartOptions{})
		if err == nil {
			parts = append(parts, minio.CompletePart{PartNumber: n, ETag: got.ETag})
			total += int64(len(p))
		}
		return err
	}
	u.finish = func(ctx context.Context) error {
		_, err := core.CompleteMultipartUpload(ctx, c.bucket, key, u.ref, parts, minio.PutObjectOptions{})
		// An answer that was lost: the upload is gone because it is done,
		// which the object's size shows.
		info, serr := c.mc.StatObject(ctx, c.bucket, key, minio.StatObjectOptions{})
		switch {
		case err != nil && (serr != nil || info.Size != total):
			return err
		case serr != nil:
			return fmt.Errorf("read back: %w", serr)
		case info.Size != total:
			return fmt.Errorf("the bucket holds %d bytes of %d", info.Size, total)
		}
		return nil
	}
	u.abort = func(ctx context.Context) error { return c.DiscardUpload(ctx, key, u.ref) }
	u.remove = func(ctx context.Context) error { return c.Delete(ctx, key) }
	return u, nil
}

// DiscardUpload abandons a multipart upload, whose parts a bucket keeps,
// and charges for, until it is told to.
func (c *Client) DiscardUpload(ctx context.Context, key, ref string) error {
	if ref == "" {
		return nil
	}
	err := c.AbortUpload(ctx, key, ref)
	if minio.ToErrorResponse(err).Code == "NoSuchUpload" {
		return nil
	}
	return err
}

// s3Again says whether err is the bucket being away rather than refusing.
func s3Again(err error) bool {
	r, ok := errors.AsType[minio.ErrorResponse](err)
	if !ok {
		return true
	}
	return r.StatusCode >= 500 || r.StatusCode == http.StatusTooManyRequests || r.StatusCode == http.StatusRequestTimeout
}

// StartUpload begins writing key in blocks.
func (a *Azure) StartUpload(ctx context.Context, key string, opt UploadOptions) (Upload, error) {
	if a == nil {
		return nil, ErrNotConfigured
	}
	u := &partUpload{ctx: ctx, opt: opt, key: key, size: partSize(opt.Size), again: azureAgain}
	var ids []string
	u.put = func(ctx context.Context, n int, p []byte) error {
		id := base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "argus-block-%08d", n-1))
		resp, err := a.do(ctx, http.MethodPut, a.blobURL(key, url.Values{"comp": {"block"}, "blockid": {id}}),
			http.Header{}, bytes.NewReader(p), int64(len(p)))
		if err != nil {
			return err
		}
		resp.Body.Close()
		ids = append(ids, id)
		return nil
	}
	u.finish = func(ctx context.Context) error { return a.commitBlocks(ctx, key, ids, http.Header{}) }
	// Blocks not committed are discarded by the service after a week.
	u.abort = func(context.Context) error { return nil }
	u.remove = func(ctx context.Context) error { return a.Delete(ctx, key) }
	return u, nil
}

// DiscardUpload has nothing to do: the service discards blocks that were
// never committed.
func (a *Azure) DiscardUpload(context.Context, string, string) error { return nil }

/* ── The control plane's own disk ────────────────────────────────────────── */

// fileUpload is a file being written in the recordings directory.
type fileUpload struct {
	f        *os.File
	key, dst string
	stored   bool
}

func partialName(dst string) string {
	return filepath.Join(filepath.Dir(dst), ".upload-"+filepath.Base(dst))
}

// StartUpload begins writing key beside where it goes.
func (d *Dir) StartUpload(_ context.Context, key string, _ UploadOptions) (Upload, error) {
	if d == nil {
		return nil, ErrNotConfigured
	}
	dst, err := d.path(key)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(partialName(dst), os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	return &fileUpload{f: f, key: key, dst: dst}, nil
}

// DiscardUpload removes the unfinished file of key.
func (d *Dir) DiscardUpload(_ context.Context, key, _ string) error {
	dst, err := d.path(key)
	if err != nil {
		return err
	}
	return removeFile(partialName(dst))
}

func removeFile(p string) error {
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (u *fileUpload) Write(p []byte) (int, error) { return u.f.Write(p) }
func (u *fileUpload) Key() string                 { return u.key }
func (u *fileUpload) Ref() string                 { return "" }
func (u *fileUpload) Reconnected() bool           { return false }

// Folder is where the file is written, for whoever watches its free space.
func (u *fileUpload) Folder() string { return filepath.Dir(u.dst) }

func (u *fileUpload) Commit() error {
	err := u.f.Sync()
	if cerr := u.f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(u.f.Name(), u.dst)
	}
	if err != nil {
		return fmt.Errorf("store %s: %w", u.key, err)
	}
	u.stored = true
	return nil
}

func (u *fileUpload) Abort() error {
	_ = u.f.Close()
	if u.stored {
		return removeFile(u.dst)
	}
	return removeFile(u.f.Name())
}

/* ── The stores in front of them ─────────────────────────────────────────── */

func uploaderOf(s any) (Uploader, error) {
	u, ok := s.(Uploader)
	if !ok {
		return nil, fmt.Errorf("%T cannot store a file as it arrives", s)
	}
	return u, nil
}

// StartUpload begins writing key in the primary.
func (l *Layered) StartUpload(ctx context.Context, key string, opt UploadOptions) (Upload, error) {
	u, err := uploaderOf(l.Primary)
	if err != nil {
		return nil, err
	}
	return u.StartUpload(ctx, key, opt)
}

// DiscardUpload removes what an unfinished upload left in the primary.
func (l *Layered) DiscardUpload(ctx context.Context, key, ref string) error {
	u, err := uploaderOf(l.Primary)
	if err != nil {
		return err
	}
	return u.DiscardUpload(ctx, key, ref)
}

// StartUpload begins writing key within the organization's prefix, as
// PutKey stores a file: its Key has the prefix.
func (s *Scoped) StartUpload(ctx context.Context, key string, opt UploadOptions) (Upload, error) {
	if s == nil || s.inner == nil {
		return nil, ErrNotConfigured
	}
	u, err := uploaderOf(s.inner)
	if err != nil {
		return nil, err
	}
	return u.StartUpload(ctx, s.prefix+key, opt)
}

// DiscardUpload removes an unfinished upload of key, which an Upload's Key
// returned: the prefix is already on it.
func (s *Scoped) DiscardUpload(ctx context.Context, key, ref string) error {
	if s == nil || s.inner == nil {
		return ErrNotConfigured
	}
	if !s.Owns(key) {
		return fmt.Errorf("object %q is not this organization's", key)
	}
	u, err := uploaderOf(s.inner)
	if err != nil {
		return err
	}
	return u.DiscardUpload(ctx, key, ref)
}

// folderUpload is an upload in a folder of a bucket, whose key does not say
// so.
type folderUpload struct {
	Upload
	key string
}

func (u folderUpload) Key() string { return u.key }

// StartUpload begins writing key under the folder.
func (f *BucketFolder) StartUpload(ctx context.Context, key string, opt UploadOptions) (Upload, error) {
	b, err := uploaderOf(f.b)
	if err != nil {
		return nil, err
	}
	u, err := b.StartUpload(ctx, f.prefix+key, opt)
	if err != nil {
		return nil, err
	}
	return folderUpload{u, key}, nil
}

// DiscardUpload removes an unfinished upload of key.
func (f *BucketFolder) DiscardUpload(ctx context.Context, key, ref string) error {
	b, err := uploaderOf(f.b)
	if err != nil {
		return err
	}
	return b.DiscardUpload(ctx, f.prefix+key, ref)
}
