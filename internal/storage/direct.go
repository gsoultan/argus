package storage

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/minio/minio-go/v7"
)

// Direct is a place someone else can upload a file to in parts and
// fetch it from, through links signed here, without ever holding its key: a bucket.
// A database server sends a backup straight to its destination this way
// (tunnel/backup_direct.go).
type Direct interface {
	// BeginUpload starts a multipart upload of key.
	BeginUpload(ctx context.Context, key string) (uploadID string, err error)
	// PartLink signs a PUT of part n of the upload, size bytes whose MD5 is
	// md5 (base64): the bucket refuses any other bytes under it.
	PartLink(ctx context.Context, key, uploadID string, n int, md5 string, ttl time.Duration) (*url.URL, http.Header, error)
	// CompleteUpload puts the parts together as key and returns its size.
	CompleteUpload(ctx context.Context, key, uploadID string, parts []UploadedPart) (int64, error)
	// FileLink signs a GET of key, the whole object or a range of it.
	FileLink(ctx context.Context, key string, ttl time.Duration) (*url.URL, error)
	// AbortUpload abandons the upload and what it holds.
	AbortUpload(ctx context.Context, key, uploadID string) error
}

// UploadedPart is a part the bucket took, by number and ETag.
type UploadedPart struct {
	N    int
	ETag string
}

var (
	_ Direct = (*Client)(nil)
	_ Direct = (*BucketFolder)(nil)
)

// ErrNoDirectUpload is a destination that cannot take a direct upload: a
// share, or a bucket kind with no signed links.
var ErrNoDirectUpload = errors.New("this destination cannot take uploads from elsewhere")

// BeginUpload starts a multipart upload of key.
func (c *Client) BeginUpload(ctx context.Context, key string) (string, error) {
	if c == nil {
		return "", ErrNotConfigured
	}
	id, err := minio.Core{Client: c.mc}.NewMultipartUpload(ctx, c.bucket, key, minio.PutObjectOptions{
		ContentType: "application/octet-stream"})
	if err != nil {
		return "", fmt.Errorf("start the upload of %s: %w", key, err)
	}
	return id, nil
}

// PartLink signs a PUT of one part, bound to its MD5.
func (c *Client) PartLink(ctx context.Context, key, uploadID string, n int, md5 string, ttl time.Duration) (*url.URL, http.Header, error) {
	if c == nil {
		return nil, nil, ErrNotConfigured
	}
	q := url.Values{"partNumber": {strconv.Itoa(n)}, "uploadId": {uploadID}}
	h := http.Header{"Content-Md5": {md5}}
	u, err := c.links.PresignHeader(ctx, http.MethodPut, c.bucket, key, ttl, q, h)
	if err != nil {
		return nil, nil, err
	}
	return u, h, nil
}

// CompleteUpload puts the parts together and reads back the object's size.
func (c *Client) CompleteUpload(ctx context.Context, key, uploadID string, parts []UploadedPart) (int64, error) {
	if c == nil {
		return 0, ErrNotConfigured
	}
	cp := make([]minio.CompletePart, len(parts))
	for i, p := range parts {
		cp[i] = minio.CompletePart{PartNumber: p.N, ETag: p.ETag}
	}
	if _, err := (minio.Core{Client: c.mc}).CompleteMultipartUpload(ctx, c.bucket, key, uploadID, cp, minio.PutObjectOptions{}); err != nil {
		return 0, fmt.Errorf("complete the upload of %s: %w", key, err)
	}
	info, err := c.mc.StatObject(ctx, c.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		return 0, fmt.Errorf("read back %s: %w", key, err)
	}
	return info.Size, nil
}

// AbortUpload abandons a multipart upload.
func (c *Client) AbortUpload(ctx context.Context, key, uploadID string) error {
	if c == nil {
		return ErrNotConfigured
	}
	return minio.Core{Client: c.mc}.AbortMultipartUpload(ctx, c.bucket, key, uploadID)
}

// FileLink signs a GET of key.
func (c *Client) FileLink(ctx context.Context, key string, ttl time.Duration) (*url.URL, error) {
	if c == nil {
		return nil, ErrNotConfigured
	}
	return c.links.PresignedGetObject(ctx, c.bucket, key, ttl, url.Values{})
}

// FileLink is Client.FileLink under the folder.
func (f *BucketFolder) FileLink(ctx context.Context, key string, ttl time.Duration) (*url.URL, error) {
	d, err := f.direct()
	if err != nil {
		return nil, err
	}
	return d.FileLink(ctx, f.prefix+key, ttl)
}

func (f *BucketFolder) direct() (Direct, error) {
	d, ok := f.b.(Direct)
	if !ok {
		return nil, ErrNoDirectUpload
	}
	return d, nil
}

// BeginUpload is Client.BeginUpload under the folder.
func (f *BucketFolder) BeginUpload(ctx context.Context, key string) (string, error) {
	d, err := f.direct()
	if err != nil {
		return "", err
	}
	return d.BeginUpload(ctx, f.prefix+key)
}

// PartLink is Client.PartLink under the folder.
func (f *BucketFolder) PartLink(ctx context.Context, key, uploadID string, n int, md5 string, ttl time.Duration) (*url.URL, http.Header, error) {
	d, err := f.direct()
	if err != nil {
		return nil, nil, err
	}
	return d.PartLink(ctx, f.prefix+key, uploadID, n, md5, ttl)
}

// CompleteUpload is Client.CompleteUpload under the folder.
func (f *BucketFolder) CompleteUpload(ctx context.Context, key, uploadID string, parts []UploadedPart) (int64, error) {
	d, err := f.direct()
	if err != nil {
		return 0, err
	}
	return d.CompleteUpload(ctx, f.prefix+key, uploadID, parts)
}

// AbortUpload is Client.AbortUpload under the folder.
func (f *BucketFolder) AbortUpload(ctx context.Context, key, uploadID string) error {
	d, err := f.direct()
	if err != nil {
		return err
	}
	return d.AbortUpload(ctx, f.prefix+key, uploadID)
}

// CanDirect says whether t takes direct transfers.
func CanDirect(t any) bool {
	switch v := t.(type) {
	case *BucketFolder:
		_, err := v.direct()
		return err == nil
	case *Client:
		return v != nil
	}
	return false
}
