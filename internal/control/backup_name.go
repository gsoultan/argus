package control

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/storage"
	"github.com/gsoultan/argus/internal/tunnel"
)

/*
A schedule's file name pattern: what the copy of a backup that leaves the
server is called, in the control plane's storage or a backup destination.
The copy the agent keeps on the server is still named by the backup's id:
the agent finds its files (and a chain's manifests) by that id.

	{db}_{type}_{YYYYMMDD}_{HHmmss}  ->  sales_full_20261223_020000.argusdump

The time is the backup's start, by the control plane's clock, the same clock
the schedule's times are in. Values are reduced to letters, digits, _ and -,
so nothing a database or host is called can add a folder or leave one. A
pattern may hold folders of its own ({db}/{YYYY}/{MM}/...).

A name is never reused: one Argus already gave a running or kept backup in
the same place, or a file already there, makes it name_<id>, the backup's
own id, which nothing else has.
*/

// backupNameMax is the longest pattern accepted.
const backupNameMax = 160

// backupNamePlaceholders are what a pattern may use, with what each gives.
var backupNamePlaceholders = []string{"db", "server", "engine", "type", "id",
	"YYYYMMDD", "HHmmss", "YYYY", "YY", "MM", "DD", "HH", "mm", "ss"}

var (
	backupNameToken = regexp.MustCompile(`\{([A-Za-z]+)\}`)
	// backupNameLiteral is what a pattern may hold outside its placeholders.
	backupNameLiteral = regexp.MustCompile(`^[A-Za-z0-9_.\-/]*$`)
	// backupNameUnsafe is what a value is cleaned of.
	backupNameUnsafe = regexp.MustCompile(`[^A-Za-z0-9_-]+`)
)

