package agent

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/caduceus/clickhouse"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
Test restores of MySQL, MariaDB, SQL Server, ClickHouse and MongoDB backups, as
backup_testrestore.go does Postgres's:

	room ─▶ the engine's own restore, into argus_test_<8 hex> ─▶ count and
	check the copy ─▶ its corruption checker over the copy ─▶ DROP it

The restore is the one a real restore into a new database runs (myRestore,
msRestore, chRestore, moRestore, chains included), with the scratch name as the new
name, so a test proves the path a real restore would take. The hash is
checked there before anything is restored. The copy is dropped before the
result is sent, whatever happened; if this process dies first, the control
plane asks for the drop again (drop-test).

Beside the exact counts of the copy, the agent reads the live database's
own estimate of each table's rows, so the control plane can sanity-check the
copy against its source.
*/

// engineTestRestore runs a test restore on a MySQL, SQL Server or ClickHouse
// database.
func (j *backupJob) engineTestRestore(ctx context.Context, data <-chan []byte) tunnel.BackupResult {
	t := j.b.Test
	out := &tunnel.BackupTestResult{Scratch: t.Scratch}
	created := false
	finish := func(res tunnel.BackupResult) tunnel.BackupResult {
		if created {
			st := time.Now()
			dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
			err := j.dropScratch(dctx, t.Scratch)
			cancel()
			out.Dropped = err == nil
			detail := t.Scratch + " removed; no copy left on the server"
			if err != nil {
				detail = "could not drop " + t.Scratch + ": " + err.Error() + "; Argus will try again"
			}
			out.Steps = append(out.Steps, tunnel.TestStep{Name: "Dropped", OK: err == nil, Detail: detail, MS: time.Since(st).Milliseconds()})
		} else {
			out.Dropped = true
		}
		res.Test = out
		return res
	}
	step := func(name string, st time.Time, ok bool, detail string) {
		out.Steps = append(out.Steps, tunnel.TestStep{Name: name, OK: ok, Detail: detail, MS: time.Since(st).Milliseconds()})
	}

	// Room, and the live database's tables for the comparison.
	st := time.Now()
	j.progress("room", "", -1)
	room, err := j.testRoom(ctx)
	if err != nil {
		step("Room", st, false, err.Error())
		return finish(j.fail("room", errors.New("could not read the database's size: "+err.Error())))
	}
	out.SourceBytes, out.FreeBytes = room.source, room.free
	out.NeedBytes = int64(float64(room.source)*testRoomFactor) + testRoomSlack
	if out.FreeBytes > 0 && out.FreeBytes < out.NeedBytes {
		why := fmt.Sprintf("not enough room for a copy: %s needed, %s free %s", humanBytes(out.NeedBytes), humanBytes(out.FreeBytes), room.where)
		step("Room", st, false, why)
		return finish(j.fail("room", errors.New(why)))
	}
	detail := humanBytes(out.NeedBytes) + " needed"
	if out.FreeBytes > 0 {
		detail += ", " + humanBytes(out.FreeBytes) + " free " + room.where
	}
	step("Room", st, true, detail)
	if live, err := j.liveTables(ctx); err == nil {
		out.Live = live
	}

	// The engine's own restore, into the scratch name.
	st = time.Now()
	j.b.Restore = &tunnel.GrantRestore{Mode: tunnel.RestoreNew, NewName: t.Scratch, Source: t.Source}
	var seen *dumpTables
	var chSeen []string
	if !j.b.Physical() {
		switch j.b.Engine {
		case tunnel.EngineMySQL:
			seen = &dumpTables{}
			j.dumpSeen = seen
		case tunnel.EngineClickHouse:
			j.chSeen = &chSeen
		case tunnel.EngineMongoDB:
			j.moSeen = &moArchive{}
		}
	}
	var res tunnel.BackupResult
	switch j.b.Engine {
	case tunnel.EngineMySQL:
		res = j.myRestore(ctx, data)
	case tunnel.EngineMSSQL:
		res = j.msRestore(ctx, data)
	case tunnel.EngineClickHouse:
		res = j.chRestore(ctx, data)
	case tunnel.EngineMongoDB:
		res = j.moRestore(ctx, data)
	default:
		return finish(j.fail("start", fmt.Errorf("test restores of %s are not in this agent", j.b.Engine)))
	}
	out.RestoreMS = time.Since(st).Milliseconds()
	// Whatever the restore says, a copy may be there now: a failed restore
	// drops its own, and the drop of one that is gone is a no-op.
	created = res.Stage != "start" && res.Stage != "receiving" && res.Stage != "verifying"
	switch {
	case res.Stage == "verifying":
		step("Hash", st, false, res.Error)
		return finish(res)
	case !res.OK && ctx.Err() != nil:
		step("Restore", st, false, "cancelled")
		return finish(j.fail("restoring", errors.New("cancelled")))
	case !res.OK:
		step("Restore", st, false, res.Error)
		if res.Stage == "" || res.Stage == "start" {
			res.Stage = "preparing"
		}
		return finish(res)
	}
	created = true
	step("Hash", st, true, "SHA-256 matches what the control plane recorded")
	step("Restore", st, true, j.restoreWords())
	switch {
	case seen != nil:
		out.Expected = seen.names()
		if out.Expected == nil {
			out.Expected = []string{}
		}
	case j.chSeen != nil:
		out.Expected = chSeen
		if out.Expected == nil {
			out.Expected = []string{}
		}
	case j.moSeen != nil:
		out.Expected = j.moSeen.names()
	}

	// Count and check the copy.
	st = time.Now()
	j.progress("checking", "", -1)
	d, err := j.readScratch(ctx, t.Scratch)
	if err != nil {
		step("Checks", st, false, err.Error())
		return finish(j.fail("checking", errors.New("could not read the test copy: "+err.Error())))
	}
	if len(j.b.Checks) > 0 {
		d.Checks = j.runEngineChecks(ctx, t.Scratch, j.b.Checks)
	}
	step("Checks", st, true, fmt.Sprintf("%d tables counted, %d of your checks run", len(d.Tables), len(d.Checks)))

	// The engine's corruption checker over the copy.
	st = time.Now()
	ir, err := j.checkIntegrity(ctx, t.Scratch)
	if err != nil {
		step("Corruption check", st, false, err.Error())
	} else {
		d.Checker = ir
		step("Corruption check", st, len(ir.Problems) == 0, fmt.Sprintf("%s over the copy: %d checked, %d problems", ir.Tool, ir.Checked, len(ir.Problems)))
	}
	out.Data = &d
	return finish(tunnel.BackupResult{OK: true, Bytes: res.Bytes})
}

