package smbshare

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"slices"
	"strconv"
	"time"

	"github.com/cloudsoda/go-smb2"
)

// Patience is how long a transfer waits for a share that went away to come
// back: a NAS that restarts for an update is back within it.
const Patience = 10 * time.Minute

// Variables, so a test does not wait as long as a person would.
var (
	// firstPatience bounds the same wait before the share ever answered:
	// an address with nothing behind it is said sooner.
	firstPatience = time.Minute
	// opTimeout is how long the share may take over one request before its
	// connection counts as lost. Without it a share that vanished without a
	// word (power, a cable) would hold a transfer for ever.
	opTimeout = 90 * time.Second
	// abortPatience is how long removing an unfinished file waits for the
	// share to let go of the connection that was writing it.
	abortPatience = 15 * time.Second
	retryMin      = time.Second
	retryMax      = 20 * time.Second
)

// link is a signed-in connection to the share that is made again when it
// drops, with one file open on it when open is set.
type link struct {
	s        *Share
	ctx      context.Context
	patience time.Duration
	// reach bounds the wait before the share ever answered.
	reach time.Duration
	// onWait hears why the link is waiting to try again.
	onWait func(why error)
	// open opens the file the link is about, each time it connects.
	open func(sh *smb2.Share) (*smb2.File, error)

	conn   net.Conn
	cancel context.CancelFunc
	sess   *smb2.Session
	sh     *smb2.Share
	f      *smb2.File

	// up is set once the share has answered; drops counts the connections
	// lost since.
	up    bool
	drops int
}

// do runs fn on the link, connecting first when it has to. When the
// connection fails, and only then, it connects again and runs fn again,
// until the share has been away for the link's patience: fn must be safe to
// repeat.
func (l *link) do(fn func(sh *smb2.Share, f *smb2.File) error) error {
	var since time.Time
	for wait := retryMin; ; wait = min(2*wait, retryMax) {
		err := l.once(fn)
		if err == nil {
			return nil
		}
		if l.ctx.Err() != nil {
			l.drop()
			return l.ctx.Err()
		}
		if !dropped(err) {
			return err
		}
		if l.sh != nil {
			l.drops++
		}
		l.drop()
		if since.IsZero() {
			since = time.Now()
		}
		patience := l.patience
		if !l.up {
			patience = min(patience, cmp.Or(l.reach, firstPatience))
		}
		if gone := time.Since(since); gone+wait > patience {
			if patience > 0 {
				err = fmt.Errorf("%w (tried again for %s)", err, max(gone, time.Second).Round(time.Second))
			}
			return err
		}
		if l.onWait != nil {
			l.onWait(err)
		}
		select {
		case <-time.After(wait):
		case <-l.ctx.Done():
			return l.ctx.Err()
		}
	}
}

// once is one try, whose every step is bounded by opTimeout.
func (l *link) once(fn func(sh *smb2.Share, f *smb2.File) error) error {
	if l.sh == nil {
		if err := l.connect(); err != nil {
			return err
		}
	}
	conn, cancel := l.conn, l.cancel
	t := time.AfterFunc(opTimeout, func() { cancel(); _ = conn.Close() })
	defer t.Stop()
	if l.open != nil && l.f == nil {
		f, err := l.open(l.sh)
		if err != nil {
			return err
		}
		l.f = f
	}
	err := fn(l.sh, l.f)
	if !t.Stop() && err != nil && l.ctx.Err() == nil {
		return fmt.Errorf("the share did not answer for %s: %w", opTimeout, net.ErrClosed)
	}
	return err
}