// ValidBackupNamePattern says why a pattern cannot be used; "" is Argus's
// own naming and always fine.
func ValidBackupNamePattern(p string) error {
	if p == "" {
		return nil
	}
	if len(p) > backupNameMax {
		return fmt.Errorf("the file name pattern can be up to %d characters", backupNameMax)
	}
	for _, m := range backupNameToken.FindAllStringSubmatch(p, -1) {
		if !isBackupPlaceholder(m[1]) {
			return fmt.Errorf("{%s} is not a placeholder; use %s", m[1], placeholderList())
		}
	}
	lit := backupNameToken.ReplaceAllString(p, "x")
	if !backupNameLiteral.MatchString(lit) {
		return errors.New("the file name pattern can hold letters, digits, _ - . and / besides its placeholders")
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || strings.Contains(p, "//") {
		return errors.New("a folder in the file name pattern needs a name on both sides of each /")
	}
	for _, seg := range strings.Split(lit, "/") {
		if strings.HasPrefix(seg, ".") {
			return errors.New("a file or folder name in the pattern cannot start with a dot")
		}
	}
	if !backupNameToken.MatchString(p) {
		return errors.New("put at least one placeholder in the file name pattern, such as {YYYYMMDD}, or every backup gets the same name")
	}
	return nil
}

func isBackupPlaceholder(s string) bool {
	for _, p := range backupNamePlaceholders {
		if p == s {
			return true
		}
	}
	return false
}

func placeholderList() string {
	out := make([]string, len(backupNamePlaceholders))
	for i, p := range backupNamePlaceholders {
		out[i] = "{" + p + "}"
	}
	return strings.Join(out, " ")
}

// backupNameVars are what a pattern is filled in with.
type backupNameVars struct {
	DB, Server, Engine, Kind, ID string
	Selective                    bool
	At                           time.Time
}

// backupTypeWord is {type}: full, diff or incr, and part for a full of only
// some of a database.
func backupTypeWord(kind string, selective bool) string {
	switch kind {
	case tunnel.BackupKindDifferential:
		return "diff"
	case tunnel.BackupKindIncremental:
		return "incr"
	}
	if selective {
		return "part"
	}
	return "full"
}

// cleanNameValue is a value made safe for a file name: anything but letters,
// digits, _ and - becomes one _.
func cleanNameValue(s string) string {
	s = strings.Trim(backupNameUnsafe.ReplaceAllString(s, "_"), "_")
	if s == "" {
		return "x"
	}
	if len(s) > 63 {
		s = s[:63]
	}
	return s
}

// RenderBackupName fills pattern in. The extension is not part of it.
func RenderBackupName(pattern string, v backupNameVars) string {
	t := v.At
	id := strings.ReplaceAll(v.ID, "-", "")
	if len(id) > 8 {
		id = id[:8]
	}
	vals := map[string]string{
		"db": cleanNameValue(v.DB), "server": cleanNameValue(v.Server), "engine": cleanNameValue(v.Engine),
		"type": backupTypeWord(v.Kind, v.Selective), "id": cleanNameValue(id),
		"YYYYMMDD": t.Format("20060102"), "HHmmss": t.Format("150405"),
		"YYYY": t.Format("2006"), "YY": t.Format("06"), "MM": t.Format("01"), "DD": t.Format("02"),
		"HH": t.Format("15"), "mm": t.Format("04"), "ss": t.Format("05"),
	}
	return backupNameToken.ReplaceAllStringFunc(pattern, func(m string) string {
		return vals[m[1:len(m)-1]]
	})
}

// backupFileKey is the key a backup's off-server copy is stored under. With
// no pattern it is Argus's own: backups/<database>/<backup>.argusdump. A
// pattern names it within the destination's folder; in the control plane's
// storage, which every database shares, it stays under the database's
// folder.
func backupFileKey(pattern, target, dbID, name string) string {
	if pattern == "" {
		return ""
	}
	if target == "" {
		return "backups/" + dbID + "/" + name + ".argusdump"
	}
	return name + ".argusdump"
}

// backupFileTaken reports whether something is already stored under key.
// Anything but a clear "not there" counts as taken: a name is cheap to
// change and a file overwritten is a backup lost.
func backupFileTaken(ctx context.Context, files backupFiles, key string) bool {
	rc, err := files.Get(ctx, key)
	if err == nil {
		_ = rc.Close()
		return true
	}
	return !storage.IsNotFound(err)
}

// nameBackupFile settles the key row's copy is uploaded to and reserves it,
// or "" for Argus's own naming.
func (a *API) nameBackupFile(ctx context.Context, files backupFiles, db Database, row DatabaseBackup, pattern string) string {
	if pattern == "" || ValidBackupNamePattern(pattern) != nil {
		return ""
	}
	name := RenderBackupName(pattern, backupNameVars{DB: db.Name, Server: db.Hostname, Engine: db.Engine,
		Kind: row.Kind, ID: row.ID, Selective: !row.Selection.Empty(), At: row.StartedAt.Local()})
	id := strings.ReplaceAll(row.ID, "-", "")
	for _, n := range []string{name, name + "_" + id[:min(8, len(id))], name + "_" + id} {
		key := backupFileKey(pattern, row.TargetID, db.ID, n)
		if backupFileTaken(ctx, files, key) {
			continue
		}
		if ok, err := a.store.ReserveBackupFile(ctx, row.ID, key); err == nil && ok {
			return key
		}
	}
	return ""
}

// backupFileKey is the key the copy off the server is stored under: the
// name asked for when it was started by hand, else the one the database's
// schedule asks for, or Argus's own.
func (a *API) backupFileKey(ctx context.Context, files backupFiles, db Database, row DatabaseBackup) string {
	key := ""
	if row.namePattern != nil {
		key = a.nameBackupFile(ctx, files, db, row, *row.namePattern)
	} else if s, err := a.store.BackupSchedule(ctx, db.ID); err == nil {
		key = a.nameBackupFile(ctx, files, db, row, s.NamePattern)
	}
	if key == "" {
		key = fmt.Sprintf("backups/%s/%s.argusdump", db.ID, row.ID)
	}
	return key
}

// storeBackupFile places the uploaded file at path in files, under key, or
// backupFileKey's when key is "".
func (a *API) storeBackupFile(ctx context.Context, files backupFiles, db Database, row DatabaseBackup, path, key string) (string, error) {
	if key == "" {
		key = a.backupFileKey(ctx, files, db, row)
	}
	k, err := files.PutKey(ctx, path, key)
	if err != nil {
		return "", fmt.Errorf("storing the backup as %s failed: %w", key, err)
	}
	return k, nil
}

// describeNamePattern is a pattern in the audit log's words.
func describeNamePattern(p string) string {
	if p == "" {
		return "by Argus's own naming"
	}
	return "by the pattern " + p
}

// downloadName is what a downloaded backup is saved as: the name the
// pattern gave it, else the database and the start time.
func downloadName(db Database, b DatabaseBackup) string {
	if b.FileName != "" {
		return path.Base(b.FileName)
	}
	return cleanNameValue(db.Name) + "-" + b.StartedAt.UTC().Format("20060102T150405Z") + ".argusdump"
}
