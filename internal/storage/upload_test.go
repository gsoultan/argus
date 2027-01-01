package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// exerciseUpload is what writing a file as it arrives must do: nothing
// under the key until Commit, then all of it; and nothing at all after an
// Abort, or after another program discards what this one left.
func exerciseUpload(t *testing.T, s interface {
	Uploader
	keeper
}, size int) {
	t.Helper()
	ctx := t.Context()
	want := make([]byte, size)
	_, _ = rand.Read(want)
	start := func(key string, n int64) Upload {
		t.Helper()
		u, err := s.StartUpload(ctx, key, UploadOptions{Size: n})
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		for p := want; len(p) > 0; {
			k := min(len(p), 128<<10)
			if _, err := u.Write(p[:k]); err != nil {
				t.Fatalf("write: %v", err)
			}
			p = p[k:]
		}
		return u
	}
	missing := func(when, key string) {
		t.Helper()
		rc, err := s.Get(ctx, key)
		if err == nil {
			_, err = io.ReadAll(rc)
			_ = rc.Close()
		}
		if !IsNotFound(err) {
			t.Fatalf("%s: the key answers %v", when, err)
		}
	}
	for _, n := range []int64{int64(size), 0} { // known beforehand, and not
		u := start("up/one.argusdump", n)
		missing("before Commit", u.Key())
		if err := u.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}
		rc, err := s.Get(ctx, u.Key())
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("read back %d bytes of %d, or others: %v", len(got), len(want), err)
		}
		if err := u.Abort(); err != nil {
			t.Fatalf("abort after commit: %v", err)
		}
		missing("after Abort", u.Key())
	}
	u := start("up/two.argusdump", 0)
	if err := u.Abort(); err != nil {
		t.Fatal(err)
	}
	if _, ok := any(s).(*SMB); ok {
		return // a share keeps a file while its writer is there; smbshare tests Discard
	}
	u = start("up/three.argusdump", 0)
	for range 2 { // again is not an error
		if err := s.DiscardUpload(ctx, u.Key(), u.Ref()); err != nil {
			t.Fatalf("discard: %v", err)
		}
	}
	missing("after a discard", u.Key())
}

type keeper interface {
	Get(ctx context.Context, key string) (io.ReadCloser, error)
}

func TestUploadsToADirectory(t *testing.T) {
	root := t.TempDir()
	d, err := NewDir(root)
	if err != nil {
		t.Fatal(err)
	}
	exerciseUpload(t, d, 1<<20+5)
	exerciseUpload(t, ForTenant(&Layered{Primary: d}, "acme"), 1<<20+5)
	left := 0
	es, _ := os.ReadDir(root + "/up")
	left += len(es)
	es, _ = os.ReadDir(root + "/tenants/acme/up")
	if left += len(es); left != 0 {
		t.Fatalf("%d files left", left)
	}
}

func TestUploadsToAShare(t *testing.T) { exerciseUpload(t, smbFromEnv(t), 3<<20+5) }

func TestUploadsToABucket(t *testing.T) {
	f := InFolder(s3FromEnv(t), "argus-upload")
	t.Cleanup(f.Release)
	exerciseUpload(t, f, partMin+12345)
}

func TestUploadsToAzure(t *testing.T) {
	a := azurite(t)
	if err := a.EnsureBucket(t.Context()); err != nil {
		t.Fatal(err)
	}
	exerciseUpload(t, a, partMin+12345)
}

// A bucket that fails a while is waited for, a refusal is not, and the
// answer to the last request can be lost.
func TestAnUploadOutlivesAFailingBucket(t *testing.T) {
	c := s3FromEnv(t)
	defer c.CloseIdleConnections()
	a, b := partRetryMin, partRetryMax
	partRetryMin, partRetryMax = time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { partRetryMin, partRetryMax = a, b })
	real, _ := url.Parse(c.mc.EndpointURL().String())
	var failParts, refuseParts, loseDone atomic.Int64
	proxy := &httputil.ReverseProxy{Director: func(r *http.Request) { r.URL.Scheme, r.URL.Host = real.Scheme, real.Host },
		ModifyResponse: func(r *http.Response) error {
			if q := r.Request.URL.Query(); r.Request.Method == http.MethodPost && q.Has("uploadId") && loseDone.Add(-1) >= 0 {
				_ = r.Body.Close()
				r.StatusCode, r.Body, r.ContentLength = http.StatusServiceUnavailable, io.NopCloser(strings.NewReader("")), 0
				r.Header.Set("Content-Length", "0")
			}
			return nil
		}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Query().Has("partNumber") {
			switch {
			case refuseParts.Load() > 0:
				w.WriteHeader(http.StatusForbidden)
				return
			case failParts.Add(-1) >= 0:
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	defer srv.Close()
	defer http.DefaultClient.CloseIdleConnections()
	cfg := s3ConfigFromEnv(t)
	cfg.Endpoint = strings.TrimPrefix(srv.URL, "http://")
	via, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer via.CloseIdleConnections()
	body := []byte("a small file")
	put := func(patience time.Duration) (Upload, error) {
		u, err := via.StartUpload(t.Context(), "flaky", UploadOptions{Patience: patience})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = u.Write(body)
		return u, u.Commit()
	}
	failParts.Store(3)
	loseDone.Store(1)
	u, err := put(time.Minute)
	if err != nil {
		t.Fatalf("a bucket that came back: %v", err)
	}
	rc, err := c.Get(t.Context(), "flaky")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("read back %q %v", got, err)
	}
	_ = u.Abort()
	refuseParts.Store(1)
	began := time.Now()
	u, err = put(time.Minute)
	if err == nil || time.Since(began) > 20*time.Second {
		t.Fatalf("a bucket that refuses: %v after %s", err, time.Since(began))
	}
	_ = u.Abort()
}

// Every part but the last is one size, and a file of any size a backup
// reaches fits in the parts there are.
func TestPartSize(t *testing.T) {
	for _, n := range []int64{0, 1, partMin, 1 << 40, 5 << 40} {
		p := int64(partSize(n))
		if p < partMin || p%(1<<20) != 0 || (n > 0 && p*partMost < n) {
			t.Errorf("%d bytes: parts of %d", n, p)
		}
	}
}
