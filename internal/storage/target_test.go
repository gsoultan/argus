package storage

import (
	"bytes"
	"crypto/rand"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// smbFromEnv is the share ARGUS_TEST_SMB names, as
// smb://user:password@host:port/share/folder; the test skips without it.
func smbFromEnv(t *testing.T) *SMB {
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
	s, err := NewSMB(SMBConfig{Host: u.Hostname(), Port: port, Share: share, Folder: folder,
		User: u.User.Username(), Password: pw})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// s3FromEnv is the bucket ARGUS_TEST_S3 names, as
// http://key:secret@host:port/bucket.
func s3FromEnv(t *testing.T) *Client {
	t.Helper()
	c, err := New(s3ConfigFromEnv(t), nil)
	if err != nil || c == nil {
		t.Fatalf("client: %v", err)
	}
	return c
}

func s3ConfigFromEnv(t *testing.T) Config {
	t.Helper()
	raw := os.Getenv("ARGUS_TEST_S3")
	if raw == "" {
		t.Skip("ARGUS_TEST_S3 is not set (http://key:secret@host:port/bucket)")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := u.User.Password()
	return Config{Endpoint: u.Host, AccessKey: u.User.Username(), SecretKey: pw,
		Bucket: strings.Trim(u.Path, "/"), UseSSL: u.Scheme == "https"}
}

// exerciseTarget is what a backup destination must do: take a file of
// several megabytes under a nested key, give it back byte for byte, delete
// it, and then say it is gone rather than hand back something else.
func exerciseTarget(t *testing.T, tg Target) {
	t.Helper()
	ctx := t.Context()
	if err := tg.Check(ctx); err != nil {
		t.Fatalf("check: %v", err)
	}
	want := make([]byte, 5<<20+123)
	_, _ = rand.Read(want)
	src := filepath.Join(t.TempDir(), "x.argusdump")
	if err := os.WriteFile(src, want, 0o600); err != nil {
		t.Fatal(err)
	}
	key := "backups/db-1/" + strconv.Itoa(int(want[0])) + "-test.argusdump"
	got, err := tg.PutKey(ctx, src, key)
	if err != nil || got != key {
		t.Fatalf("put: %q %v", got, err)
	}
	rc, err := tg.Get(ctx, key)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	back, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(back, want) {
		t.Fatalf("read back %d bytes (want %d): %v", len(back), len(want), err)
	}
	if err := tg.Delete(ctx, key); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := tg.Delete(ctx, key); err != nil {
		t.Fatalf("deleting a missing file is not an error: %v", err)
	}
	if rc, err := tg.Get(ctx, key); err == nil {
		b, rerr := io.ReadAll(rc)
		_ = rc.Close()
		if rerr == nil {
			t.Fatalf("a deleted file was read back: %d bytes", len(b))
		}
	}
}

func TestSMBTargetKeepsAFile(t *testing.T) {
	exerciseTarget(t, smbFromEnv(t))
}

func TestBucketFolderKeepsAFile(t *testing.T) {
	c := s3FromEnv(t)
	f := InFolder(c, "/argus/backups/")
	t.Cleanup(f.Release)
	exerciseTarget(t, f)
	if got := f.Name(); !strings.HasSuffix(got, "/argus/backups") {
		t.Fatalf("name %q", got)
	}
}