// restoreWords is the Restore step's detail.
func (j *backupJob) restoreWords() string {
	n := max(1, len(j.b.Parts))
	what := map[string]string{tunnel.EngineMySQL: "mysql", tunnel.EngineMSSQL: "RESTORE DATABASE … WITH MOVE",
		tunnel.EngineClickHouse: "RESTORE DATABASE … AS", tunnel.EngineMongoDB: "mongorestore --nsFrom … --nsTo"}[j.b.Engine]
	if n > 1 {
		return fmt.Sprintf("%s, %d backups of the chain in order, into the throwaway copy", what, n)
	}
	return what + ", into the throwaway copy"
}

// testRoomOf is the room check's numbers: the live database's size, the
// free space where the copy would go, and how the report says where.
type testRoomOf struct {
	source, free int64
	where        string
}

// testRoom measures the live database and the room for its copy. Free is 0
// when it cannot be measured, and then the check does not refuse.
func (j *backupJob) testRoom(ctx context.Context) (testRoomOf, error) {
	switch j.b.Engine {
	case tunnel.EngineMySQL:
		a, err := j.myConn(ctx)
		if err != nil {
			return testRoomOf{}, err
		}
		defer a.close()
		var size sql.NullInt64
		var dir string
		if err := a.db.QueryRowContext(ctx, `SELECT SUM(DATA_LENGTH + INDEX_LENGTH), @@datadir FROM information_schema.TABLES
			WHERE TABLE_SCHEMA = ?`, j.b.Name).Scan(&size, &dir); err != nil {
			return testRoomOf{}, errors.New(mysqlMessage(err))
		}
		return testRoomOf{source: size.Int64, free: freeBytes(dir), where: "under " + dir}, nil
	case tunnel.EngineMSSQL:
		a, err := j.msConn(ctx)
		if err != nil {
			return testRoomOf{}, err
		}
		defer a.close()
		var size, free sql.NullInt64
		if err := a.db.QueryRowContext(ctx, `SELECT CAST(SUM(CAST(f.size AS bigint)) * 8192 AS bigint),
			  (SELECT TOP 1 CAST(v.available_bytes AS bigint) FROM sys.master_files m
			   CROSS APPLY sys.dm_os_volume_stats(m.database_id, m.file_id) v WHERE m.database_id = DB_ID(@p1) AND m.type = 0)
			FROM sys.master_files f WHERE f.database_id = DB_ID(@p1)`, j.b.Name).Scan(&size, &free); err != nil {
			return testRoomOf{}, errors.New(mssqlMessage(err))
		}
		return testRoomOf{source: size.Int64, free: free.Int64, where: "on SQL Server's data volume"}, nil
	case tunnel.EngineClickHouse:
		a, err := j.chConn(ctx)
		if err != nil {
			return testRoomOf{}, err
		}
		defer a.close()
		rows, err := a.strings(ctx, `SELECT toString(sum(bytes_on_disk)),
			toString((SELECT min(free_space) FROM system.disks WHERE name = 'default'))
			FROM system.parts WHERE active AND database = {db:String}`, clickhouse.Named("db", j.b.Name))
		if err != nil || len(rows) == 0 {
			return testRoomOf{}, errors.New(chMessage(err))
		}
		return testRoomOf{source: chInt(rows[0][0]), free: chInt(rows[0][1]), where: "on ClickHouse's default disk"}, nil
	case tunnel.EngineMongoDB:
		_, c, _, err := j.moConn(ctx)
		if err != nil {
			return testRoomOf{}, err
		}
		defer func() { _ = c.Disconnect(context.WithoutCancel(ctx)) }()
		var st struct {
			Storage float64 `bson:"storageSize"`
			Index   float64 `bson:"indexSize"`
			FSUsed  float64 `bson:"fsUsedSize"`
			FSTotal float64 `bson:"fsTotalSize"`
		}
		if err := c.Database(j.b.Name).RunCommand(ctx, bson.D{{Key: "dbStats", Value: 1}}).Decode(&st); err != nil {
			return testRoomOf{}, errors.New(moMaintError(err))
		}
		return testRoomOf{source: int64(st.Storage + st.Index), free: int64(st.FSTotal - st.FSUsed), where: "on MongoDB's data volume"}, nil
	}
	return testRoomOf{}, fmt.Errorf("no room check for %s", j.b.Engine)
}

