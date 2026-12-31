package agent

import (
	"context"
	"crypto/md5" //nolint:gosec // S3's Content-MD5: a transfer check the bucket makes, not a security control.
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

// A backup's copy sent from this server straight to its bucket. The
// conversation with the control plane is in tunnel/backup_direct.go: it
// signs a link per part and keeps the bucket's key, so nothing here can
// read, list or delete what the bucket holds.

const (
	// directReach is how long the bucket has to answer at all: a server
	// with no way there should fall back quickly, not hold the backup up.
	directReach = 15 * time.Second
	// directAnswer is how long the control plane has to answer; completing
	// an upload of thousands of parts can take the bucket minutes.
	directAnswer = 10 * time.Minute
	// directPart bounds one try at one part, however slow the line.
	directPart  = 30 * time.Minute
	directTries = 4
)

// directWait is the pause before another try at a part.
var directWait = 2 * time.Second

func directClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 2 * time.Minute,
			MaxIdleConnsPerHost:   1,
		},
		// A signed link is for the one address it names.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// uploadDirect sends the written backup to its bucket. false is that it did
// not get there, which the control plane has been told, with why: the
// caller streams the file up the tunnel instead.
func (j *backupJob) uploadDirect(ctx context.Context, res tunnel.BackupResult) bool {
	begun, err := j.askUpload(ctx, tunnel.BackupUpload{Op: tunnel.UploadBegin, Bytes: res.Bytes, SHA256: res.SHA256, Kind: res.Kind})
	if err == nil {
		err = j.sendParts(ctx, res, begun)
	}
	if err == nil {
		return true
	}
	j.log.Warn("tunnel: a backup did not go straight to its bucket", "backup", j.b.BackupID, "error", err)
	_ = j.send(tunnel.FrameBackupUpload, tunnel.EncodeBackupMessage(tunnel.BackupUpload{Op: tunnel.UploadAbort, Error: err.Error()}))
	return false
}

// askUpload sends m and waits for the control plane's answer to it.
func (j *backupJob) askUpload(ctx context.Context, m tunnel.BackupUpload) (tunnel.BackupUpload, error) {
	if err := j.send(tunnel.FrameBackupUpload, tunnel.EncodeBackupMessage(m)); err != nil {
		return m, fmt.Errorf("the control plane stopped answering: %w", err)
	}
	t := time.NewTimer(directAnswer)
	defer t.Stop()
	select {
	case ans := <-j.upl:
		switch {
		case ans.Op != m.Op || ans.N != m.N:
			return ans, errors.New("the control plane answered another question")
		case !ans.OK:
			return ans, errors.New(ans.Error)
		}
		return ans, nil
	case <-t.C:
		return m, errors.New("the control plane did not answer in time")
	case <-ctx.Done():
		return m, errors.New("cancelled")
	}
}

func (j *backupJob) sendParts(ctx context.Context, res tunnel.BackupResult, begun tunnel.BackupUpload) error {
	if begun.PartSize <= 0 {
		return errors.New("the control plane gave no part size")
	}
	origin, err := url.Parse(begun.Endpoint)
	if err != nil || origin.Host == "" {
		return errors.New("the control plane gave no bucket address")
	}
	hc := directClient()
	defer hc.CloseIdleConnections()
	j.progress("uploading", "straight to "+origin.Host+": checking that this server can reach it", 0)
	if err := reachBucket(ctx, hc, begun.Endpoint); err != nil {
		return fmt.Errorf("this server cannot reach %s: %w", origin.Host, err)
	}

	f, err := os.Open(res.LocalPath)
	if err != nil {
		return err
	}
	defer f.Close()
	var parts []tunnel.UploadedPart
	for off := int64(0); off < res.Bytes; off += begun.PartSize {
		n, size := len(parts)+1, min(begun.PartSize, res.Bytes-off)
		sum := md5.New() //nolint:gosec // see the import
		if _, err := io.Copy(sum, io.NewSectionReader(f, off, size)); err != nil {
			return err
		}
		link, err := j.askUpload(ctx, tunnel.BackupUpload{Op: tunnel.UploadPart, N: n, Size: size,
			MD5: base64.StdEncoding.EncodeToString(sum.Sum(nil))})
		if err != nil {
			return err
		}
		if at, err := tunnel.UploadEndpoint(link.URL); err != nil || at != begun.Endpoint {
			return errors.New("a part's link is not for the bucket the upload began with")
		}
		etag, err := putPart(ctx, hc, link, f, off, size)
		if err != nil {
			return fmt.Errorf("sending part %d to %s: %w", n, origin.Host, err)
		}
		parts = append(parts, tunnel.UploadedPart{N: n, ETag: etag})
		j.progress("uploading", fmt.Sprintf("straight to %s: %s of %s", origin.Host, humanBytes(off+size), humanBytes(res.Bytes)), off+size)
	}
	_, err = j.askUpload(ctx, tunnel.BackupUpload{Op: tunnel.UploadDone, Parts: parts})
	return err
}

// reachBucket asks the bucket's address for anything: any answer, a refusal
// included, says there is a way there.
func reachBucket(ctx context.Context, hc *http.Client, origin string) error {
	ctx, cancel := context.WithTimeout(ctx, directReach)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, origin+"/", nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return withoutLink(err)
	}
	_ = resp.Body.Close()
	return nil
}

// putPart sends one part, trying again when the line or the bucket fails
// in a way another try can mend.
func putPart(ctx context.Context, hc *http.Client, link tunnel.BackupUpload, f io.ReaderAt, off, size int64) (string, error) {
	var last error
	for try := range directTries {
		if try > 0 {
			select {
			case <-time.After(directWait << (try - 1)):
			case <-ctx.Done():
				return "", errors.New("cancelled")
			}
		}
		etag, again, err := putOnce(ctx, hc, link, io.NewSectionReader(f, off, size), size)
		if err == nil {
			return etag, nil
		}
		if last = err; !again || ctx.Err() != nil {
			break
		}
	}
	return "", last
}

func putOnce(ctx context.Context, hc *http.Client, link tunnel.BackupUpload, body io.Reader, size int64) (etag string, again bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, directPart)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, link.URL, io.NopCloser(body))
	if err != nil {
		return "", false, errors.New("the part's link could not be read")
	}
	req.ContentLength = size
	for k, v := range link.Header {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", true, withoutLink(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	if resp.StatusCode != http.StatusOK {
		return "", resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout,
			fmt.Errorf("the bucket answered %d%s", resp.StatusCode, s3Code(b))
	}
	if etag = strings.Trim(resp.Header.Get("ETag"), `"`); etag == "" {
		return "", false, errors.New("the bucket did not name the part it took")
	}
	return etag, false, nil
}

var s3CodeRe = regexp.MustCompile(`<Code>([A-Za-z0-9]{1,64})</Code>`)

// s3Code is the error code in a bucket's answer, and nothing else of it:
// the rest can repeat the signed request.
func s3Code(body []byte) string {
	if m := s3CodeRe.FindSubmatch(body); m != nil {
		return " " + string(m[1])
	}
	return ""
}

// withoutLink is err without the address net/http puts in front of it: a
// signed link is a credential until it expires, and this ends up in logs
// and in the backup's note.
func withoutLink(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return ue.Err
	}
	return err
}
