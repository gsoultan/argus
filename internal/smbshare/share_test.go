package smbshare

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fromEnv is the share ARGUS_TEST_SMB names, as
// smb://user:password@host:port/share/folder, in a folder of this test's
// own; the test skips without it.
func fromEnv(t *testing.T) *Share {
	t.Helper()
	raw := os.Getenv("ARGUS_TEST_SMB")
	if raw == "" {
		t.Skip("ARGUS_TEST_SMB is not set (smb://user:password@host:port/share/folder)")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := u.User.Password()
	port, _ := strconv.Atoi(u.Port())
	share, folder, _ := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
	s, err := New(Config{Host: u.Hostname(), Port: port, Share: share, Folder: folder + "/" + t.Name(),
		User: u.User.Username(), Password: pw})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// line is the network between this program and the share, to be cut.
type line struct {
	to string
	mu sync.Mutex
	up []net.Conn
	// down refuses new connections; silent takes them and passes nothing on.
	down, silent atomic.Bool
	// cutAt cuts the connection in place of passing on the share's n-th
	// answer, counted from 1 over every connection.
	cutAt, answers atomic.Int64
	conns          atomic.Int64
}

func throughLine(t *testing.T, s *Share) (*Share, *line) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &line{to: net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.cfg.Port))}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if l.down.Load() {
				_ = c.Close()
				continue
			}
			r, err := net.Dial("tcp", l.to)
			if err != nil {
				_ = c.Close()
				continue
			}
			l.conns.Add(1)
			l.mu.Lock()
			l.up = append(l.up, c, r)
			l.mu.Unlock()
			wg.Go(func() { l.pass(r, c, false) })
			wg.Go(func() { l.pass(c, r, true) })
		}
	})
	t.Cleanup(func() { _ = ln.Close(); l.cut(); wg.Wait() })
	via := *s
	via.cfg.Host, via.cfg.Port = "127.0.0.1", ln.Addr().(*net.TCPAddr).Port
	return &via, l
}

