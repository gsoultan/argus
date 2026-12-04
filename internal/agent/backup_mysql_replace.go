package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Replacing a MySQL or MariaDB database with a backup, keeping the one there
for putting back, as a Postgres or SQL Server replace does.

MySQL cannot rename a database, and RENAME TABLE will not move a table
with triggers, or a view, to another one. So what is renamed elsewhere is
copied here: the live database is copied into the kept name (mysqldump
--single-transaction into the mysql client, the same path a backup and a
restore take), the copy is checked to hold what the original does, and
only then is the original dropped, created again empty with its character
set and collation, and the backup loaded into it.

	replace: end sessions ─▶ copy db ─▶ kept ─▶ compare ─▶ drop db ─▶ create db ─▶ load archive
	failure: drop db ─▶ create db ─▶ copy kept ─▶ db ─▶ drop kept
	undo:    the same, from the kept copy, once a person asks
	drop:    DROP DATABASE kept, a day later

Sessions on the database are ended first, as a Postgres replace ends them.
A session that connects again during the replace and writes is not kept:
its write lands in the database being replaced. Grants stay on the name
(MySQL keeps them in mysql.db and mysql.tables_priv, not in the database),
so they apply to the restored database as they did to the old one, and the
kept copy has none of its own.

A copy takes as long as a backup and a restore of the database, and needs
room for it on the server's disk; the restore panel says so.
*/

// myShape is what a database holds, to check a copy has all of it.
type myShape struct {
	Tables, Views, Routines, Triggers, Events int
}

func (s myShape) String() string {
	return fmt.Sprintf("%d tables, %d views, %d routines, %d triggers, %d events", s.Tables, s.Views, s.Routines, s.Triggers, s.Events)
}

func myShapeOf(ctx context.Context, a *mysqlAdmin, name string) (myShape, error) {
	var s myShape
	err := a.db.QueryRowContext(ctx, `SELECT
 (SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'BASE TABLE'),
 (SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'VIEW'),
 (SELECT COUNT(*) FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA = ?),
 (SELECT COUNT(*) FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA = ?),
 (SELECT COUNT(*) FROM information_schema.EVENTS WHERE EVENT_SCHEMA = ?)`, name, name, name, name, name).
		Scan(&s.Tables, &s.Views, &s.Routines, &s.Triggers, &s.Events)
	return s, err
}

func myExists(ctx context.Context, a *mysqlAdmin, name string) (bool, error) {
	var n int
	err := a.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = ?", name).Scan(&n)
	return n > 0, err
}

// myCreateLike creates name empty, with like's character set and collation.
func myCreateLike(ctx context.Context, a *mysqlAdmin, name, like string) error {
	var cs, coll string
	if err := a.db.QueryRowContext(ctx, "SELECT DEFAULT_CHARACTER_SET_NAME, DEFAULT_COLLATION_NAME FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = ?", like).
		Scan(&cs, &coll); err != nil {
		return fmt.Errorf("could not read %s's character set: %w", like, err)
	}
	return a.exec(ctx, "CREATE DATABASE "+tunnel.MySQLIdent(name)+" CHARACTER SET "+tunnel.MySQLIdent(cs)+" COLLATE "+tunnel.MySQLIdent(coll))
}

