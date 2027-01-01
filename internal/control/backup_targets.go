package control

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gsoultan/caduceus"

	"github.com/gsoultan/argus/internal/storage"
	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Backup destinations.

A database backup can stay on the database's server, go to the control
plane's storage (the recordings store), or both. A backup destination is a
third answer: a place of the organization's own that the control plane puts
the encrypted file in, instead of its own storage.

  - kind s3: any S3-compatible bucket. Amazon S3, Cloudflare R2, MinIO, a
    Synology's C2 Object Storage or MinIO on the NAS, Backblaze B2, Wasabi.
    provider only says which of those the form was filled in for; the
    endpoint is what is used.
  - kind smb: a Windows file share, a Samba server, a NAS's shared folder.

The control plane keeps a destination's key or password; it never reaches a
database server. A backup sent to a bucket is uploaded by the database's own
server when it can reach it, through links the control plane signs part by
part (backup_direct.go), and one sent to a share whose destination allows it
is written by that server too, signed in by the control plane
(backup_share.go). Otherwise the agent streams the file up and the control
plane passes it on. A restore, a test or a verify
fetches it back the same two ways. What is stored is the .argusdump, already encrypted to the
organization's backup key: the destination holds ciphertext only.

Where a destination is (kind, endpoint, bucket or share, folder) cannot be
changed once a backup is in it, because a backup row names its file by key
within the destination. Its name and its key or password can be.
*/

// BackupTarget kinds.
const (
	TargetS3  = "s3"
	TargetSMB = "smb"
)

// targetProviders are what the S3 form can be filled in for. Only the
// endpoint matters to the client; the provider is how the console shows it.
var targetProviders = map[string]bool{"aws": true, "r2": true, "minio": true, "synology": true, "other": true}

// BackupTarget is a destination as the console sees it: never the secret.
type BackupTarget struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Provider string `json:"provider"`
	// Endpoint is the S3 endpoint (host[:port]) or the SMB server.
	Endpoint string `json:"endpoint"`
	Port     int    `json:"port"`
	// Bucket is the bucket, or the SMB share.
	Bucket string `json:"bucket"`
	Folder string `json:"folder"`
	Region string `json:"region"`
	UseSSL bool   `json:"useSSL"`
	// AccessKey is the access key id, or the SMB account.
	AccessKey string `json:"accessKey"`
	Domain    string `json:"domain"`
	// Direct lets a database's server write to the share itself, signed in
	// through the control plane (backup_share.go). A bucket needs no leave:
	// its links are for one file each.
	Direct     bool       `json:"direct"`
	SecretSet  bool       `json:"secretSet"`
	CheckedAt  *time.Time `json:"checkedAt,omitempty"`
	CheckError string     `json:"checkError"`
	// Backups is how many backups have a file there; Schedules how many
	// schedules send theirs there.
	Backups   int       `json:"backups"`
	Schedules int       `json:"schedules"`
	CreatedBy string    `json:"createdBy"`
	UpdatedBy string    `json:"updatedBy"`
	UpdatedAt time.Time `json:"updatedAt"`
	sealed    []byte
}