func (l *line) pass(to, from net.Conn, answer bool) {
	defer to.Close()
	defer from.Close()
	buf := make([]byte, 2<<20)
	for {
		n, err := from.Read(buf)
		if n > 0 && !l.silent.Load() {
			if answer && l.answers.Add(1) == l.cutAt.Load() {
				return
			}
			if _, err := to.Write(buf[:n]); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (l *line) cut() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.up {
		_ = c.Close()
	}
	l.up = nil
}

// quick makes the waits short for a test.
func quick(t *testing.T) {
	a, b, c, d, e := retryMin, retryMax, opTimeout, firstPatience, abortPatience
	retryMin, retryMax, abortPatience = 5*time.Millisecond, 50*time.Millisecond, 500*time.Millisecond
	t.Cleanup(func() { retryMin, retryMax, opTimeout, firstPatience, abortPatience = a, b, c, d, e })
}

func random(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func readAll(t *testing.T, s *Share, key string) []byte {
	t.Helper()
	rc, err := s.Get(t.Context(), key)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	return b
}

// A password that is wrong is refused at signing in, at once: trying it
// again would lock the account out.
func TestAWrongPasswordIsNotTriedAgain(t *testing.T) {
	bad, l := throughLine(t, fromEnv(t))
	bad.cfg.Password += "-wrong"
	_, err := bad.Start(t.Context(), "x", Options{Patience: time.Minute})
	if err == nil || !strings.Contains(err.Error(), "signing in") {
		t.Fatalf("a wrong password: %v", err)
	}
	if n := l.conns.Load(); n != 2 { // Start, and Abort's look for what it left
		t.Fatalf("%d connections", n)
	}
}

// The connection is cut at every answer the share gives in turn: signing
// in, making the folder, writing, flushing, renaming. Whichever it is, the
// file lands whole, once, under its name.
func TestAnUploadOutlivesACutAtAnyPoint(t *testing.T) {
	quick(t)
	s, l := throughLine(t, fromEnv(t))
	want := random(2*writeChunk + 777)
	for at := int64(1); ; at++ {
		l.answers.Store(0)
		l.cutAt.Store(at)
		key := "cut/" + strconv.Itoa(int(at)) + ".argusdump"
		waited := 0
		u, err := s.Start(t.Context(), key, Options{Patience: 20 * time.Second, Size: int64(len(want)), OnWait: func(error) { waited++ }})
		if err != nil {
			t.Fatalf("cut at answer %d: start: %v", at, err)
		}
		if _, err := io.Copy(u, bytes.NewReader(want)); err != nil {
			t.Fatalf("cut at answer %d: write: %v", at, err)
		}
		if err := u.Commit(); err != nil {
			t.Fatalf("cut at answer %d: commit: %v", at, err)
		}
		was := l.answers.Load() >= at
		l.cutAt.Store(0)
		if got := readAll(t, s, key); !bytes.Equal(got, want) {
			t.Fatalf("cut at answer %d: the share holds %d bytes that are not the file's %d", at, len(got), len(want))
		}
		if rc, err := s.Get(t.Context(), key+PartialSuffix); !errors.Is(err, fs.ErrNotExist) {
			if err == nil {
				_ = rc.Close()
			}
			t.Fatalf("cut at answer %d: the unfinished file is still there: %v", at, err)
		}
		if err := s.Delete(t.Context(), key); err != nil {
			t.Fatal(err)
		}
		if !was {
			if at < 12 {
				t.Fatalf("the share gave only %d answers", at)
			}
			return // the upload was over before the cut
		}
	}
}

// A share that goes silent, with the connection open, is a share that went
// away.
func TestASilentShareIsLeftAndFoundAgain(t *testing.T) {
	quick(t)
	s, l := throughLine(t, fromEnv(t))
	opTimeout = 300 * time.Millisecond
	want := random(3 * writeChunk)
	u, err := s.Start(t.Context(), "silent", Options{Patience: 20 * time.Second, OnWait: func(error) { l.silent.Store(false) }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.Write(want[:writeChunk]); err != nil {
		t.Fatal(err)
	}
	l.silent.Store(true)
	if _, err := u.Write(want[writeChunk:]); err != nil {
		t.Fatal(err)
	}
	if err := u.Commit(); err != nil {
		t.Fatal(err)
	}
	if !u.Reconnected() || !bytes.Equal(readAll(t, s, "silent"), want) {
		t.Fatal("the file is not what was written")
	}
	_ = s.Delete(t.Context(), "silent")
}

// A share that stays away fails the upload after its patience, and what was
// written can be removed once it is back.
func TestAShareThatStaysAway(t *testing.T) {
	quick(t)
	s, l := throughLine(t, fromEnv(t))
	u, err := s.Start(t.Context(), "away", Options{Patience: 400 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.Write(random(writeChunk)); err != nil {
		t.Fatal(err)
	}
	l.down.Store(true)
	l.cut()
	if _, err := u.Write(random(writeChunk)); err == nil || !strings.Contains(err.Error(), "tried again for") {
		t.Fatalf("a share that stayed away: %v", err)
	}
	if err := u.Abort(); err == nil {
		t.Fatal("removing the unfinished file from a share that is away said it worked")
	}
	l.down.Store(false)
	if rc, err := s.Get(t.Context(), "away"+PartialSuffix); err != nil {
		t.Fatalf("the unfinished file: %v", err)
	} else {
		_ = rc.Close()
	}
	for range 2 { // nothing there is not an error
		if err := s.Discard(t.Context(), "away"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Get(t.Context(), "away"+PartialSuffix); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("after discarding it: %v", err)
	}
}

// A file already there is someone's: an upload leaves it as it is.
func TestAnUploadReplacesNothing(t *testing.T) {
	s := fromEnv(t)
	put := func(body string) error {
		u, err := s.Start(t.Context(), "taken", Options{})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = u.Write([]byte(body))
		if err := u.Commit(); err != nil {
			if aerr := u.Abort(); aerr != nil {
				t.Fatal(aerr)
			}
			return err
		}
		return nil
	}
	if err := put("first"); err != nil {
		t.Fatal(err)
	}
	if err := put("second"); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("a second file under the name: %v", err)
	}
	if got := readAll(t, s, "taken"); string(got) != "first" {
		t.Fatalf("the share holds %q", got)
	}
	_ = s.Delete(t.Context(), "taken")
}

// A share without room for the file says so before a byte of it is sent.
func TestAShareWithoutRoomSaysSo(t *testing.T) {
	s := fromEnv(t)
	_, err := s.Start(t.Context(), "huge", Options{Size: 1 << 60})
	if err == nil || !strings.Contains(err.Error(), "MB free and the file needs") {
		t.Fatalf("a file larger than the share: %v", err)
	}
	if _, err := s.Get(t.Context(), "huge"+PartialSuffix); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("it left its unfinished file: %v", err)
	}
}

// relay answers for the account as the control plane does for a server.
type relay struct {
	SignIn
	t   *testing.T
	pw  string
	err error
}

func (r relay) Answer(c []byte) (Answer, error) {
	if r.err != nil {
		return Answer{}, r.err
	}
	a, err := r.SignIn.Answer(c)
	if bytes.Contains(a.Token, []byte(r.pw)) || bytes.Contains(a.Key, []byte(r.pw)) {
		r.t.Error("an answer holds the password")
	}
	return a, err
}

// A program that is not told the password signs in through one that is, as
// often as the connection drops, and can clear up after itself when nobody
// answers for it any more.
func TestSigningInForSomeoneElse(t *testing.T) {
	quick(t)
	s, l := throughLine(t, fromEnv(t))
	var no error
	asked := 0
	host, port, share := s.Place()
	r, err := NewSignedIn(host, port, share, func(context.Context) SignIn {
		asked++
		return relay{s.Signer(), t, s.cfg.Password, no}
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.Path("for/other")
	if err != nil {
		t.Fatal(err)
	}
	want := random(3*writeChunk + 5)
	u, err := r.Start(t.Context(), p, Options{Patience: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = u.Write(want[:2*writeChunk])
	l.cut()
	_, _ = u.Write(want[2*writeChunk:])
	if err := u.Commit(); err != nil {
		t.Fatal(err)
	}
	if asked < 2 || !u.Reconnected() || !bytes.Equal(readAll(t, s, "for/other"), want) {
		t.Fatalf("signed in %d times, or the file is not what was written", asked)
	}
	if n, err := s.Size(t.Context(), "for/other"); err != nil || n != int64(len(want)) {
		t.Fatalf("size %d %v", n, err)
	}
	_ = s.Delete(t.Context(), "for/other")

	// Nobody answers any more, in the middle of a file.
	ctx, cancel := context.WithCancel(t.Context())
	u, err = r.Start(ctx, p, Options{Patience: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = u.Write(want)
	no = errors.New("no longer answering")
	cancel()
	if err := u.Abort(); err != nil {
		t.Fatalf("clearing up without signing in again: %v", err)
	}
	if _, err := s.Size(t.Context(), "for/other"+PartialSuffix); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the unfinished file: %v", err)
	}
	// A refusal is not asked again.
	asked = 0
	if _, err := r.Start(t.Context(), p, Options{Patience: 20 * time.Second}); !errors.Is(err, no) || asked != 2 {
		t.Fatalf("refused: %v, asked %d times", err, asked)
	}
	for _, c := range [][]byte{nil, []byte("x"), append([]byte("NTLMSSP\x00\x01"), make([]byte, 60)...), bytes.Repeat([]byte("A"), 9<<10)} {
		if _, err := s.Signer().Answer(c); err == nil {
			t.Errorf("%d bytes that are no challenge were answered", len(c))
		}
	}
}

// A read picks up where the connection dropped, and starts where it is told.
func TestAReadOutlivesACut(t *testing.T) {
	quick(t)
	s, l := throughLine(t, fromEnv(t))
	want := random(5*writeChunk + 99)
	u, err := s.Start(t.Context(), "read", Options{})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = u.Write(want)
	if err := u.Commit(); err != nil {
		t.Fatal(err)
	}
	rc, err := s.Get(t.Context(), "read")
	if err != nil {
		t.Fatal(err)
	}
	const from = 12345
	if _, err := rc.(io.Seeker).Seek(from, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 0, len(want))
	buf := make([]byte, 300<<10)
	for {
		n, err := rc.Read(buf)
		got = append(got, buf[:n]...)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(got)%4 == 0 {
			l.cut()
		}
	}
	if !bytes.Equal(got, want[from:]) {
		t.Fatalf("read %d bytes that are not the file's last %d", len(got), len(want)-from)
	}
	_ = rc.Close() // a share keeps a file someone is reading
	if err := s.Delete(t.Context(), "read"); err != nil {
		t.Fatal(err)
	}
}

func TestNewRefusesWhatIsNotAShare(t *testing.T) {
	for _, c := range []struct {
		cfg  Config
		want string
	}{
		{Config{Share: "b", User: "u"}, "server's name"},
		{Config{Host: `\\nas`, Share: "b", User: "u"}, "not a server name"},
		{Config{Host: "nas", User: "u"}, "share's name"},
		{Config{Host: "nas", Share: "a/b", User: "u"}, "share's name"},
		{Config{Host: "nas", Share: "b"}, "account"},
		{Config{Host: "nas", Share: "b", User: "u", Port: 70000}, "not a port"},
	} {
		if _, err := New(c.cfg); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.cfg, err, c.want)
		}
	}
	s, err := New(Config{Host: "nas.local", Share: `\backups\`, Folder: `\argus\db\`, User: "u"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Name() != `\\nas.local\backups\argus\db` {
		t.Fatalf("name %q", s.Name())
	}
	// A key cannot climb out of the folder.
	for _, k := range []string{"", "../x", `a\b`, "a/../../b"} {
		if _, err := s.path(k); err == nil {
			t.Errorf("key %q was accepted", k)
		}
	}
	if p, err := s.path("backups/1/2.argusdump"); err != nil || p != "argus/db/backups/1/2.argusdump" {
		t.Fatalf("path %q %v", p, err)
	}
	if _, err := s.Get(t.Context(), "../etc/passwd"); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a key outside the folder: %v", err)
	}
}