// myEndSessions ends every session using name, as a Postgres replace does.
func myEndSessions(ctx context.Context, a *mysqlAdmin, name string) (int, error) {
	rows, err := a.db.QueryContext(ctx, "SELECT ID FROM information_schema.PROCESSLIST WHERE DB = ? AND ID <> CONNECTION_ID()", name)
	if err != nil {
		return 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	ended := 0
	for _, id := range ids {
		// One that ended on its own meanwhile is ended all the same.
		if a.exec(ctx, fmt.Sprintf("KILL CONNECTION %d", id)) == nil {
			ended++
		}
	}
	return ended, nil
}

// myCopy copies database from into to, which it creates, and checks the
// copy holds what from does. A copy that fails is dropped.
func (j *backupJob) myCopy(ctx context.Context, a *mysqlAdmin, from, to string) error {
	tool, err := myTool(ctx, "mysqldump")
	if err != nil {
		return err
	}
	if err := myCreateLike(ctx, a, to, from); err != nil {
		return err
	}
	if err := j.myPipe(ctx, a, from, to, tool); err != nil {
		myDropQuietly(ctx, a, to)
		return err
	}
	want, err := myShapeOf(ctx, a, from)
	if err != nil {
		myDropQuietly(ctx, a, to)
		return err
	}
	got, err := myShapeOf(ctx, a, to)
	if err != nil || got != want {
		myDropQuietly(ctx, a, to)
		if err == nil {
			err = fmt.Errorf("the copy holds %s, where %s holds %s", got, from, want)
		}
		return err
	}
	return nil
}

// myPipe runs mysqldump of from into the mysql client loading to.
func (j *backupJob) myPipe(ctx context.Context, a *mysqlAdmin, from, to, tool string) error {
	defaults, done, err := j.myDefaults(a)
	if err != nil {
		return err
	}
	defer done()
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	dumpErr, loadErr := &tailLine{}, &tailLine{}
	dump := exec.CommandContext(pctx, "mysqldump", myDumpArgs(defaults, from, tool, a.mariaDB())...)
	load := exec.CommandContext(pctx, "mysql", "--defaults-file="+defaults, "--binary-mode", "--database="+to)
	pr, pw := io.Pipe()
	dump.Stdout, dump.Stderr = pw, dumpErr
	load.Stdin, load.Stderr = &countReader{r: unqualifyTriggers(pr), job: j}, loadErr
	if err := load.Start(); err != nil {
		return err
	}
	derr := dump.Run()
	_ = pw.CloseWithError(derr)
	if derr != nil {
		cancel()
	}
	lerr := load.Wait()
	_ = pr.Close()
	switch {
	case derr != nil:
		return fmt.Errorf("mysqldump of %s stopped: %s", from, whyOr(dumpErr, derr))
	case lerr != nil:
		return fmt.Errorf("loading the copy into %s stopped: %s", to, whyOr(loadErr, lerr))
	}
	return nil
}

func whyOr(t *tailLine, err error) string {
	if t.last != "" {
		return t.last
	}
	return err.Error()
}

func myDropQuietly(ctx context.Context, a *mysqlAdmin, name string) {
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	_ = a.exec(dctx, "DROP DATABASE IF EXISTS "+tunnel.MySQLIdent(name))
}

// myReplace restores the archive at path over the grant's database, keeping
// what was there as RenameTo.
func (j *backupJob) myReplace(ctx context.Context, a *mysqlAdmin, path string, key []byte) tunnel.BackupResult {
	r, name := j.b.Restore, j.b.Name
	if r.ApprovalID == "" {
		return j.fail("start", errors.New("replacing a database needs an approval"))
	}
	if there, err := myExists(ctx, a, name); err != nil {
		return j.fail("start", err)
	} else if !there {
		return j.fail("start", fmt.Errorf("%s is not there to replace; restore into a new database instead", name))
	}
	if there, err := myExists(ctx, a, r.RenameTo); err != nil {
		return j.fail("start", err)
	} else if there {
		return j.fail("start", fmt.Errorf("%s is there already", r.RenameTo))
	}

	j.progress("preparing", "ending sessions on "+name, -1)
	if _, err := myEndSessions(ctx, a, name); err != nil {
		return j.fail("preparing", fmt.Errorf("could not end the sessions on %s: %w", name, err))
	}
	j.progress("preparing", "copying "+name+" to "+r.RenameTo+", which is kept", 0)
	if err := j.myCopy(ctx, a, name, r.RenameTo); err != nil {
		return j.fail("preparing", fmt.Errorf("%s was not touched; keeping a copy of it failed: %w", name, err))
	}
	j.progress("preparing", "emptying "+name, -1)
	if err := a.exec(ctx, "DROP DATABASE "+tunnel.MySQLIdent(name)); err != nil {
		myDropQuietly(ctx, a, r.RenameTo)
		return j.fail("preparing", fmt.Errorf("%s was not touched; it could not be emptied: %w", name, err))
	}
	if err := myCreateLike(ctx, a, name, r.RenameTo); err != nil {
		return j.myPutBack(ctx, a, j.fail("preparing", err))
	}
	if err := j.mySource(ctx, a, path, key, name); err != nil {
		if ctx.Err() != nil {
			err = errors.New("cancelled")
		}
		return j.myPutBack(ctx, a, j.fail("restoring", err))
	}
	return tunnel.BackupResult{OK: true, RenamedTo: r.RenameTo, Bytes: fileSize(path)}
}

// myPutBack puts the kept copy back as the grant's database after a replace
// failed part way.
func (j *backupJob) myPutBack(ctx context.Context, a *mysqlAdmin, res tunnel.BackupResult) tunnel.BackupResult {
	kept := j.b.Restore.RenameTo
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 6*time.Hour)
	defer cancel()
	if err := j.myRestoreKept(pctx, a, kept); err != nil {
		res.Error += "; and putting " + j.b.Name + " back failed too: " + err.Error() + " (the copy is still there under " + kept + ")"
		res.RenamedTo = kept
		return res
	}
	res.Error += "; " + j.b.Name + " was put back as it was"
	return res
}

// myRestoreKept makes the grant's database a copy of kept again, and drops
// kept once it is.
func (j *backupJob) myRestoreKept(ctx context.Context, a *mysqlAdmin, kept string) error {
	if err := a.exec(ctx, "DROP DATABASE IF EXISTS "+tunnel.MySQLIdent(j.b.Name)); err != nil {
		return err
	}
	if err := j.myCopy(ctx, a, kept, j.b.Name); err != nil {
		return err
	}
	return a.exec(ctx, "DROP DATABASE "+tunnel.MySQLIdent(kept))
}

// myKept drops the copy a replace kept, or puts it back over the restored
// database.
func (j *backupJob) myKept(ctx context.Context) tunnel.BackupResult {
	a, err := j.myConn(ctx)
	if err != nil {
		return j.fail("start", err)
	}
	defer a.close()
	if there, err := myExists(ctx, a, j.b.Kept); err != nil {
		return j.fail("start", err)
	} else if !there {
		return j.fail("start", fmt.Errorf("%s is not there", j.b.Kept))
	}
	if j.b.Job == tunnel.BackupJobDrop {
		if err := a.exec(ctx, "DROP DATABASE "+tunnel.MySQLIdent(j.b.Kept)); err != nil {
			return j.fail("drop-database", err)
		}
		return tunnel.BackupResult{OK: true, RenamedTo: j.b.Kept}
	}
	if _, err := myEndSessions(ctx, a, j.b.Name); err != nil {
		return j.fail("rollback-replace", err)
	}
	if err := j.myRestoreKept(ctx, a, j.b.Kept); err != nil {
		return j.fail("rollback-replace", fmt.Errorf("putting %s back failed: %w (the copy is still there under %s)", j.b.Name, err, j.b.Kept))
	}
	return tunnel.BackupResult{OK: true, RenamedTo: j.b.Kept}
}

func fileSize(path string) int64 {
	if fi, err := os.Stat(path); err == nil {
		return fi.Size()
	}
	return 0
}
