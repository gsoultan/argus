package storage

import (
	"context"

	"github.com/gsoultan/argus/internal/smbshare"
)

// SMBConfig is a file share and the account that signs in to it.
type SMBConfig = smbshare.Config

// SMB is a file share as a Target. Everything it does is smbshare's.
type SMB struct{ *smbshare.Share }

// NewSMB checks cfg and builds the share's client; nothing is dialled.
func NewSMB(cfg SMBConfig) (*SMB, error) {
	s, err := smbshare.New(cfg)
	if err != nil {
		return nil, err
	}
	return &SMB{s}, nil
}

// Check writes, reads back and removes the check file.
func (s *SMB) Check(ctx context.Context) error { return s.Share.Check(ctx, CheckKey) }

// StartUpload begins writing key on the share.
func (s *SMB) StartUpload(ctx context.Context, key string, opt UploadOptions) (Upload, error) {
	u, err := s.Start(ctx, key, smbshare.Options{Patience: opt.Patience, OnWait: opt.OnWait, Size: opt.Size})
	if err != nil {
		return nil, err
	}
	return u, nil
}

// DiscardUpload removes the unfinished file of key.
func (s *SMB) DiscardUpload(ctx context.Context, key, _ string) error { return s.Discard(ctx, key) }