// liveTables is the live database's tables with the server's own estimate
// of their rows; nothing is counted.
func (j *backupJob) liveTables(ctx context.Context) ([]tunnel.TableRows, error) {
	switch j.b.Engine {
	case tunnel.EngineMySQL:
		a, err := j.myConn(ctx)
		if err != nil {
			return nil, err
		}
		defer a.close()
		return mySQLRows(ctx, a.db, `SELECT TABLE_NAME, IFNULL(TABLE_ROWS, -1) FROM information_schema.TABLES
			WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'BASE TABLE' ORDER BY TABLE_NAME`, j.b.Name)
	case tunnel.EngineMSSQL:
		a, err := j.msConn(ctx)
		if err != nil {
			return nil, err
		}
		defer a.close()
		db := tunnel.MSSQLIdent(j.b.Name)
		return mySQLRows(ctx, a.db, `SELECT s.name + '.' + t.name, ISNULL(SUM(p.rows), -1) FROM `+db+`.sys.tables t
			JOIN `+db+`.sys.schemas s ON s.schema_id = t.schema_id
			LEFT JOIN `+db+`.sys.partitions p ON p.object_id = t.object_id AND p.index_id IN (0, 1)
			WHERE t.is_ms_shipped = 0 GROUP BY s.name, t.name ORDER BY 1`)
	case tunnel.EngineClickHouse:
		a, err := j.chConn(ctx)
		if err != nil {
			return nil, err
		}
		defer a.close()
		rows, err := a.strings(ctx, `SELECT name, toString(ifNull(toInt64(total_rows), -1)) FROM system.tables
			WHERE database = {db:String} AND NOT is_temporary AND engine NOT LIKE '%View' ORDER BY name`,
			clickhouse.Named("db", j.b.Name))
		if err != nil {
			return nil, errors.New(chMessage(err))
		}
		var out []tunnel.TableRows
		for _, r := range rows {
			n, err := strconv.ParseInt(r[1], 10, 64)
			if err != nil {
				n = -1
			}
			out = append(out, tunnel.TableRows{Name: r[0], Rows: n})
		}
		return out, nil
	case tunnel.EngineMongoDB:
		_, c, _, err := j.moConn(ctx)
		if err != nil {
			return nil, err
		}
		defer func() { _ = c.Disconnect(context.WithoutCancel(ctx)) }()
		colls, err := moCollections(ctx, c.Database(j.b.Name))
		if err != nil {
			return nil, err
		}
		var out []tunnel.TableRows
		for _, name := range colls {
			if len(out) >= testCountTables {
				break
			}
			n, err := c.Database(j.b.Name).Collection(name).EstimatedDocumentCount(ctx)
			if err != nil {
				n = -1
			}
			out = append(out, tunnel.TableRows{Name: name, Rows: n})
		}
		return out, nil
	}
	return nil, nil
}

