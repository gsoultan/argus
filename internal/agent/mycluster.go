package agent

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
The cluster steps for MySQL and MariaDB (tunnel/pgcluster.go has the whole),
run as the administrator, as every MySQL job is. A cluster is a primary and
replicas that replicate by GTID, so any replica can follow any other member
without knowing where in its binary log to start:

	probe    replica or primary, how many transactions it holds, whether its
	         replication threads run, how many replicas read its binary log
	promote  stop fetching, wait for the relay log to be applied, forget the
	         source, and take writes
	account  make this member's replication password, kept in a root-only
	         file beside the lease, and answer only its verifier
	grant    on the primary, make a member's account from its verifier
	         (CREATE USER … AS), which replication copies to every member
	follow   refuse writes and replicate from a new primary, by GTID, with
	         this member's own account
	rejoin   a fenced former primary: refuse writes, start it, and follow
	         the new primary, unless it holds transactions the new primary
	         never got (a crash before they reached a replica), which
	         following would silently keep apart
	slot     nothing: MySQL keeps no replication slots

fence stops the service, as for Postgres, after turning writes off where the
server still answers; start starts it.

Whether a member takes writes is read_only (and super_read_only on MySQL,
which also stops an administrator), set now and written to an option file
(myConfDirs) so that a restart keeps it: a replica, or a fenced primary, that
restarts comes up refusing writes. MariaDB has no SET PERSIST, and MySQL's
would outrank the option file, so it is not used and any persisted value is
reset.
*/

// myClusterAdmin is how a cluster step reaches the server.
var myClusterAdmin = func(ctx context.Context, c clusterLease) (*mysqlAdmin, error) {
	return adminConn(ctx, mysqlSockets, tunnel.GrantDB{Host: c.Host, Port: c.Port, ConfigPath: c.ConfigPath})
}

// myVersionNum is 8.0.46 as 80046 and 10.11.14-MariaDB as 101114.
func myVersionNum(v string) int {
	parts := strings.SplitN(strings.SplitN(v, "-", 2)[0], ".", 3)
	n := 0
	for i := range 3 {
		x := 0
		if i < len(parts) {
			x, _ = strconv.Atoi(parts[i])
		}
		n = n*100 + x
	}
	return n
}

// myReplicaStatus is the default channel's SHOW REPLICA STATUS row, or nil
// on a server that replicates from nothing.
func myReplicaStatus(ctx context.Context, c *sql.Conn, a *mysqlAdmin) (map[string]string, error) {
	q := "SHOW REPLICA STATUS"
	if myLegacy(a.version, a.mariaDB()) {
		q = "SHOW SLAVE STATUS"
	}
	rows, err := myShow(ctx, c, q)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		// MySQL lists named channels too; the cluster's is the default one.
		if pick(r, "Channel_Name", "Channel_name") == "" && pick(r, "Source_Host", "Master_Host") != "" {
			return r, nil
		}
	}
	return nil, nil
}

// myProbe reads the server for a cluster step, and the pid of mysqld.
func myProbe(ctx context.Context, a *mysqlAdmin) (tunnel.PGClusterProbe, int) {
	p := tunnel.PGClusterProbe{Running: true, Engine: "mysql", VersionNum: myVersionNum(a.version)}
	mariadb := a.mariaDB()
	if mariadb {
		p.Engine = "mariadb"
	}
	fail := func(err error) (tunnel.PGClusterProbe, int) {
		return tunnel.PGClusterProbe{Error: err.Error(), Engine: p.Engine, VersionNum: p.VersionNum}, 0
	}
	c, err := a.db.Conn(ctx)
	if err != nil {
		return fail(err)
	}
	defer c.Close()
	var pidFile string
	var ro int
	if err := c.QueryRowContext(ctx, "SELECT @@datadir, @@pid_file, @@read_only").Scan(&p.DataDir, &pidFile, &ro); err != nil {
		return fail(err)
	}
	p.ReadOnly = ro != 0
	st, err := myReplicaStatus(ctx, c, a)
	if err != nil {
		return fail(err)
	}
	p.InRecovery = st != nil
	if st != nil {
		p.Receiving = strings.EqualFold(pick(st, "Replica_IO_Running", "Slave_IO_Running"), "Yes") &&
			strings.EqualFold(pick(st, "Replica_SQL_Running", "Slave_SQL_Running"), "Yes")
		p.SenderHost = pick(st, "Source_Host", "Master_Host")
		p.SenderPort = int(pickInt(st, "Source_Port", "Master_Port"))
	}
	if mariadb {
		var cur string
		if err := c.QueryRowContext(ctx, "SELECT @@gtid_current_pos").Scan(&cur); err != nil {
			return fail(err)
		}
		pos, err := tunnel.ParseMariaPos(cur)
		if err != nil {
			return fail(err)
		}
		p.Executed, p.ReplayLSN = cur, pos.Count()
		p.ReceiveLSN = p.ReplayLSN
		// MariaDB writes GTIDs always; a replica must also use them.
		p.GTID = st == nil || !strings.EqualFold(pick(st, "Using_Gtid"), "No")
		if st != nil {
			if io, err := tunnel.ParseMariaPos(pick(st, "Gtid_IO_Pos")); err == nil {
				p.ReceiveLSN = max(p.ReceiveLSN, io.Count())
			}
		}
	} else {
		var mode, executed string
		if err := c.QueryRowContext(ctx, "SELECT @@GLOBAL.gtid_mode, @@GLOBAL.gtid_executed").Scan(&mode, &executed); err != nil {
			return fail(err)
		}
		set, err := tunnel.ParseGTIDSet(executed)
		if err != nil {
			return fail(err)
		}
		p.Executed, p.ReplayLSN = set.String(), set.Count()
		p.ReceiveLSN = p.ReplayLSN
		p.GTID = strings.EqualFold(mode, "ON") && (st == nil || pick(st, "Auto_Position") == "1")
		if st != nil {
			if got, err := tunnel.ParseGTIDSet(pick(st, "Retrieved_Gtid_Set")); err == nil {
				p.ReceiveLSN = set.Union(got).Count()
			}
		}
	}
	p.LSN = max(p.ReplayLSN, p.ReceiveLSN)
	_ = c.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE COMMAND IN ('Binlog Dump', 'Binlog Dump GTID')").
		Scan(&p.Streaming)
	return p, myPid(pidFile)
}

