package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/cloudsoda/go-smb2"
)

// SMBConfig is a Windows file share, a Samba server or a NAS (a Synology's
// shared folder is one): host and share, the folder in it, and the account
// that signs in.
type SMBConfig struct {
	Host     string
	Port     int
	Share    string
	Folder   string
	User     string
	Password string
	Domain   string
}

// SMB keeps files on an SMB share under one folder.
//
// Each call signs in, does its one thing and signs out. A backup is written
// once and read rarely, so a connection kept open between them would only
// be one more thing to go stale. Every session asks for message signing, so
// nothing on the way can change what is written or read; what is written is
// already encrypted (.argusdump), so the share never sees the data either.
type SMB struct {
	cfg SMBConfig
}

// smbTimeout bounds signing in. A transfer is bounded by its context.
const smbTimeout = 20 * time.Second

// NewSMB checks cfg and builds the share's client; nothing is dialled.
func NewSMB(cfg SMBConfig) (*SMB, error) {
	cfg.Host = strings.TrimSpace(cfg.Host)
	cfg.Share = strings.Trim(strings.TrimSpace(cfg.Share), `/\`)
	cfg.Folder = cleanFolder(cfg.Folder)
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
	return &SMB{cfg: cfg}, nil
}

// cleanFolder is a folder in the share with forward slashes and no leading
// or trailing one: "" is the share's top.
func cleanFolder(f string) string {
	f = strings.ReplaceAll(strings.TrimSpace(f), `\`, "/")
	f = strings.Trim(path.Clean("/"+f), "/")
	return f
}

// Name is the share as a person would type it: \\host\share\folder.
func (s *SMB) Name() string {
	n := `\\` + s.cfg.Host + `\` + s.cfg.Share
	if s.cfg.Folder != "" {
		n += `\` + strings.ReplaceAll(s.cfg.Folder, "/", `\`)
	}
	return n
}

// with signs in, mounts the share, runs fn and signs out.
func (s *SMB) with(ctx context.Context, fn func(sh *smb2.Share) error) error {
	dctx, cancel := context.WithTimeout(ctx, smbTimeout)
	defer cancel()
	d := &smb2.Dialer{
		Negotiator: smb2.Negotiator{RequireMessageSigning: true},
		Initiator:  &smb2.NTLMInitiator{User: s.cfg.User, Password: s.cfg.Password, Domain: s.cfg.Domain},
	}
	addr := net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.cfg.Port))
	sess, err := d.Dial(dctx, addr)
	if err != nil {
		return smbError("signing in to "+addr, err)
	}
	defer func() { _ = sess.Logoff() }()
	sh, err := sess.WithContext(ctx).Mount(s.cfg.Share)
	if err != nil {
		return smbError(`opening the share \\`+s.cfg.Host+`\`+s.cfg.Share, err)
	}
	defer func() { _ = sh.Umount() }()
	return fn(sh.WithContext(ctx))
}

// smbError says what failed without the library's wrapping, which repeats
// itself.
func smbError(what string, err error) error {
	return fmt.Errorf("%s: %w", what, err)
}

// path is key's place in the share. Keys use forward slashes, as on a
// bucket; the library takes either.
func (s *SMB) path(key string) (string, error) {
	key = strings.TrimLeft(key, "/")
	if key == "" || strings.Contains(key, "..") || strings.Contains(key, `\`) {
		return "", fmt.Errorf("%q is not a key Argus writes", key)
	}
	if s.cfg.Folder == "" {
		return key, nil
	}
	return s.cfg.Folder + "/" + key, nil
}

// PutKey copies the file at src to key. It writes to a temporary name and
// renames, so a reader never sees half a file and a failed copy leaves no
// file under the key.
func (s *SMB) PutKey(ctx context.Context, src, key string) (string, error) {
	dst, err := s.path(key)
	if err != nil {
		return "", err
	}
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	err = s.with(ctx, func(sh *smb2.Share) error {
		if dir := path.Dir(dst); dir != "." {
			if err := sh.MkdirAll(dir, 0o700); err != nil {
				return smbError("making the folder "+dir, err)
			}
		}
		tmp := dst + ".partial"
		f, err := sh.Create(tmp)
		if err != nil {
			return smbError("writing "+tmp, err)
		}
		if _, err := io.Copy(f, in); err != nil {
			_ = f.Close()
			_ = sh.Remove(tmp)
			return smbError("writing "+tmp, err)
		}
		if err := f.Close(); err != nil {
			_ = sh.Remove(tmp)
			return smbError("writing "+tmp, err)
		}
		_ = sh.Remove(dst)
		if err := sh.Rename(tmp, dst); err != nil {
			_ = sh.Remove(tmp)
			return smbError("naming "+dst, err)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return key, nil
}

// smbReader is a file open on a share that signs out when it is closed.
type smbReader struct {
	f    *smb2.File
	done func()
}

func (r *smbReader) Read(p []byte) (int, error) { return r.f.Read(p) }
func (r *smbReader) Close() error {
	err := r.f.Close()
	r.done()
	return err
}

// Get opens key for reading. The session stays open until it is closed.
func (s *SMB) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	p, err := s.path(key)
	if err != nil {
		return nil, err
	}
	opened := make(chan error, 1)
	var rd *smbReader
	release := make(chan struct{})
	go func() {
		err := s.with(ctx, func(sh *smb2.Share) error {
			f, err := sh.Open(p)
			if err != nil {
				return err
			}
			rd = &smbReader{f: f, done: func() { close(release) }}
			opened <- nil
			<-release
			return nil
		})
		if err != nil {
			opened <- err
		}
	}()
	if err := <-opened; err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%s: %w", p, os.ErrNotExist)
		}
		return nil, err
	}
	return rd, nil
}

// Delete removes key. A missing file is not an error.
func (s *SMB) Delete(ctx context.Context, key string) error {
	p, err := s.path(key)
	if err != nil {
		return err
	}
	return s.with(ctx, func(sh *smb2.Share) error {
		if err := sh.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return smbError("removing "+p, err)
		}
		return nil
	})
}

// Check proves the share takes a file and gives it back as written: signing
// in, the share, the folder, writing, reading and removing are each a
// separate answer.
func (s *SMB) Check(ctx context.Context) error {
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
	if _, err := s.PutKey(ctx, tmp.Name(), CheckKey); err != nil {
		return err
	}
	rc, err := s.Get(ctx, CheckKey)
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
	if err := s.Delete(ctx, CheckKey); err != nil {
		return fmt.Errorf("the check file was written and read, but could not be removed (backups past their retention would stay): %w", err)
	}
	return nil
}