// Where is the destination as a person would write it.
func (t BackupTarget) Where() string {
	if t.Kind == TargetSMB {
		w := `\\` + t.Endpoint + `\` + t.Bucket
		if t.Folder != "" {
			w += `\` + strings.ReplaceAll(t.Folder, "/", `\`)
		}
		return w
	}
	w := t.Bucket
	if t.Folder != "" {
		w += "/" + t.Folder
	}
	return t.Endpoint + "/" + w
}

// samePlace reports whether t and o are the same location: the only change
// a destination holding backups allows is to its name and secret.
func (t BackupTarget) samePlace(o BackupTarget) bool {
	return t.Kind == o.Kind && strings.EqualFold(t.Endpoint, o.Endpoint) && t.Port == o.Port &&
		t.Bucket == o.Bucket && t.Folder == o.Folder
}

const targetCols = `t.id::text, t.name, t.kind, t.provider, t.endpoint, t.port, t.bucket, t.folder, t.region,
	t.use_ssl, t.access_key, t.domain, t.direct, t.secret_sealed, t.checked_at, t.check_error,
	t.created_by, t.updated_by, t.updated_at,
	(SELECT count(*) FROM database_backups b WHERE b.target_id = t.id AND b.storage_key <> ''),
	(SELECT count(*) FROM database_backup_schedules s WHERE s.target_id = t.id)`

func scanTarget(row rowScanner) (BackupTarget, error) {
	var t BackupTarget
	err := row.Scan(&t.ID, &t.Name, &t.Kind, &t.Provider, &t.Endpoint, &t.Port, &t.Bucket, &t.Folder,
		&t.Region, &t.UseSSL, &t.AccessKey, &t.Domain, &t.Direct, &t.sealed, &t.CheckedAt, &t.CheckError,
		&t.CreatedBy, &t.UpdatedBy, &t.UpdatedAt, &t.Backups, &t.Schedules)
	t.SecretSet = len(t.sealed) > 0
	return t, err
}

// ErrTargetNotFound is a destination that is not this organization's.
var ErrTargetNotFound = errors.New("no such backup destination")

// BackupTargets are the organization's destinations, by name.
func (s *Store) BackupTargets(ctx context.Context) ([]BackupTarget, error) {
	rows, err := s.db(ctx).Query(ctx, `SELECT `+targetCols+` FROM backup_targets t ORDER BY lower(t.name)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BackupTarget{}
	for rows.Next() {
		t, err := scanTarget(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// BackupTarget is one destination, with its sealed secret.
func (s *Store) BackupTarget(ctx context.Context, id string) (BackupTarget, error) {
	t, err := scanTarget(s.db(ctx).QueryRow(ctx, `SELECT `+targetCols+` FROM backup_targets t WHERE t.id = $1::uuid`, id))
	if errors.Is(err, caduceus.ErrNoRows) || notUUID(err) {
		return t, ErrTargetNotFound
	}
	return t, err
}

// errTargetName is two destinations with one name.
var errTargetName = errors.New("another backup destination has that name")

// SaveBackupTarget inserts t (no id) or updates it. A destination with
// backups in it keeps its place: only the name and secret change.
func (s *Store) SaveBackupTarget(ctx context.Context, t BackupTarget, by string) (BackupTarget, error) {
	var out BackupTarget
	err := caduceus.BeginFunc(ctx, s.db(ctx), func(tx *caduceus.Tx) error {
		if t.ID == "" {
			var id string
			if err := tx.QueryRow(ctx, `INSERT INTO backup_targets (name, kind, provider, endpoint, port, bucket,
					folder, region, use_ssl, access_key, domain, secret_sealed, checked_at, created_by, updated_by, direct)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, now(), $13, $13, $14) RETURNING id::text`,
				t.Name, t.Kind, t.Provider, t.Endpoint, t.Port, t.Bucket, t.Folder, t.Region, t.UseSSL,
				t.AccessKey, t.Domain, t.sealed, by, t.Direct).Scan(&id); err != nil {
				return err
			}
			t.ID = id
		} else {
			cur, err := scanTarget(tx.QueryRow(ctx, `SELECT `+targetCols+` FROM backup_targets t
				WHERE t.id = $1::uuid FOR UPDATE`, t.ID))
			if errors.Is(err, caduceus.ErrNoRows) || notUUID(err) {
				return ErrTargetNotFound
			}
			if err != nil {
				return err
			}
			if cur.Backups > 0 && !cur.samePlace(t) {
				return BadInput(fmt.Errorf("%d backups are in %s, so it cannot move; add a new destination "+
					"and send backups there instead", cur.Backups, cur.Where()))
			}
			if _, err := tx.Exec(ctx, `UPDATE backup_targets SET name = $2, kind = $3, provider = $4,
					endpoint = $5, port = $6, bucket = $7, folder = $8, region = $9, use_ssl = $10,
					access_key = $11, domain = $12, secret_sealed = $13, checked_at = now(), check_error = '',
					updated_by = $14, updated_at = now(), direct = $15
				WHERE id = $1::uuid`, t.ID, t.Name, t.Kind, t.Provider, t.Endpoint, t.Port, t.Bucket, t.Folder,
				t.Region, t.UseSSL, t.AccessKey, t.Domain, t.sealed, by, t.Direct); err != nil {
				return err
			}
		}
		var err error
		out, err = scanTarget(tx.QueryRow(ctx, `SELECT `+targetCols+` FROM backup_targets t WHERE t.id = $1::uuid`, t.ID))
		return err
	})
	if err != nil && strings.Contains(err.Error(), "backup_targets_name") {
		return out, BadInput(errTargetName)
	}
	return out, err
}

// DeleteBackupTarget removes a destination nothing is kept in or sent to.
func (s *Store) DeleteBackupTarget(ctx context.Context, id string) (BackupTarget, error) {
	var out BackupTarget
	err := caduceus.BeginFunc(ctx, s.db(ctx), func(tx *caduceus.Tx) error {
		cur, err := scanTarget(tx.QueryRow(ctx, `SELECT `+targetCols+` FROM backup_targets t
			WHERE t.id = $1::uuid FOR UPDATE`, id))
		if errors.Is(err, caduceus.ErrNoRows) || notUUID(err) {
			return ErrTargetNotFound
		}
		if err != nil {
			return err
		}
		switch {
		case cur.Backups > 0:
			return BadInput(fmt.Errorf("%d backups are kept in %s; delete them, or let retention remove them, first",
				cur.Backups, cur.Name))
		case cur.Schedules > 0:
			return BadInput(fmt.Errorf("%d backup schedules send their backups to %s; point them somewhere else first",
				cur.Schedules, cur.Name))
		}
		// A running backup may be about to put a file there.
		var running int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM database_backups WHERE target_id = $1::uuid
			AND state = 'running'`, id).Scan(&running); err != nil {
			return err
		}
		if running > 0 {
			return BadInput(fmt.Errorf("a backup to %s is running; wait for it to end", cur.Name))
		}
		out = cur
		_, err = tx.Exec(ctx, `DELETE FROM backup_targets WHERE id = $1::uuid`, id)
		return err
	})
	return out, err
}

// MarkTargetChecked records the last check of a destination.
func (s *Store) MarkTargetChecked(ctx context.Context, id string, checkErr error) error {
	msg := ""
	if checkErr != nil {
		msg = checkErr.Error()
	}
	_, err := s.db(ctx).Exec(ctx, `UPDATE backup_targets SET checked_at = now(), check_error = $2
		WHERE id = $1::uuid`, id, msg)
	return err
}

/* ── Secrets ─────────────────────────────────────────────────────────────── */

// targetAAD binds a sealed secret to backup destinations, so a recording
// storage key cannot be copied into one and opened there, or the reverse.
const targetAAD = "backup-target-secret"

func (a *API) sealTargetSecret(ctx context.Context, secret string) ([]byte, error) {
	key, err := a.storageKey(ctx)
	if err != nil {
		return nil, err
	}
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, []byte(secret), []byte(targetAAD)), nil
}

func (a *API) openTargetSecret(ctx context.Context, sealed []byte) (string, error) {
	key, err := a.storageKey(ctx)
	if err != nil {
		return "", err
	}
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)
	if len(sealed) < gcm.NonceSize() {
		return "", errors.New("the destination's key cannot be read")
	}
	plain, err := gcm.Open(nil, sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():], []byte(targetAAD))
	if err != nil {
		return "", errors.New("the destination's key cannot be read; was signing_secret changed? Enter it again")
	}
	return string(plain), nil
}

/* ── Opening one ─────────────────────────────────────────────────────────── */

// openTarget builds the client for t with its secret.
func openTarget(t BackupTarget, secret string) (storage.Target, error) {
	switch t.Kind {
	case TargetS3:
		c, err := storage.New(storage.Config{Endpoint: t.Endpoint, AccessKey: t.AccessKey, SecretKey: secret,
			Bucket: t.Bucket, UseSSL: t.UseSSL, Region: t.Region}, nil)
		if err != nil {
			return nil, err
		}
		if c == nil {
			return nil, errors.New("an S3 destination needs an endpoint")
		}
		return storage.InFolder(c, t.Folder), nil
	case TargetSMB:
		s, err := storage.NewSMB(storage.SMBConfig{Host: t.Endpoint, Port: t.Port, Share: t.Bucket,
			Folder: t.Folder, User: t.AccessKey, Password: secret, Domain: t.Domain})
		if err != nil {
			return nil, err
		}
		if t.Direct {
			return directShare{s}, nil
		}
		return s, nil
	}
	return nil, fmt.Errorf("unknown kind of backup destination %q", t.Kind)
}

func releaseTarget(t storage.Target) {
	if r, ok := t.(interface{ Release() }); ok {
		r.Release()
	}
}

// backupFiles is where a backup's control-side copy is written, read and
// removed: the recordings store, or one of the organization's destinations.
type backupFiles interface {
	PutKey(ctx context.Context, path, key string) (string, error)
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	Delete(ctx context.Context, key string) error
	storage.Uploader
}

// errNoControlStorage is a backup for the control plane with nowhere there
// to put it.
var errNoControlStorage = errors.New("the control plane has no storage for backups; choose the server or a backup " +
	"destination, or configure object storage or a recordings directory")

// backupFilesFor is where a backup sent to target is kept: target "" is the
// control plane's storage. done lets go of the client.
func (a *API) backupFilesFor(ctx context.Context, target string) (files backupFiles, done func(), err error) {
	if target == "" {
		s := a.backupStore(ctx)
		if s == nil {
			return nil, func() {}, errNoControlStorage
		}
		return s, func() {}, nil
	}
	t, err := a.store.BackupTarget(ctx, target)
	if err != nil {
		return nil, func() {}, err
	}
	secret, err := a.openTargetSecret(ctx, t.sealed)
	if err != nil {
		return nil, func() {}, fmt.Errorf("%s: %w", t.Name, err)
	}
	c, err := openTarget(t, secret)
	if err != nil {
		return nil, func() {}, fmt.Errorf("%s: %w", t.Name, err)
	}
	return c, func() { releaseTarget(c) }, nil
}

// targetName is how an audit line names where a backup went.
func (a *API) targetName(ctx context.Context, target string) string {
	if target == "" {
		return "the control plane's storage"
	}
	t, err := a.store.BackupTarget(ctx, target)
	if err != nil {
		return "a backup destination"
	}
	return t.Name + " (" + t.Where() + ")"
}

/* ── Routes ──────────────────────────────────────────────────────────────── */

// TargetInput is the form: Secret nil or blank keeps the saved one, for the
// same place only.
type TargetInput struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Provider  string `json:"provider"`
	Endpoint  string `json:"endpoint"`
	Port      int    `json:"port"`
	Bucket    string `json:"bucket"`
	Folder    string `json:"folder"`
	Region    string `json:"region"`
	UseSSL    bool   `json:"useSSL"`
	AccessKey string `json:"accessKey"`
	Domain    string `json:"domain"`
	// Direct left out keeps what is set.
	Direct *bool   `json:"direct"`
	Secret *string `json:"secret"`
}

var (
	// validEndpoint is a host or host:port; a scheme or a path is refused,
	// so the form cannot be read two ways.
	validEndpoint = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]{1,5})?$`)
	// validBucket is an S3 bucket name (3-63, lower case, digits, dots
	// and hyphens).
	validBucket = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	// validFolder is a folder path without .. or a drive letter.
	validFolder = regexp.MustCompile(`^[A-Za-z0-9 _.\-/]{0,200}$`)
)

// targetFrom checks in and settles the secret: the one typed, or cur's
// when in is the same place as cur.
func (a *API) targetFrom(ctx context.Context, in TargetInput, cur *BackupTarget) (BackupTarget, string, error) {
	t := BackupTarget{Name: strings.TrimSpace(in.Name), Kind: strings.TrimSpace(in.Kind),
		Provider: strings.TrimSpace(in.Provider), Endpoint: strings.TrimSpace(in.Endpoint), Port: in.Port,
		Bucket: strings.TrimSpace(in.Bucket), Folder: strings.Trim(strings.TrimSpace(strings.ReplaceAll(in.Folder, `\`, "/")), "/"),
		Region: strings.TrimSpace(in.Region), UseSSL: in.UseSSL, AccessKey: strings.TrimSpace(in.AccessKey),
		Domain: strings.TrimSpace(in.Domain)}
	bad := func(format string, args ...any) (BackupTarget, string, error) {
		return t, "", BadInput(fmt.Errorf(format, args...))
	}
	if t.Name == "" || len(t.Name) > 80 {
		return bad("give the destination a name of up to 80 characters")
	}
	if !validFolder.MatchString(t.Folder) || strings.Contains(t.Folder, "..") {
		return bad("the folder can hold letters, digits, spaces, _ . - and /, and cannot go up with ..")
	}
	switch {
	case in.Direct != nil:
		t.Direct = *in.Direct
	case cur != nil:
		t.Direct = cur.Direct
	}
	t.Direct = t.Direct && t.Kind == TargetSMB
	switch t.Kind {
	case TargetS3:
		if t.Provider == "" {
			t.Provider = "other"
		}
		if !targetProviders[t.Provider] {
			return bad("unknown S3 provider %q", t.Provider)
		}
		t.Port, t.Domain = 0, ""
		if !validEndpoint.MatchString(t.Endpoint) {
			return bad("the endpoint is a host name, with a port if it needs one, such as s3.amazonaws.com or nas.local:9000; no https:// in front")
		}
		if !validBucket.MatchString(t.Bucket) {
			return bad("%q is not a bucket name: 3 to 63 lower-case letters, digits, dots and hyphens", t.Bucket)
		}
		if t.AccessKey == "" {
			return bad("an S3 destination needs an access key id")
		}
	case TargetSMB:
		t.Provider, t.Region, t.UseSSL = "smb", "", true
		if t.Port == 0 {
			t.Port = 445
		}
		host := t.Endpoint
		if !validEndpoint.MatchString(host) || strings.Contains(host, ":") {
			return bad(`the server is a name or address, such as nas.local or 10.0.0.5, without \\ in front`)
		}
		if t.Port < 1 || t.Port > 65535 {
			return bad("port %d is not a port", t.Port)
		}
		if t.Bucket == "" || strings.ContainsAny(t.Bucket, `/\`) || len(t.Bucket) > 80 {
			return bad("give the share's name alone, such as backups; folders inside it go under Folder")
		}
		if t.AccessKey == "" {
			return bad("an SMB share needs the account that signs in")
		}
	default:
		return bad("a backup destination is an S3-compatible bucket (s3) or an SMB share (smb)")
	}
	secret := ""
	switch {
	case in.Secret != nil && *in.Secret != "":
		secret = *in.Secret
	case cur != nil && cur.samePlace(t) && cur.AccessKey == t.AccessKey && cur.Domain == t.Domain:
		var err error
		if secret, err = a.openTargetSecret(ctx, cur.sealed); err != nil {
			return t, "", BadInput(err)
		}
	case t.Kind == TargetSMB:
		return bad("an SMB share needs the account's password")
	default:
		return bad("an S3 destination needs a secret access key")
	}
	if _, err := openTarget(t, secret); err != nil {
		return t, "", BadInput(err)
	}
	return t, secret, nil
}

// targetAdmin is the session's email when it may manage destinations: an
// organization's admin or owner, as for its recording storage.
func (a *API) targetAdmin(w http.ResponseWriter, r *http.Request) (string, bool) {
	sess, ok := a.authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return "", false
	}
	if sess.Role != "admin" && sess.Role != "owner" {
		writeErr(w, http.StatusForbidden, "only an admin or owner can see or change where backups are sent")
		return "", false
	}
	return sess.Email, true
}

// targetCheckTimeout bounds a check: signing in, writing, reading, deleting.
const targetCheckTimeout = 30 * time.Second

func checkBackupTarget(ctx context.Context, t BackupTarget, secret string) error {
	c, err := openTarget(t, secret)
	if err != nil {
		return err
	}
	defer releaseTarget(c)
	cctx, cancel := context.WithTimeout(ctx, targetCheckTimeout)
	defer cancel()
	return c.Check(cctx)
}

// GET /api/v1/backup-targets: every destination, for the settings page.
// Anyone who can back up a database can pick one, so the list (with no
// secret) is for every signed-in person; managing them is for admins.
func (a *API) getBackupTargets(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.authenticate(r); !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	ts, err := a.store.BackupTargets(r.Context())
	if err != nil {
		a.fail(w, "backup destinations", err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, ts)
}

// POST /api/v1/backup-targets: add one. It is checked first: a destination
// that cannot be written to would fail every backup sent there.
func (a *API) postBackupTarget(w http.ResponseWriter, r *http.Request) {
	a.saveBackupTarget(w, r, "")
}

// PUT /api/v1/backup-targets/{id}
func (a *API) putBackupTarget(w http.ResponseWriter, r *http.Request) {
	a.saveBackupTarget(w, r, r.PathValue("id"))
}

func (a *API) saveBackupTarget(w http.ResponseWriter, r *http.Request, id string) {
	actor, ok := a.targetAdmin(w, r)
	if !ok {
		return
	}
	var in TargetInput
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	var cur *BackupTarget
	if id != "" {
		c, err := a.store.BackupTarget(ctx, id)
		if err != nil {
			a.targetErr(w, err)
			return
		}
		cur = &c
	}
	t, secret, err := a.targetFrom(ctx, in, cur)
	if err != nil {
		a.targetErr(w, err)
		return
	}
	if err := checkBackupTarget(ctx, t, secret); err != nil {
		writeErr(w, http.StatusBadRequest, "not saved: "+err.Error())
		return
	}
	if t.sealed, err = a.sealTargetSecret(ctx, secret); err != nil {
		a.fail(w, "backup destinations", err)
		return
	}
	t.ID = id
	out, err := a.store.SaveBackupTarget(ctx, t, actor)
	if err != nil {
		a.targetErr(w, err)
		return
	}
	action, verb := "backup_target.created", "Added"
	if cur != nil {
		action, verb = "backup_target.changed", "Changed"
	}
	who := ""
	if out.Direct {
		who = " Database servers write to it themselves, signed in by the control plane."
	}
	a.auditTarget(ctx, action, actor, out, fmt.Sprintf("%s the backup destination %s: %s, signing in as %s. "+
		"It was checked by writing, reading back and deleting a file.%s", verb, out.Name, out.Where(), out.AccessKey, who))
	writeJSON(w, http.StatusOK, out)
}

// DELETE /api/v1/backup-targets/{id}
func (a *API) deleteBackupTarget(w http.ResponseWriter, r *http.Request) {
	actor, ok := a.targetAdmin(w, r)
	if !ok {
		return
	}
	t, err := a.store.DeleteBackupTarget(r.Context(), r.PathValue("id"))
	if err != nil {
		a.targetErr(w, err)
		return
	}
	a.auditTarget(r.Context(), "backup_target.deleted", actor, t,
		fmt.Sprintf("Deleted the backup destination %s (%s). Nothing was kept in it.", t.Name, t.Where()))
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/v1/backup-targets/test: check the form without saving it. With
// ?id= the saved secret is used when the form leaves it blank.
func (a *API) postBackupTargetTest(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.targetAdmin(w, r); !ok {
		return
	}
	var in TargetInput
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var cur *BackupTarget
	if id := r.URL.Query().Get("id"); id != "" {
		c, err := a.store.BackupTarget(r.Context(), id)
		if err != nil {
			a.targetErr(w, err)
			return
		}
		cur = &c
	}
	t, secret, err := a.targetFrom(r.Context(), in, cur)
	if err != nil {
		a.targetErr(w, err)
		return
	}
	err = checkBackupTarget(r.Context(), t, secret)
	if cur != nil && cur.samePlace(t) {
		_ = a.store.MarkTargetChecked(r.Context(), cur.ID, err)
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *API) targetErr(w http.ResponseWriter, err error) {
	var bi *InputError
	switch {
	case errors.Is(err, ErrTargetNotFound):
		writeErr(w, http.StatusNotFound, err.Error())
	case errors.As(err, &bi):
		writeErr(w, http.StatusBadRequest, err.Error())
	default:
		a.fail(w, "backup destinations", err)
	}
}

func (a *API) auditTarget(ctx context.Context, action, actor string, t BackupTarget, detail string) {
	if _, err := a.store.AppendAudit(ctx, AuditEvent{Action: action, Severity: "notice", ActorEmail: actor,
		Target: "backup-target:" + t.ID, Detail: detail}); err != nil {
		a.log.Error("audit append failed", "error", err)
	}
}

// TargetChoice is a destination as the backup forms offer it.
type TargetChoice struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Provider string `json:"provider"`
	Where    string `json:"where"`
	// Problem is the last check's error, when it failed.
	Problem string `json:"problem,omitempty"`
	// Direct is a share servers write to themselves.
	Direct bool `json:"direct,omitempty"`
}

// targetChoices are the organization's destinations for the backup forms.
func (a *API) targetChoices(ctx context.Context) ([]TargetChoice, error) {
	ts, err := a.store.BackupTargets(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]TargetChoice, 0, len(ts))
	for _, t := range ts {
		out = append(out, TargetChoice{ID: t.ID, Name: t.Name, Kind: t.Kind, Provider: t.Provider,
			Where: t.Where(), Problem: t.CheckError, Direct: t.Direct})
	}
	return out, nil
}

// checkBackupWhere refuses a destination and target a backup cannot be sent
// to: the control plane's storage when it has none, or a target that is not
// this organization's.
func (a *API) checkBackupWhere(ctx context.Context, destination, target string) error {
	switch destination {
	case tunnel.BackupDestServer:
		return nil
	case tunnel.BackupDestControl, tunnel.BackupDestBoth:
	default:
		return fmt.Errorf("destination must be server, control or both, not %q", destination)
	}
	if target == "" {
		if a.backupStore(ctx) == nil {
			return errNoControlStorage
		}
		return nil
	}
	if _, err := a.store.BackupTarget(ctx, target); err != nil {
		return err
	}
	return nil
}

// describeDest is a schedule's destination in the audit log's words.
func (a *API) describeDest(ctx context.Context, destination, target string) string {
	switch destination {
	case tunnel.BackupDestControl:
		return "to " + a.targetName(ctx, target)
	case tunnel.BackupDestBoth:
		return "on the server and to " + a.targetName(ctx, target)
	}
	return "on the server"
}