func (l *link) connect() error {
	ctx, cancel := context.WithTimeout(l.ctx, smbTimeout)
	defer cancel()
	addr := net.JoinHostPort(l.s.cfg.Host, strconv.Itoa(l.s.cfg.Port))
	nd := net.Dialer{KeepAlive: 30 * time.Second}
	conn, err := nd.DialContext(ctx, "tcp", addr)
	if err != nil {
		return smbError("reaching "+addr, err)
	}
	// A server that takes the connection and then says nothing.
	t := time.AfterFunc(smbTimeout, func() { _ = conn.Close() })
	defer t.Stop()
	signIn := l.s.Signer()
	if l.s.signIn != nil {
		signIn = l.s.signIn(ctx)
	}
	who := &relayed{s: signIn}
	d := &smb2.Dialer{Negotiator: smb2.Negotiator{RequireMessageSigning: true}, Initiator: who}
	sess, err := d.DialConn(ctx, conn, addr)
	if err != nil {
		_ = conn.Close()
		if who.err != nil {
			err = refused{who.err}
		}
		return smbError("signing in to "+addr, err)
	}
	sctx, stop := context.WithCancel(l.ctx)
	sh, err := sess.WithContext(sctx).Mount(l.s.cfg.Share)
	if err != nil {
		stop()
		_ = conn.Close()
		return smbError(`opening the share \\`+l.s.cfg.Host+`\`+l.s.cfg.Share, err)
	}
	// Mount's own share has no context. A request to a connection that just
	// died would wait on it forever, and so would the library's closing of
	// a file nobody holds any more, which runs in the one goroutine every
	// finalizer of the program shares.
	l.conn, l.cancel, l.sess, l.sh, l.up = conn, stop, sess, sh.WithContext(sctx), true
	return nil
}

// drop lets go of the connection without a word to the share.
func (l *link) drop() {
	if l.conn == nil {
		return
	}
	l.cancel()
	_ = l.conn.Close()
	l.conn, l.cancel, l.sess, l.sh, l.f = nil, nil, nil, nil, nil
}

// remove deletes p over the connection there is: a program that cannot sign
// in again by itself (signin.go) has no other. Leaving the share closes the
// file it was writing, which the share would not delete while it is open.
func (l *link) remove(p string) error {
	if l.conn == nil {
		return net.ErrClosed
	}
	conn := l.conn
	t := time.AfterFunc(smbTimeout, func() { _ = conn.Close() })
	defer t.Stop()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(l.ctx), smbTimeout)
	defer cancel()
	if err := l.sh.WithContext(ctx).Umount(); err != nil {
		return err
	}
	sh, err := l.sess.WithContext(ctx).Mount(l.s.cfg.Share)
	if err != nil {
		return err
	}
	sh = sh.WithContext(ctx)
	if err := sh.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	_ = sh.Umount()
	_ = l.sess.WithContext(ctx).Logoff()
	return nil
}

// close closes the file and signs out, when the share is there to hear it.
func (l *link) close() {
	if l.conn == nil {
		return
	}
	conn, stop := l.conn, l.cancel
	t := time.AfterFunc(smbTimeout, func() { stop(); _ = conn.Close() })
	defer t.Stop()
	if l.ctx.Err() == nil {
		if l.f != nil {
			_ = l.f.Close()
		}
		_ = l.sh.Umount()
		ctx, cancel := context.WithTimeout(context.Background(), smbTimeout)
		defer cancel()
		_ = l.sess.WithContext(ctx).Logoff()
	}
	l.drop()
}

// Answers of a share that is going away, coming back, or still holding the
// connection that was lost ([MS-ERREF] 2.3).
var passing = []uint32{
	0xC0000043, // SHARING_VIOLATION: the lost connection's file is still open
	0xC000009A, // INSUFFICIENT_RESOURCES
	0xC00000B5, // IO_TIMEOUT
	0xC00000C9, // NETWORK_NAME_DELETED
	0xC00000D0, // REQUEST_NOT_ACCEPTED
	0xC0000128, // FILE_CLOSED
	0xC000013C, // REMOTE_DISCONNECT
	0xC0000203, // USER_SESSION_DELETED
	0xC000020C, // CONNECTION_DISCONNECTED
	0xC000020D, // CONNECTION_RESET
	0xC000035C, // NETWORK_SESSION_EXPIRED
	0xC0000466, // SERVER_UNAVAILABLE
}

// dropped says whether err is the connection's or the share's being away,
// which trying again can mend, rather than an answer: a wrong password, no
// permission, a full disk.
func dropped(err error) bool {
	if _, ok := errors.AsType[refused](err); ok {
		return false
	}
	if re, ok := errors.AsType[*smb2.ResponseError](err); ok {
		return slices.Contains(passing, re.Code)
	}
	for _, is := range []error{fs.ErrNotExist, fs.ErrExist, fs.ErrPermission, fs.ErrInvalid, context.Canceled, errShort} {
		if errors.Is(err, is) {
			// A canceled context that is not the caller's is opTimeout's.
			return false
		}
	}
	return true
}

// Full is the share having no room for a file, as people say it.
func full(err error) error {
	if re, ok := errors.AsType[*smb2.ResponseError](err); ok {
		switch re.Code {
		case 0xC000007F: // DISK_FULL
			return errors.New("the share's disk is full; free some space there, then try again")
		case 0xC0000044: // QUOTA_EXCEEDED
			return errors.New("the account's quota on the share is used up")
		}
	}
	return err
}