func myPid(file string) int {
	b, err := os.ReadFile(file)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

// myConfDirs are where MySQL and MariaDB packages read extra option files
// from, in the order tried: Debian and Ubuntu, then RPM systems.
var myConfDirs = []string{"/etc/mysql/conf.d", "/etc/my.cnf.d", "/etc/mysql/mariadb.conf.d", "/etc/mysql/mysql.conf.d"}

// myROFile is the option file that keeps a member read only across a restart.
const myROFile = "zz-argus-cluster-read-only.cnf"

// myReadOnlyFile writes or removes the option file. With no directory to
// write to, it does nothing: the setting then lasts until a restart.
func myReadOnlyFile(on, mysql bool) error {
	for _, d := range myConfDirs {
		if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
			continue
		}
		f := filepath.Join(d, myROFile)
		if !on {
			if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			continue
		}
		body := "# Written by the Argus agent: this server is a replica in an Argus cluster,\n" +
			"# or a former primary fenced by it. Argus removes this file when it promotes it.\n[mysqld]\nread_only = ON\n"
		if mysql {
			body += "super_read_only = ON\n"
		}
		return os.WriteFile(f, []byte(body), 0o644)
	}
	return nil
}

// myExecer is the admin's pool or a connection taken from it: with the
// admin's one connection held, a statement must go through that one.
type myExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// myReadOnly turns writes off or on, now and across a restart.
func myReadOnly(ctx context.Context, a *mysqlAdmin, x myExecer, on bool) error {
	exec := func(q string) error { _, err := x.ExecContext(ctx, q); return err }
	mysql := !a.mariaDB()
	if err := myReadOnlyFile(on, mysql); err != nil {
		return fmt.Errorf("keeping read_only across a restart: %w", err)
	}
	if mysql && myVersionNum(a.version) >= 80000 {
		_ = exec("RESET PERSIST IF EXISTS super_read_only")
		_ = exec("RESET PERSIST IF EXISTS read_only")
	}
	switch {
	case !mysql && on:
		return exec("SET GLOBAL read_only = ON")
	case !mysql:
		return exec("SET GLOBAL read_only = OFF")
	case on:
		// super_read_only ON turns read_only on too.
		return exec("SET GLOBAL super_read_only = ON")
	}
	// read_only OFF turns super_read_only off too.
	return exec("SET GLOBAL read_only = OFF")
}

/* ── Accounts ────────────────────────────────────────────────────────────── */

// myAccount is a member's replication account, kept on its server.
type myAccount struct {
	Account  string `json:"account"`
	Password string `json:"password"`
	Salt     string `json:"salt"`
}

func myAccountPath(dir string, port int) string {
	return filepath.Join(dir, strconv.Itoa(port)+".account.json")
}

// myAccountFor reads this member's account, making it the first time.
func myAccountFor(dir string, port int, account string) (myAccount, error) {
	path := myAccountPath(dir, port)
	var acc myAccount
	if b, err := os.ReadFile(path); err == nil && json.Unmarshal(b, &acc) == nil && acc.Account == account && acc.Password != "" {
		return acc, nil
	}
	acc = myAccount{Account: account, Password: randomFrom(cryptAlphabet, 32), Salt: randomFrom(cryptAlphabet, 20)}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return acc, err
	}
	b, _ := json.Marshal(acc)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return acc, err
	}
	return acc, os.Rename(tmp, path)
}

