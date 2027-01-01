package smbshare

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"time"

	"github.com/cloudsoda/go-smb2"
)

// Options is how a transfer treats a share that goes away.
type Options struct {
	// Patience is how long it may be away before the transfer fails; 0
	// fails on the first dropped connection.
	Patience time.Duration
	// Reach is how long to look for a share that has not answered yet, when
	// it is shorter: a server with no way there should find out soon.
	Reach time.Duration
	// OnWait hears each time the transfer waits to connect again.
	OnWait func(why error)
	// Replace lets Commit take the place of a file already under the key.
	Replace bool
	// Size is how large the file will be, when that is known: a share
	// without room for it says so before anything is written.
	Size int64
}

// PartialSuffix is what a file is called, after its key, until it is whole.
const PartialSuffix = ".partial"

// writeChunk is how much is sent in one go: the most an SMB server takes in
// one request.
const writeChunk = 1 << 20

// errShort is a share that no longer has what it said it took.
var errShort = errors.New("the share lost part of the file while it was away")

// Upload is a file being written to the share as it arrives. It is written
// beside its key and takes the key's name in Commit.
type Upload struct {
	l        *link
	key      string
	dst, tmp string
	opt      Options
	off      int64
	buf      []byte
	stored   bool
}

// Start begins writing key. Nothing is under key until Commit.
func (s *Share) Start(ctx context.Context, key string, opt Options) (*Upload, error) {
	dst, err := s.path(key)
	if err != nil {
		return nil, err
	}
	u := &Upload{key: key, dst: dst, tmp: dst + PartialSuffix, opt: opt}
	u.l = &link{s: s, ctx: ctx, patience: opt.Patience, reach: opt.Reach, onWait: opt.OnWait, open: u.open}
	err = u.l.do(func(sh *smb2.Share, _ *smb2.File) error {
		if opt.Size <= 0 {
			return nil
		}
		// A share that cannot say how much room it has is written to
		// anyway: it says no when it is full.
		if st, err := sh.Statfs(path.Dir(u.tmp)); err == nil {
			if free := st.AvailableBlockCount() * st.BlockSize(); st.TotalBlockCount() > 0 && free < uint64(opt.Size) {
				return errNoRoom{need: opt.Size, free: int64(free)}
			}
		}
		return nil
	})
	if err != nil {
		_ = u.Abort()
		return nil, err
	}
	return u, nil
}

// errNoRoom is a share with less free space than the file needs.
type errNoRoom struct{ need, free int64 }

func (e errNoRoom) Error() string {
	return fmt.Sprintf("the share has %d MB free and the file needs %d MB", e.free>>20, (e.need+1<<20-1)>>20)
}

// open opens the unfinished file: new the first time, and where it was left
// after a dropped connection.
func (u *Upload) open(sh *smb2.Share) (*smb2.File, error) {
	if u.off > 0 {
		f, err := sh.OpenFile(u.tmp, os.O_RDWR, 0o600)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, errShort
			}
			return nil, smbError("opening "+u.tmp+" again", err)
		}
		if st, err := f.Stat(); err != nil {
			return nil, smbError("reading "+u.tmp, err)
		} else if st.Size() < u.off {
			return nil, errShort
		}
		return f, nil
	}
	if dir := path.Dir(u.dst); dir != "." {
		if err := sh.MkdirAll(dir, 0o700); err != nil {
			return nil, smbError("making the folder "+dir, err)
		}
	}
	f, err := sh.OpenFile(u.tmp, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, smbError("writing "+u.tmp, full(err))
	}
	return f, nil
}

// Write takes the file's next bytes. What it holds is rewritten after a
// dropped connection: the share may have taken all, part or none of it.
func (u *Upload) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		k := min(writeChunk-len(u.buf), len(p))
		u.buf = append(u.buf, p[:k]...)
		p = p[k:]
		if len(u.buf) == writeChunk {
			if err := u.flush(); err != nil {
				return n, err
			}
		}
		n += k
	}
	return n, nil
}

func (u *Upload) flush() error {
	if len(u.buf) == 0 {
		return nil
	}
	err := u.l.do(func(_ *smb2.Share, f *smb2.File) error {
		_, err := f.WriteAt(u.buf, u.off)
		return err
	})
	if err != nil {
		return smbError("writing "+u.tmp, full(err))
	}
	u.off += int64(len(u.buf))
	u.buf = u.buf[:0]
	return nil
}

