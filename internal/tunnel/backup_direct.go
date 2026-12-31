package tunnel

import (
	"errors"
	"fmt"
	"net/url"
)

/*
Direct uploads: a dump whose copy goes to an S3 destination is sent from the
database's server straight to the bucket, when the server can reach it.

The control plane keeps the bucket's key. It starts a multipart upload, and
signs one short-lived link per part for the agent, each bound to the part's
number, its size and its MD5, so a link uploads that part and nothing else.
The agent never holds a credential that could read, list or delete anything
in the bucket. When the server cannot reach the bucket, or anything in the
upload fails, the agent says why and streams the file up the tunnel instead,
as it always has, and the control plane uploads it.

	agent                                  argus-control
	'u' begin {bytes, sha256, kind}   ──▶  names the file, starts the upload
	                                  ◀──  'u' begin {ok, endpoint, partSize}
	(asks the endpoint: can this server reach it?)
	'u' part {n, size, md5}           ──▶  signs a PUT for part n
	                                  ◀──  'u' part {url}
	(PUT the part to the bucket)
	…
	'u' done {parts: n, etag}         ──▶  completes the upload, checks its size
	                                  ◀──  'u' done {ok, key}
	'z' result

or, at any point after begin, 'u' abort {error} ──▶ the upload is abandoned
and the file follows as 'd' frames.

A job that reads a backup kept in a bucket (a restore, a test restore, a
verify, a hash) fetches it the same way, on one signed link to the one file:

	argus-control                          agent
	'u' get {url, bytes}              ──▶  downloads it, resuming where a
	                                       dropped connection left off
	                                  ◀──  'u' get {ok}, or {error, bytes}:
	                                       the first bytes it did get

after which the control plane sends the rest as 'd' frames, then 'e', as it
sends the whole file to an agent whose Answer does not say Direct. Whichever
way it came, the job checks the file's SHA-256 before it opens it.

GrantBackup.Direct says the control plane will answer 'u' frames. An agent
that predates them ignores it and streams the file up; a control plane that
predates them never sets it.
*/

// FrameBackupUpload carries a BackupUpload, in either direction.
const FrameBackupUpload byte = 'u'

// Direct upload ops.
const (
	UploadBegin = "begin"
	UploadPart  = "part"
	UploadDone  = "done"
	UploadAbort = "abort"
	// DownloadGet offers a link to the file a job reads.
	DownloadGet = "get"
)

// Part sizes for a direct upload. S3 takes at most 10,000 parts, each at
// least 5 MiB but the last; a part is read from the file twice (its MD5,
// then the upload) and never held in memory.
const (
	UploadPartMin   = 16 << 20
	UploadMaxParts  = 10000
	UploadPartLimit = 5 << 30
)

// UploadPartSize is the part size for a file of n bytes: UploadPartMin, or
// larger whole MiBs when the file would need more than UploadMaxParts.
func UploadPartSize(n int64) int64 {
	size := int64(UploadPartMin)
	if need := (n + UploadMaxParts - 1) / UploadMaxParts; need > size {
		size = (need + 1<<20 - 1) &^ (1<<20 - 1)
	}
	return size
}

// BackupUpload is one message of a direct upload.
type BackupUpload struct {
	Op string `json:"op"`
	// begin, from the agent: what will be uploaded. get: the file's size,
	// and in a refusal how much of it arrived.
	Bytes  int64  `json:"bytes,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
	Kind   string `json:"kind,omitempty"`
	// Answers from the control plane: OK, or Error saying why not.
	OK    bool   `json:"ok,omitempty"`
	Error string `json:"error,omitempty"`
	// begin, from the control plane: the origin (https://host[:port]) the
	// links point at, which the agent asks first, and the part size.
	Endpoint string `json:"endpoint,omitempty"`
	PartSize int64  `json:"partSize,omitempty"`
	// part: the part's number (from 1), its size and MD5 (base64), as the
	// agent asks; URL is the signed link, Header what must be sent with it.
	N      int               `json:"n,omitempty"`
	Size   int64             `json:"size,omitempty"`
	MD5    string            `json:"md5,omitempty"`
	URL    string            `json:"url,omitempty"`
	Header map[string]string `json:"header,omitempty"`
	// done, from the agent: each part's ETag; from the control plane, the
	// key the file was stored under.
	Parts []UploadedPart `json:"parts,omitempty"`
	Key   string         `json:"key,omitempty"`
}

// UploadedPart is a part the bucket took.
type UploadedPart struct {
	N    int    `json:"n"`
	ETag string `json:"etag"`
}

// ValidPartRequest checks a part the agent asks a link for against the
// upload begun: its number is in range and its size is what the file's
// layout says it must be, so a link is never signed for more than the file.
func ValidPartRequest(begun BackupUpload, req BackupUpload) error {
	if begun.PartSize <= 0 || begun.Bytes <= 0 {
		return errors.New("no upload was begun")
	}
	parts := int((begun.Bytes + begun.PartSize - 1) / begun.PartSize)
	if req.N < 1 || req.N > parts {
		return fmt.Errorf("part %d is not one of the file's %d parts", req.N, parts)
	}
	want := begun.PartSize
	if req.N == parts {
		want = begun.Bytes - int64(parts-1)*begun.PartSize
	}
	if req.Size != want {
		return fmt.Errorf("part %d is %d bytes, not %d", req.N, req.Size, want)
	}
	if len(req.MD5) != 24 {
		return errors.New("a part needs its MD5")
	}
	return nil
}

// UploadEndpoint is the origin (scheme://host[:port]) a signed link points
// at: what the agent asks first to find out whether it can reach the bucket.
func UploadEndpoint(link string) (string, error) {
	u, err := url.Parse(link)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", errors.New("the bucket's link is not an http or https address")
	}
	return u.Scheme + "://" + u.Host, nil
}