// myReadAccount is this member's account, or an error saying it has none.
func myReadAccount(dir string, port int) (myAccount, error) {
	var acc myAccount
	b, err := os.ReadFile(myAccountPath(dir, port))
	if err != nil || json.Unmarshal(b, &acc) != nil || acc.Password == "" {
		return acc, errors.New("this member has no replication account yet; Argus makes one when it makes the cluster")
	}
	return acc, nil
}

const cryptAlphabet = "./0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

func randomFrom(alphabet string, n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // never fails: crypto/rand aborts the process instead
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

// myVerifier is the account's verifier as a server of this kind stores it:
// mysql_native_password on MariaDB and before MySQL 8, caching_sha2_password
// on MySQL 8 and later.
func myVerifier(a *mysqlAdmin, acc myAccount) (string, error) {
	if a.mariaDB() || myVersionNum(a.version) < 80000 {
		return tunnel.MyNativeVerifier(acc.Password), nil
	}
	return tunnel.MySHA2Verifier(acc.Password, acc.Salt)
}

// myGrant makes or updates a member's account on the primary.
func myGrant(ctx context.Context, a *mysqlAdmin, account, verifier string) (string, error) {
	if !tunnel.ValidMyClusterAccount(account) || !tunnel.ValidMyVerifier(verifier) {
		return "", errors.New("not an account and verifier Argus makes")
	}
	user := tunnel.MySQLString(account) + "@'%'"
	auth := "IDENTIFIED WITH caching_sha2_password AS " + tunnel.MySQLString(verifier)
	switch {
	case strings.HasPrefix(verifier, "*") && a.mariaDB():
		auth = "IDENTIFIED BY PASSWORD " + tunnel.MySQLString(verifier)
	case strings.HasPrefix(verifier, "*"):
		auth = "IDENTIFIED WITH mysql_native_password AS " + tunnel.MySQLString(verifier)
	case a.mariaDB():
		return "", errors.New("MariaDB does not take a caching_sha2_password verifier; every member must run MariaDB")
	}
	for _, q := range []string{"CREATE USER IF NOT EXISTS " + user + " " + auth, "ALTER USER " + user + " " + auth,
		"GRANT REPLICATION SLAVE ON *.* TO " + user} {
		if err := a.exec(ctx, q); err != nil {
			return "", fmt.Errorf("%s: %w", strings.SplitN(q, " IDENTIFIED", 2)[0], err)
		}
	}
	return "account " + account + " can replicate from this server", nil
}

// myReplicaWords is the server's statement words: REPLICA, or SLAVE before
// MySQL 8.0.22 and MariaDB 10.5.1.
func myReplicaWords(a *mysqlAdmin) (replica string, legacy bool) {
	if myLegacy(a.version, a.mariaDB()) {
		return "SLAVE", true
	}
	return "REPLICA", false
}

// myPromoteWait is how long a promotion waits for the relay log to be applied.
var myPromoteWait = 5 * time.Minute

// myPromote makes a replica the primary.
func myPromote(ctx context.Context, a *mysqlAdmin) (string, error) {
	c, err := a.db.Conn(ctx)
	if err != nil {
		return "", err
	}
	defer c.Close()
	st, err := myReplicaStatus(ctx, c, a)
	if err != nil {
		return "", err
	}
	words, _ := myReplicaWords(a)
	if st == nil {
		if err := myReadOnly(ctx, a, c, false); err != nil {
			return "", err
		}
		return "already the primary", nil
	}
	// What has been fetched is applied before the source is forgotten, so
	// nothing this server received is lost with its relay log.
	if _, err := c.ExecContext(ctx, "STOP "+words+" IO_THREAD"); err != nil {
		return "", err
	}
	deadline := time.Now().Add(myPromoteWait)
	for {
		st, err = myReplicaStatus(ctx, c, a)
		if err != nil {
			return "", err
		}
		if st == nil || myApplied(st) {
			break
		}
		if !strings.EqualFold(pick(st, "Replica_SQL_Running", "Slave_SQL_Running"), "Yes") {
			return "", fmt.Errorf("the replica's SQL thread stopped before it applied what it had received: %s",
				pick(st, "Last_SQL_Error", "Last_Error"))
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("the relay log was not applied within %s", myPromoteWait)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	for _, q := range []string{"STOP " + words, "RESET " + words + " ALL"} {
		if _, err := c.ExecContext(ctx, q); err != nil {
			return "", fmt.Errorf("%s: %w", q, err)
		}
	}
	if err := myReadOnly(ctx, a, c, false); err != nil {
		return "", err
	}
	return "promoted", nil
}

// myApplied says the SQL thread has applied everything the IO thread read.
func myApplied(st map[string]string) bool {
	read := pick(st, "Source_Log_File", "Master_Log_File")
	exec := pick(st, "Relay_Source_Log_File", "Relay_Master_Log_File")
	return read == exec && pickInt(st, "Read_Source_Log_Pos", "Read_Master_Log_Pos") == pickInt(st, "Exec_Source_Log_Pos", "Exec_Master_Log_Pos")
}

// myFollowWait is how long follow waits for the IO thread to connect.
var myFollowWait = 30 * time.Second

// myFollow points this server at a new primary, by GTID, with its own
// account. A server that was a primary starts from its own position
// (MariaDB's current_pos), a replica from what it replicated (slave_pos).
func myFollow(ctx context.Context, a *mysqlAdmin, host string, port int, acc myAccount) (string, error) {
	c, err := a.db.Conn(ctx)
	if err != nil {
		return "", err
	}
	defer c.Close()
	st, err := myReplicaStatus(ctx, c, a)
	if err != nil {
		return "", err
	}
	if err := myReadOnly(ctx, a, c, true); err != nil {
		return "", err
	}
	words, legacy := myReplicaWords(a)
	h, u, pw := tunnel.MySQLString(host), tunnel.MySQLString(acc.Account), tunnel.MySQLString(acc.Password)
	change := fmt.Sprintf("CHANGE REPLICATION SOURCE TO SOURCE_HOST = %s, SOURCE_PORT = %d, SOURCE_USER = %s, SOURCE_PASSWORD = %s, "+
		"SOURCE_AUTO_POSITION = 1, GET_SOURCE_PUBLIC_KEY = 1", h, port, u, pw)
	switch {
	case a.mariaDB():
		pos := "slave_pos"
		if st == nil {
			pos = "current_pos"
		}
		change = fmt.Sprintf("CHANGE MASTER TO MASTER_HOST = %s, MASTER_PORT = %d, MASTER_USER = %s, MASTER_PASSWORD = %s, MASTER_USE_GTID = %s",
			h, port, u, pw, pos)
	case legacy:
		change = fmt.Sprintf("CHANGE MASTER TO MASTER_HOST = %s, MASTER_PORT = %d, MASTER_USER = %s, MASTER_PASSWORD = %s, MASTER_AUTO_POSITION = 1",
			h, port, u, pw)
	}
	if st != nil {
		if _, err := c.ExecContext(ctx, "STOP "+words); err != nil {
			return "", fmt.Errorf("STOP %s: %w", words, err)
		}
	}
	// The statement holds the password: an error names only its verb.
	if _, err := c.ExecContext(ctx, change); err != nil {
		return "", fmt.Errorf("pointing at %s:%d: %w", host, port, err)
	}
	if _, err := c.ExecContext(ctx, "START "+words); err != nil {
		return "", fmt.Errorf("START %s: %w", words, err)
	}
	deadline := time.Now().Add(myFollowWait)
	for {
		st, err = myReplicaStatus(ctx, c, a)
		if err != nil {
			return "", err
		}
		if st != nil && strings.EqualFold(pick(st, "Replica_IO_Running", "Slave_IO_Running"), "Yes") &&
			strings.EqualFold(pick(st, "Replica_SQL_Running", "Slave_SQL_Running"), "Yes") {
			return fmt.Sprintf("following %s:%d", host, port), nil
		}
		if time.Now().After(deadline) {
			why := "not connected"
			if st != nil {
				why = strings.TrimSpace(pick(st, "Last_IO_Error") + " " + pick(st, "Last_SQL_Error"))
			}
			return "", fmt.Errorf("pointed at %s:%d, but it did not connect within %s: %s", host, port, myFollowWait, why)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// myErrant is what this server holds that the new primary, at executed,
// lacks, in words; empty when it lacks nothing.
func myErrant(p tunnel.PGClusterProbe, executed string) (string, error) {
	if p.Engine == "mariadb" {
		mine, err := tunnel.ParseMariaPos(p.Executed)
		if err != nil {
			return "", err
		}
		theirs, err := tunnel.ParseMariaPos(executed)
		if err != nil {
			return "", err
		}
		return strings.Join(mine.Ahead(theirs), "; "), nil
	}
	mine, err := tunnel.ParseGTIDSet(p.Executed)
	if err != nil {
		return "", err
	}
	theirs, err := tunnel.ParseGTIDSet(executed)
	if err != nil {
		return "", err
	}
	d := mine.Minus(theirs)
	if d.Count() == 0 {
		return "", nil
	}
	return fmt.Sprintf("%d transactions (%s)", d.Count(), d), nil
}