// Commit puts the file under its key once the share has all of it on disk.
func (u *Upload) Commit() error {
	if err := u.flush(); err != nil {
		return err
	}
	err := u.l.do(func(_ *smb2.Share, f *smb2.File) error {
		// Some shares have no flush; one that fails to write says so in
		// the size.
		if err := f.Sync(); err != nil && dropped(err) {
			return err
		}
		st, err := f.Stat()
		if err != nil {
			return err
		}
		if st.Size() != u.off {
			return errShort
		}
		return nil
	})
	if err != nil {
		return smbError("finishing "+u.tmp, full(err))
	}
	// Renamed with the file closed, and on a link that no longer opens it:
	// after a dropped connection the rename may already have happened.
	if u.l.f != nil {
		_ = u.l.f.Close()
		u.l.f = nil
	}
	u.l.open = nil
	tried := false
	err = u.l.do(func(sh *smb2.Share, _ *smb2.File) error {
		st, err := sh.Stat(u.dst)
		switch {
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			return err
		case err == nil && tried && st.Size() == u.off && gone(sh, u.tmp):
			return nil
		case err == nil && !u.opt.Replace:
			return fmt.Errorf("%s is already there: %w", u.dst, fs.ErrExist)
		}
		tried = true
		return sh.Rename(u.tmp, u.dst)
	})
	if err != nil {
		return smbError("naming "+u.dst, err)
	}
	u.stored = true
	u.l.close()
	return nil
}

func gone(sh *smb2.Share, name string) bool {
	_, err := sh.Stat(name)
	return errors.Is(err, fs.ErrNotExist)
}

// Abort removes what was written: the unfinished file, or the whole one
// when it was committed. An error is that it may still be there.
func (u *Upload) Abort() error {
	p := u.tmp
	if u.stored {
		p = u.dst
	}
	err := u.l.remove(p)
	u.l.drop()
	if err == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(u.l.ctx), smbTimeout)
	defer cancel()
	return u.l.s.remove(ctx, p, abortPatience)
}

// Key is what the file is read back with.
func (u *Upload) Key() string { return u.key }

// Ref is empty: key alone finds an unfinished file again (Discard).
func (u *Upload) Ref() string { return "" }

// Reconnected says the connection was lost and made again while the file
// was written. The share said it took every byte, but one that lost power
// may not have had them on disk: read such a file back.
func (u *Upload) Reconnected() bool { return u.l.drops > 0 }

// Discard removes what an upload of key left behind when its program ended
// before it did.
func (s *Share) Discard(ctx context.Context, key string) error {
	p, err := s.path(key)
	if err != nil {
		return err
	}
	return s.remove(ctx, p+PartialSuffix, abortPatience)
}

// reader is a file open on a share that picks up where it was when the
// connection drops, and signs out when it is closed.
type reader struct {
	l    *link
	off  int64
	size int64
}

// Get opens key for reading. The session stays open until it is closed.
func (s *Share) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	p, err := s.path(key)
	if err != nil {
		return nil, err
	}
	r := &reader{l: &link{s: s, ctx: ctx, open: func(sh *smb2.Share) (*smb2.File, error) { return sh.Open(p) }}}
	err = r.l.do(func(_ *smb2.Share, f *smb2.File) error {
		st, err := f.Stat()
		if err == nil {
			r.size = st.Size()
		}
		return err
	})
	if err != nil {
		r.l.close()
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%s: %w", p, os.ErrNotExist)
		}
		return nil, err
	}
	// Patient only once the file is open: a share that is not there at all
	// is said at once.
	r.l.patience = Patience
	return r, nil
}

func (r *reader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	left := r.size - r.off
	if left <= 0 {
		return 0, io.EOF
	}
	p = p[:min(int64(len(p)), left, writeChunk)]
	n := 0
	err := r.l.do(func(_ *smb2.Share, f *smb2.File) error {
		k, err := f.ReadAt(p, r.off)
		if n = k; k > 0 {
			return nil
		}
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("the file ends at %d bytes, it was %d: %w", r.off, r.size, errShort)
		}
		return err
	})
	r.off += int64(n)
	return n, err
}

func (r *reader) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		off += r.off
	case io.SeekEnd:
		off += r.size
	}
	if off < 0 {
		return r.off, fs.ErrInvalid
	}
	r.off = off
	return off, nil
}

func (r *reader) Close() error {
	r.l.close()
	return nil
}
