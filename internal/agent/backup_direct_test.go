package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// shipTo ships body with the control plane played: every part's link is
// origin plus a signature. It returns the outcome, what came up the tunnel
// and the reason the agent gave for not going direct.
func shipTo(t *testing.T, origin string, body []byte, partSize int64) (res tunnel.BackupResult, up []byte, why string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "b.argusdump")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	plane, ag := net.Pipe()
	j := &backupJob{log: slog.New(slog.DiscardHandler), stream: ag, started: time.Now(), upl: make(chan tunnel.BackupUpload, 1),
		b: tunnel.GrantBackup{Job: tunnel.BackupJobDump, BackupID: "b", Destination: tunnel.BackupDestControl, Direct: true}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fr := tunnel.NewFrameReader(plane)
		for {
			typ, p, err := fr.Next()
			if err != nil {
				return
			}
			if typ == tunnel.FrameBackupData {
				up = append(up, p...)
			}
			if typ != tunnel.FrameBackupUpload {
				continue
			}
			var m tunnel.BackupUpload
			_ = json.Unmarshal(p, &m)
			switch m.Op {
			case tunnel.UploadAbort:
				why = m.Error
				continue
			case tunnel.UploadBegin:
				m = tunnel.BackupUpload{Op: m.Op, OK: true, Endpoint: origin, PartSize: partSize}
			case tunnel.UploadPart:
				m = tunnel.BackupUpload{Op: m.Op, N: m.N, OK: true, URL: origin + "/k?X-Amz-Signature=SECRET"}
			default:
				m.OK = true
			}
			j.upl <- m
		}
	}()
	res = j.ship(t.Context(), tunnel.BackupResult{OK: true, Bytes: int64(len(body)), LocalPath: path})
	_ = ag.Close()
	<-done
	if _, err := os.Stat(path); err == nil {
		t.Error("the file was left on the server")
	}
	return res, up, why
}

func fastRetries(t *testing.T) {
	was := directWait
	directWait = time.Millisecond
	t.Cleanup(func() { directWait = was })
}

// A bucket that stumbles is asked again; nothing goes up the tunnel.
func TestDirectUploadTriesAPartAgain(t *testing.T) {
	fastRetries(t)
	var got bytes.Buffer
	var puts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusForbidden) // an answer is a way there
			return
		}
		b, _ := io.ReadAll(r.Body)
		if puts.Add(1) == 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		got.Write(b)
		w.Header().Set("ETag", `"e"`)
	}))
	defer srv.Close()
	body := bytes.Repeat([]byte("0123456789"), 3)
	res, up, why := shipTo(t, srv.URL, body, 12)
	if !res.OK || why != "" || len(up) != 0 || puts.Load() != 4 || !bytes.Equal(got.Bytes(), body) {
		t.Fatalf("%+v, why %q, %d up, %d puts, got %q", res, why, len(up), puts.Load(), got.Bytes())
	}
}

// A server with no way to the bucket sends the whole file up the tunnel,
// and says why without repeating a link, which is a credential.
func TestDirectUploadFallsBackWhenTheBucketIsOutOfReach(t *testing.T) {
	fastRetries(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + l.Addr().String()
	_ = l.Close()
	dropping := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			panic(http.ErrAbortHandler)
		}
	}))
	defer dropping.Close()
	for name, origin := range map[string]string{"nothing listens": closed, "parts are dropped": dropping.URL} {
		t.Run(name, func(t *testing.T) {
			body := []byte("the archive")
			res, up, why := shipTo(t, origin, body, 4)
			if !res.OK || !bytes.Equal(up, body) {
				t.Fatalf("%+v, up %q", res, up)
			}
			if why == "" || strings.Contains(why, "SECRET") || !strings.Contains(why, strings.TrimPrefix(origin, "http://")) {
				t.Fatalf("why: %q", why)
			}
		})
	}
}

// Cancelled in the middle of a part, a backup ends; it does not start over
// through the control plane.
func TestDirectUploadStopsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	plane, ag := net.Pipe()
	defer ag.Close()
	go func() { _, _ = io.Copy(io.Discard, plane) }()
	j := &backupJob{log: slog.New(slog.DiscardHandler), stream: ag, upl: make(chan tunnel.BackupUpload, 1),
		b: tunnel.GrantBackup{Destination: tunnel.BackupDestControl, Direct: true}}
	cancel()
	if res := j.ship(ctx, tunnel.BackupResult{OK: true, Bytes: 1, LocalPath: "/nowhere"}); res.OK || res.Error != "cancelled" {
		t.Fatalf("%+v", res)
	}
}

// A download that drops is picked up where it was; one that cannot go on
// says how much came, so the control plane sends only the rest.
func TestDirectFetchPicksUpWhereItDropped(t *testing.T) {
	fastRetries(t)
	body := bytes.Repeat([]byte("0123456789"), 60000) // several chunks
	for _, refuseAt := range []int64{0, 3} {
		var gets atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				return
			}
			n := gets.Add(1)
			if n == refuseAt {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			from := 0
			if h := r.Header.Get("Range"); h != "" {
				_, _ = fmt.Sscanf(h, "bytes=%d-", &from)
				w.WriteHeader(http.StatusPartialContent)
			}
			end := min(from+200000, len(body))
			_, _ = w.Write(body[from:end])
			if end < len(body) {
				panic(http.ErrAbortHandler)
			}
		}))
		data := make(chan []byte, 8)
		var got []byte
		read := make(chan struct{})
		go func() {
			defer close(read)
			for p := range data {
				got = append(got, p...)
			}
		}()
		j := &backupJob{log: slog.New(slog.DiscardHandler)}
		n, err := j.fetch(t.Context(), tunnel.BackupUpload{URL: srv.URL + "/k?X-Amz-Signature=SECRET", Bytes: int64(len(body))}, data)
		close(data)
		<-read
		srv.Close()
		if !bytes.Equal(got, body[:n]) {
			t.Fatalf("refused at %d: %d bytes handed on are not the file's first %d", refuseAt, len(got), n)
		}
		if whole := refuseAt == 0; whole != (err == nil && n == int64(len(body))) || n == 0 {
			t.Fatalf("refused at %d: %d of %d bytes, %v", refuseAt, n, len(body), err)
		}
		if err != nil && strings.Contains(err.Error(), "SECRET") {
			t.Fatalf("the error repeats the link: %v", err)
		}
	}
}