// moCollections are a database's collections and time series collections,
// in name order: what holds documents, without views and system ones.
func moCollections(ctx context.Context, db *mongo.Database) ([]string, error) {
	names, err := db.ListCollectionNames(ctx, bson.D{{Key: "type", Value: bson.D{{Key: "$in", Value: bson.A{"collection", "timeseries"}}}}})
	if err != nil {
		return nil, errors.New(moMaintError(err))
	}
	out := names[:0]
	for _, n := range names {
		if !strings.HasPrefix(n, "system.") {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out, nil
}

// mySQLRows reads (name, number) rows from a database/sql query, at most
// testCountTables of them.
func mySQLRows(ctx context.Context, db *sql.DB, q string, args ...any) ([]tunnel.TableRows, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []tunnel.TableRows
	for rows.Next() && len(out) < testCountTables {
		var r tunnel.TableRows
		if err := rows.Scan(&r.Name, &r.Rows); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// readScratch counts what a restored copy holds: exact rows per table (at
// most testCountTables, each within the statement timeout), indexes and size.
func (j *backupJob) readScratch(ctx context.Context, scratch string) (tunnel.TestData, error) {
	var d tunnel.TestData
	if !tunnel.ValidTestDB.MatchString(scratch) {
		return d, errors.New("test checks only read a test copy; " + scratch + " is not one")
	}
	count := func(i int, name string, q func(context.Context) (int64, error)) {
		if i >= testCountTables {
			d.Tables = append(d.Tables, tunnel.TableRows{Name: name, Rows: -1})
			return
		}
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		n, err := q(cctx)
		cancel()
		if err != nil {
			n = -1
		}
		d.Tables = append(d.Tables, tunnel.TableRows{Name: name, Rows: n})
	}
	switch j.b.Engine {
	case tunnel.EngineMySQL:
		a, err := j.myConn(ctx)
		if err != nil {
			return d, err
		}
		defer a.close()
		tables, err := myBaseTables(ctx, a, scratch)
		if err != nil {
			return d, err
		}
		d.TablesTotal = len(tables)
		for i, t := range tables {
			count(i, t, func(c context.Context) (int64, error) {
				var n int64
				err := a.db.QueryRowContext(c, "SELECT COUNT(*) FROM "+tunnel.MySQLIdent(scratch)+"."+tunnel.MySQLIdent(t)).Scan(&n)
				return n, err
			})
		}
		var size sql.NullInt64
		_ = a.db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT TABLE_NAME, INDEX_NAME) FROM information_schema.STATISTICS
			WHERE TABLE_SCHEMA = ?`, scratch).Scan(&d.Indexes)
		_ = a.db.QueryRowContext(ctx, `SELECT SUM(DATA_LENGTH + INDEX_LENGTH) FROM information_schema.TABLES
			WHERE TABLE_SCHEMA = ?`, scratch).Scan(&size)
		d.Bytes = size.Int64
	case tunnel.EngineMSSQL:
		a, err := j.msConn(ctx)
		if err != nil {
			return d, err
		}
		defer a.close()
		db := tunnel.MSSQLIdent(scratch)
		rows, err := a.db.QueryContext(ctx, `SELECT s.name, t.name FROM `+db+`.sys.tables t
			JOIN `+db+`.sys.schemas s ON s.schema_id = t.schema_id WHERE t.is_ms_shipped = 0 ORDER BY 1, 2`)
		if err != nil {
			return d, errors.New(mssqlMessage(err))
		}
		var names [][2]string
		for rows.Next() {
			var s, t string
			if err := rows.Scan(&s, &t); err != nil {
				rows.Close()
				return d, err
			}
			names = append(names, [2]string{s, t})
		}
		rows.Close()
		d.TablesTotal = len(names)
		for i, n := range names {
			count(i, n[0]+"."+n[1], func(c context.Context) (int64, error) {
				var k int64
				err := a.db.QueryRowContext(c, "SELECT COUNT_BIG(*) FROM "+db+"."+tunnel.MSSQLIdent(n[0])+"."+tunnel.MSSQLIdent(n[1])).Scan(&k)
				return k, err
			})
		}
		_ = a.db.QueryRowContext(ctx, `SELECT COUNT(*), SUM(CASE WHEN i.is_disabled = 1 THEN 1 ELSE 0 END) FROM `+db+`.sys.indexes i
			JOIN `+db+`.sys.tables t ON t.object_id = i.object_id WHERE i.type > 0 AND t.is_ms_shipped = 0`).Scan(&d.Indexes, new(sql.NullInt64))
		var size sql.NullInt64
		_ = a.db.QueryRowContext(ctx, `SELECT CAST(SUM(CAST(size AS bigint)) * 8192 AS bigint) FROM `+db+`.sys.database_files`).Scan(&size)
		d.Bytes = size.Int64
	case tunnel.EngineClickHouse:
		a, err := j.chConn(ctx)
		if err != nil {
			return d, err
		}
		defer a.close()
		rows, err := a.strings(ctx, `SELECT name FROM system.tables WHERE database = {db:String}
			AND NOT is_temporary AND engine NOT LIKE '%View' ORDER BY name`, clickhouse.Named("db", scratch))
		if err != nil {
			return d, errors.New(chMessage(err))
		}
		d.TablesTotal = len(rows)
		for i, r := range rows {
			name := r[0]
			count(i, name, func(c context.Context) (int64, error) {
				res, err := a.strings(c, "SELECT toString(count()) FROM "+tunnel.ClickHouseIdent(scratch)+"."+tunnel.ClickHouseIdent(name))
				if err != nil || len(res) == 0 {
					return -1, err
				}
				return chInt(res[0][0]), nil
			})
		}
		if res, err := a.strings(ctx, `SELECT toString(sum(bytes_on_disk)) FROM system.parts WHERE active AND database = {db:String}`,
			clickhouse.Named("db", scratch)); err == nil && len(res) == 1 {
			d.Bytes = chInt(res[0][0])
		}
	case tunnel.EngineMongoDB:
		// The copy is on the primary, where it was restored.
		pr, err := j.moPrimary(ctx)
		if err != nil {
			return d, err
		}
		defer pr.close(ctx)
		db := pr.c.Database(scratch)
		colls, err := moCollections(ctx, db)
		if err != nil {
			return d, err
		}
		d.TablesTotal = len(colls)
		for i, name := range colls {
			count(i, name, func(cc context.Context) (int64, error) {
				return db.Collection(name).CountDocuments(cc, bson.D{})
			})
			if specs, err := db.Collection(name).Indexes().ListSpecifications(ctx); err == nil {
				d.Indexes += len(specs)
			}
		}
		var st struct {
			Storage float64 `bson:"storageSize"`
			Index   float64 `bson:"indexSize"`
		}
		if err := db.RunCommand(ctx, bson.D{{Key: "dbStats", Value: 1}}).Decode(&st); err == nil {
			d.Bytes = int64(st.Storage + st.Index)
		}
	default:
		return d, fmt.Errorf("no test copy reader for %s", j.b.Engine)
	}
	return d, nil
}

// dropScratch drops a test copy, which must be one.
func (j *backupJob) dropScratch(ctx context.Context, name string) error {
	if !tunnel.ValidTestDB.MatchString(name) {
		return errors.New("Argus only drops the test copies it made; " + name + " is not one")
	}
	switch j.b.Engine {
	case tunnel.EngineMySQL:
		a, err := j.myConn(ctx)
		if err != nil {
			return err
		}
		defer a.close()
		if err := a.exec(ctx, "DROP DATABASE IF EXISTS "+tunnel.MySQLIdent(name)); err != nil {
			return errors.New(mysqlMessage(err))
		}
	case tunnel.EngineMSSQL:
		a, err := j.msConn(ctx)
		if err != nil {
			return err
		}
		defer a.close()
		return msDrop(ctx, a, name)
	case tunnel.EngineClickHouse:
		a, err := j.chConn(ctx)
		if err != nil {
			return err
		}
		defer a.close()
		if err := a.exec(ctx, "DROP DATABASE IF EXISTS "+tunnel.ClickHouseIdent(name)+" SYNC"); err != nil {
			return errors.New(chMessage(err))
		}
	case tunnel.EngineMongoDB:
		pr, err := j.moPrimary(ctx)
		if err != nil {
			return err
		}
		defer pr.close(ctx)
		if err := pr.c.Database(name).Drop(ctx); err != nil {
			return errors.New(moMaintError(err))
		}
	default:
		return fmt.Errorf("no test copies on %s", j.b.Engine)
	}
	return nil
}

// engineDropTest is the drop-test job.
func (j *backupJob) engineDropTest(ctx context.Context) tunnel.BackupResult {
	if err := j.dropScratch(ctx, j.b.Kept); err != nil {
		return j.fail("dropping", err)
	}
	return tunnel.BackupResult{OK: true, RenamedTo: j.b.Kept}
}

// runEngineChecks runs the admin's checks against db, each read only and
// timed: MySQL in a READ ONLY transaction, ClickHouse with readonly = 1.
// Only each check's first value is kept.
func (j *backupJob) runEngineChecks(ctx context.Context, db string, checks []tunnel.TestCheck) []tunnel.CheckResult {
	var out []tunnel.CheckResult
	run := func(c tunnel.TestCheck, q func(context.Context, string) ([]byte, bool, error)) {
		r := tunnel.CheckResult{Name: c.Name}
		if err := tunnel.ReadOnlyCheckSQL(c.SQL); err != nil {
			r.Error = err.Error()
			out = append(out, r)
			return
		}
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		v, ok, err := q(cctx, strings.TrimSuffix(strings.TrimSpace(c.SQL), ";"))
		timedOut := cctx.Err() != nil
		cancel()
		switch {
		case timedOut:
			r.Error = "timed out after " + testStatementTimeout
		case err != nil:
			r.Error = checkError(err)
		case !ok:
			r.Error = "returned no rows"
		default:
			r.OK, r.Value, r.Error = checkValue(v)
		}
		out = append(out, r)
	}
	switch j.b.Engine {
	case tunnel.EngineMySQL:
		a, err := j.myConn(ctx)
		if err != nil {
			return checksFailed(checks, err)
		}
		defer a.close()
		for _, c := range checks {
			run(c, func(cctx context.Context, q string) ([]byte, bool, error) {
				conn, err := a.db.Conn(cctx)
				if err != nil {
					return nil, false, err
				}
				defer conn.Close()
				for _, s := range []string{"USE " + tunnel.MySQLIdent(db), "START TRANSACTION READ ONLY"} {
					if _, err := conn.ExecContext(cctx, s); err != nil {
						return nil, false, errors.New(mysqlMessage(err))
					}
				}
				defer conn.ExecContext(context.WithoutCancel(cctx), "ROLLBACK") //nolint:errcheck
				return firstValue(conn.QueryContext(cctx, q))
			})
		}
	case tunnel.EngineClickHouse:
		a, err := j.chConn(ctx)
		if err != nil {
			return checksFailed(checks, err)
		}
		creds := a.creds
		a.close()
		conn, err := chConnect(ctx, j.b.Host, j.b.Port, creds.user, creds.pw, db,
			map[string]string{"readonly": "1", "max_execution_time": "60"})
		if err != nil {
			return checksFailed(checks, errors.New(chMessage(err)))
		}
		defer conn.Close(context.Background())
		for _, c := range checks {
			run(c, func(cctx context.Context, q string) ([]byte, bool, error) {
				t, err := chTable(cctx, conn, 1, q)
				if err != nil {
					return nil, false, errors.New(chMessage(err))
				}
				if len(t.Rows) == 0 || len(t.Rows[0]) == 0 {
					return nil, false, nil
				}
				return []byte(t.Rows[0][0]), true, nil
			})
		}
	default:
		return checksFailed(checks, fmt.Errorf("checks of your own do not run on %s", j.b.Engine))
	}
	return out
}

// firstValue reads the first column of the first row as text; a NULL is nil.
func firstValue(rows *sql.Rows, err error) ([]byte, bool, error) {
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, false, rows.Err()
	}
	cols, _ := rows.Columns()
	vals := make([]sql.RawBytes, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil || len(vals) == 0 {
		return nil, false, err
	}
	if vals[0] == nil {
		return nil, true, nil
	}
	v := bytes.Clone(vals[0])
	// MySQL's booleans are numbers; 1 passes as any number above zero does.
	return v, true, nil
}

func checksFailed(checks []tunnel.TestCheck, err error) []tunnel.CheckResult {
	out := make([]tunnel.CheckResult, len(checks))
	for i, c := range checks {
		out[i] = tunnel.CheckResult{Name: c.Name, Error: err.Error()}
	}
	return out
}

// engineRunChecks is the checks job on MySQL and ClickHouse: the checks
// against the live database, read only.
func (j *backupJob) engineRunChecks(ctx context.Context) tunnel.BackupResult {
	return tunnel.BackupResult{OK: true, Checks: j.runEngineChecks(ctx, j.b.Name, j.b.Checks)}
}

// chBackupTables lists the tables (not views) a ClickHouse BACKUP zip
// holds for database db: metadata/<db>/<table>.sql whose statement does not
// make a view.
func chBackupTables(path string) ([]string, error) {
	z, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer z.Close()
	var out []string
	for _, f := range z.File {
		if !isCHTableMetadata(f.Name) {
			continue
		}
		rest := strings.TrimSuffix(strings.TrimPrefix(f.Name, "metadata/"), ".sql")
		_, file, _ := strings.Cut(rest, "/")
		name, err := chUnescapeFileName(file)
		if err != nil {
			return nil, err
		}
		r, err := f.Open()
		if err != nil {
			return nil, err
		}
		head := make([]byte, 64)
		n, _ := io.ReadFull(r, head)
		_ = r.Close()
		stmt := strings.ToUpper(string(head[:n]))
		if strings.Contains(stmt, " VIEW ") || strings.Contains(stmt, " DICTIONARY ") {
			continue
		}
		out = append(out, name)
	}
	return out, nil
}
