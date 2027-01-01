// Package smbshare keeps files on an SMB share: a Windows file share, a Samba
// server or a NAS. It signs in, writes a file as it arrives, reads one back,
// and outlives a connection that drops in the middle of either.
package smbshare

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"time"

	"github.com/cloudsoda/go-smb2"
)

// Config is a Windows file share, a Samba server or a NAS (a Synology's
// shared folder is one): host and share, the folder in it, and the account
// that signs in.
type Config struct {
	Host     string
	Port     int
	Share    string
	Folder   string
	User     string
	Password string
	Domain   string
}

// Share keeps files on an SMB share under one folder.
//
// Each call signs in, does its one thing and signs out. A backup is written
// once and read rarely, so a connection kept open between them would only
// be one more thing to go stale. Every session asks for message signing, so
// nothing on the way can change what is written or read; what is written is
// already encrypted (.argusdump), so the share never sees the data either.
type Share struct {
	cfg Config
	// signIn signs in for an account whose password is not here
	// (signin.go); nil signs in with cfg's.
	signIn func(ctx context.Context) SignIn
}

// smbTimeout bounds signing in. A transfer is bounded by its context.
const smbTimeout = 20 * time.Second

// New checks cfg and builds the share's client; nothing is dialled.
func New(cfg Config) (*Share, error) {
	cfg.Host = strings.TrimSpace(cfg.Host)
	cfg.Share = strings.Trim(strings.TrimSpace(cfg.Share), `/\`)
	cfg.Folder = CleanFolder(cfg.Folder)
	if cfg.Port == 0 {
		cfg.Port = 445
	}
	switch {
	case cfg.Host == "":
		return nil, errors.New("an SMB share needs the server's name or address")
	case strings.ContainsAny(cfg.Host, `/\ `):
		return nil, fmt.Errorf("%q is not a server name; give the share separately", cfg.Host)
	case cfg.Share == "" || strings.ContainsAny(cfg.Share, `/\`):
		return nil, errors.New("an SMB share needs the share's name, such as backups")
	case cfg.Port < 1 || cfg.Port > 65535:
		return nil, fmt.Errorf("port %d is not a port", cfg.Port)
	case cfg.User == "":
		return nil, errors.New("an SMB share needs the account that signs in")
	}
	if strings.Contains(cfg.Folder, "..") {
		return nil, errors.New("the folder cannot go up out of the share")
	}
	return &Share{cfg: cfg}, nil
}

// CleanFolder is a folder in the share with forward slashes and no leading
// or trailing one: "" is the share's top.
func CleanFolder(f string) string {
	f = strings.ReplaceAll(strings.TrimSpace(f), `\`, "/")
	f = strings.Trim(path.Clean("/"+f), "/")
	return f
}

// Name is the share as a person would type it: \\host\share\folder.
func (s *Share) Name() string {
	n := `\\` + s.cfg.Host + `\` + s.cfg.Share
	if s.cfg.Folder != "" {
		n += `\` + strings.ReplaceAll(s.cfg.Folder, "/", `\`)
	}
	return n
}

// smbError says what failed without the library's wrapping, which repeats
// itself.
func smbError(what string, err error) error {
	return fmt.Errorf("%s: %w", what, err)
}

// Place is where the share is.
func (s *Share) Place() (host string, port int, share string) {
	return s.cfg.Host, s.cfg.Port, s.cfg.Share
}

// Account is who signs in to it.
func (s *Share) Account() string { return s.cfg.User }

// Path is key's place in the share, from its top.
func (s *Share) Path(key string) (string, error) { return s.path(key) }

// Size is how large the file under key is.
func (s *Share) Size(ctx context.Context, key string) (int64, error) {
	p, err := s.path(key)
	if err != nil {
		return 0, err
	}
	l := &link{s: s, ctx: ctx}
	defer l.close()
	var n int64
	err = l.do(func(sh *smb2.Share, _ *smb2.File) error {
		st, err := sh.Stat(p)
		if err == nil {
			n = st.Size()
		}
		return err
	})
	return n, err
}

// path is key's place in the share. Keys use forward slashes, as on a
// bucket; the library takes either.
func (s *Share) path(key string) (string, error) {
	key = strings.TrimLeft(key, "/")
	if key == "" || strings.Contains(key, "..") || strings.Contains(key, `\`) {
		return "", fmt.Errorf("%q is not a key Argus writes", key)
	}
	if s.cfg.Folder == "" {
		return key, nil
	}
	return s.cfg.Folder + "/" + key, nil
}

// PutKey copies the file at src to key, replacing what was there. A reader
// never sees half a file, and a failed copy leaves no file under the key.
func (s *Share) PutKey(ctx context.Context, src, key string) (string, error) {
	return s.put(ctx, src, key, Options{Patience: Patience})
}

func (s *Share) put(ctx context.Context, src, key string, opt Options) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	opt.Replace = true
	u, err := s.Start(ctx, key, opt)
	if err != nil {
		return "", err
	}
	if _, err = io.Copy(u, in); err == nil {
		err = u.Commit()
	}
	if err != nil {
		_ = u.Abort()
		return "", err
	}
	return key, nil
}

// Delete removes key. A missing file is not an error.
func (s *Share) Delete(ctx context.Context, key string) error {
	p, err := s.path(key)
	if err != nil {
		return err
	}
	return s.remove(ctx, p, 0)
}

func (s *Share) remove(ctx context.Context, p string, patience time.Duration) error {
	l := &link{s: s, ctx: ctx, patience: patience}
	defer l.close()
	return l.do(func(sh *smb2.Share, _ *smb2.File) error {
		if err := sh.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return smbError("removing "+p, err)
		}
		return nil
	})
}

// Check proves the share takes a file and gives it back as written: signing
// in, the share, the folder, writing, reading and removing are each a
// separate answer. It tries once, so a wrong address is said at once.
func (s *Share) Check(ctx context.Context, key string) error {
	const body = "argus connection check\n"
	tmp, err := os.CreateTemp("", "argus-smb-check-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(body); err != nil {
		_ = tmp.Close()
		return err
	}
	_ = tmp.Close()
	if _, err := s.put(ctx, tmp.Name(), key, Options{}); err != nil {
		return err
	}
	rc, err := s.Get(ctx, key)
	if err != nil {
		return fmt.Errorf("the check file was written but could not be read back: %w", err)
	}
	got, err := io.ReadAll(io.LimitReader(rc, 1<<10))
	_ = rc.Close()
	if err != nil {
		return fmt.Errorf("the check file was written but could not be read back: %w", err)
	}
	if string(got) != body {
		return errors.New("the check file read back differs from what was written")
	}
	if err := s.Delete(ctx, key); err != nil {
		return fmt.Errorf("the check file was written and read, but could not be removed (backups past their retention would stay): %w", err)
	}
	return nil
}
