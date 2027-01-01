package storage

import (
	"context"
	"io"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/smbshare"
)

// Target is a place files are written to, read back from and removed by
// key, apart from the recordings store: an S3-compatible bucket (Amazon S3,
// Cloudflare R2, MinIO, a Synology's C2 or MinIO) or an SMB share. Database
// backups can be sent to one.
type Target interface {
	PutKey(ctx context.Context, path, key string) (string, error)
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	Delete(ctx context.Context, key string) error
	// Check proves a file can be written, read back and removed.
	Check(ctx context.Context) error
	// Name says where it is, for people.
	Name() string
	Uploader
}

var (
	_ Target = (*SMB)(nil)
	_ Target = (*BucketFolder)(nil)
)

// BucketFolder is a bucket with every key under one folder, so a bucket
// shared with other things keeps Argus's files to themselves.
type BucketFolder struct {
	b      Bucket
	prefix string
}

// InFolder puts b's keys under folder ("" is the bucket's top).
func InFolder(b Bucket, folder string) *BucketFolder {
	f := smbshare.CleanFolder(folder)
	if f != "" {
		f += "/"
	}
	return &BucketFolder{b: b, prefix: f}
}

// Name is bucket/folder.
func (f *BucketFolder) Name() string {
	if f.prefix == "" {
		return f.b.Name()
	}
	return f.b.Name() + "/" + strings.TrimSuffix(f.prefix, "/")
}

// PutKey uploads the file at path to key, under the folder. The key
// returned is the one passed: the folder belongs to the destination, so a
// row names its file the same way whichever kind of destination holds it.
func (f *BucketFolder) PutKey(ctx context.Context, path, key string) (string, error) {
	if _, err := f.b.UploadKey(ctx, path, f.prefix+key, "", "", time.Now()); err != nil {
		return "", err
	}
	return key, nil
}

// Get opens key.
func (f *BucketFolder) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	return f.b.Get(ctx, f.prefix+key)
}

// Delete removes key; a missing object is not an error.
func (f *BucketFolder) Delete(ctx context.Context, key string) error {
	return f.b.Delete(ctx, f.prefix+key)
}

// Check writes, reads back and removes the check object in the folder.
func (f *BucketFolder) Check(ctx context.Context) error {
	return checkIn(ctx, f.b, f.prefix)
}

// Release lets go of the bucket's idle connections.
func (f *BucketFolder) Release() { Release(f.b) }
