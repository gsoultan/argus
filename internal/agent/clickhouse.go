package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gsoultan/caduceus/clickhouse"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
ClickHouse in the browser, through the tunnel.

	browser ──wss──▶ argus-control ──"clickhouse" stream──▶ agent ──▶ clickhouse-server on this server

The session speaks the Postgres session's frames, so the console's SQL
workspace, the recording and its verification are Postgres's. See
tunnel/clickhouse.go for the shape. The agent speaks ClickHouse's native TCP
protocol with caduceus's driver.

The agent signs in as ClickHouse's administrator on its own server for one
thing: giving the person their level's user (tunnel.ClickHouseUser) with a
one-time password, and shutting it again afterwards. The administrator is
the user and password in the admin file on this server (read for that one
connection, never stored or sent), or, without the file, ClickHouse's own
default user with no password, which a fresh install has.

The person's statements run on a connection signed in as their user, so what
they may do is what ClickHouse's GRANTs say, whatever the console or this
agent thought of a statement.

ClickHouse has no transactions, so there is nothing to keep across a cancel:
a cancel or the agent's own timeout ends the statement by closing its
connection, which ClickHouse notices and stops the query; the next statement
opens another. Settings made with SET and temporary tables went with it, and
the answer says so.
*/

// ClickHouseService is the tunnel service name.
const ClickHouseService = tunnel.ClickHouseService

// clickhouseMinMajor is the oldest ClickHouse whose users Argus manages:
// HOST NONE, CREATE USER IF NOT EXISTS and SHOW grants are all there.
const clickhouseMinMajor = 22

// ClickHouseConfig is the service's configuration.
type ClickHouseConfig struct {
	StoreConfig
	// AdminFile replaces tunnel.ClickHouseAdminFile when the entry names
	// none; tests use it.
	AdminFile string
}

// ClickHouse is the clickhouse service.
func ClickHouse(cfg ClickHouseConfig) TunnelService {
	log := cfg.Log
	if log == nil {
		log = slog.Default()
		cfg.Log = log
	}
	if cfg.MaxRequestsPerMinute <= 0 {
		cfg.MaxRequestsPerMinute = 120
	}
	f := &chFactory{cfg: cfg, uses: &userUse{}}
	return func(ctx context.Context, call *Call) {
		if call.GrantKeyErr != nil {
			call.Refuse(call.GrantKeyErr.Error())
			return
		}
		g, err := cfg.Verifier.Verify(call.GrantKey, call.Header.Grant)
		if err != nil {
			log.Warn("tunnel: refused a clickhouse session", "error", err)
			call.Refuse(err.Error())
			return
		}
		if !g.ForService(ClickHouseService) || g.DB == nil || g.DB.EngineOf() != tunnel.EngineClickHouse {
			log.Warn("tunnel: refused a clickhouse session on a grant for another service",
				"service", g.Service, "for", g.Email)
			call.Refuse(tunnel.ErrGrant{Reason: "it is not for clickhouse"}.Error())
			return
		}
		if why := chGrantProblem(*g.DB, g.Principal); why != "" {
			call.Refuse(why)
			return
		}
		idb := make([]byte, 16)
		if _, err := rand.Read(idb); err != nil {
			call.Refuse(err.Error())
			return
		}
		id := sessionUUID(idb)
		rec, err := newStmtRecorder(cfg.RecordDir, id)
		if err != nil {
			call.Refuse("the session could not be recorded, so it was not opened: " + err.Error())
			return
		}
		rec.parts = g.DB.AnswerParts
		octx, cancel := context.WithTimeout(ctx, 45*time.Second)
		s, err := f.open(octx, g, id)
		cancel()
		if err != nil {
			rec.discard()
			log.Warn("tunnel: clickhouse session refused", "database", g.DB.Name, "user", g.Principal,
				"for", g.Email, "error", err)
			call.Refuse(err.Error())
			return
		}
		if call.Accept(id) != nil {
			s.close(context.WithoutCancel(ctx))
			rec.discard()
			_ = call.Stream.Close()
			return
		}
		s.rec = rec
		log.Info("tunnel: clickhouse session opened", "database", g.DB.Name, "user", s.user,
			"level", g.DB.Level, "for", g.Email, "session", id, "version", s.version)
		s.serve(ctx, call.Stream)
		_ = call.Stream.Close()
	}
}

// chGrantProblem says why a grant does not say what to open, or "".
func chGrantProblem(db tunnel.GrantDB, principal string) string {
	switch {
	case !tunnel.ValidPersonalRole(principal):
		return "not a user Argus will sign in as: " + principal
	case tunnel.LevelRank(db.Level) == 0:
		return "unknown access level " + db.Level
	case db.Port <= 0 || db.Port > 65535 || !tunnel.ValidClickHouseDB(db.Name):
		return "the grant does not say what to open"
	case !tunnel.LocalLoopback(db.Host):
		return "ClickHouse must be on this server; " + db.Host + " is not"
	case db.ConfigPath != "" && !tunnel.ValidClickHouseAdminFile(db.ConfigPath):
		return "the admin file must be an absolute path to a .conf file"
	}
	return ""
}

type chFactory struct {
	cfg  ClickHouseConfig
	uses *userUse
	// mu serializes giving and taking users, so two sessions of one person
	// opening together cannot interleave a shut with an open.
	mu sync.Mutex
}

/* ── Admin sign-in ───────────────────────────────────────────────────── */

// chAdminCreds is what the admin file holds.
type chAdminCreds struct {
	user, pw string
	// backupDisk is the disk BACKUP writes to, as the server's
	// configuration names it; backupDir is the server's allowed folder for
	// File() backups. Both are optional: see backup_clickhouse.go.
	backupDisk, backupDir string
	// fromFile says the credentials came from a file, not the default user.
	fromFile bool
}

// readClickHouseAdmin reads the admin file: lines of key = value, # for a
// comment. The file must be private to its owner, like every secret the
// agent reads.
func readClickHouseAdmin(path string) (chAdminCreds, error) {
	c := chAdminCreds{fromFile: true}
	if !tunnel.ValidClickHouseAdminFile(path) {
		return c, fmt.Errorf("%s is not an admin file the agent will read", path)
	}
	st, err := os.Stat(path)
	if err != nil {
		return c, err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return c, fmt.Errorf("%s can be read by others; chmod 600 it, since it holds ClickHouse's admin password", path)
	}
	b, err := readFileLimited(path, 64<<10)
	if err != nil {
		return c, err
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == ';' || line[0] == '[' {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "user", "username":
			c.user = v
		case "password", "pass":
			c.pw = v
		case "backup_disk":
			c.backupDisk = v
		case "backup_dir":
			c.backupDir = v
		}
	}
	if c.user == "" {
		return c, fmt.Errorf("%s needs user = (and password = when the user has one)", path)
	}
	return c, sc.Err()
}

// chAdmin is an administrator's connection.
type chAdmin struct {
	conn    *clickhouse.Conn
	creds   chAdminCreds
	version string
}

func (a *chAdmin) close() { _ = a.conn.Close(context.Background()) }

func (a *chAdmin) exec(ctx context.Context, q string, args ...any) error {
	_, err := a.conn.Exec(ctx, q, args...)
	return err
}

// strings runs q and reads every row's columns as text.
func (a *chAdmin) strings(ctx context.Context, q string, args ...any) ([][]string, error) {
	t, err := chTable(ctx, a.conn, 100_000, q, args...)
	if err != nil {
		return nil, err
	}
	return t.Rows, nil
}

// chConnect opens one native connection to ClickHouse on this server.
func chConnect(ctx context.Context, host string, port int, user, pw, db string, settings map[string]string) (*clickhouse.Conn, error) {
	return clickhouse.ConnectConfig(ctx, &clickhouse.Config{Host: host, Port: port, User: user, Password: pw,
		Database: db, DialTimeout: 10 * time.Second, Settings: settings})
}

// chAdminConn signs in as ClickHouse's administrator on this server: the
// entry's admin file, or tunnel.ClickHouseAdminFile, or when neither file is
// there and the entry named none, the default user with no password.
func chAdminConn(ctx context.Context, host string, port int, file, defFile string) (*chAdmin, error) {
	named := file != ""
	if !named {
		file = defFile
		if file == "" {
			file = tunnel.ClickHouseAdminFile
		}
	}
	creds, err := readClickHouseAdmin(file)
	switch {
	case err == nil:
	case errors.Is(err, os.ErrNotExist) && !named:
		creds = chAdminCreds{user: "default"}
	case errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("ClickHouse needs an administrator to give people users, and %s does not exist: "+
			"put user = and password = for a user with access management in it, readable by root only", file)
	default:
		return nil, err
	}
	conn, err := chConnect(ctx, host, port, creds.user, creds.pw, "", nil)
	if err != nil {
		if !creds.fromFile {
			return nil, fmt.Errorf("the agent could not sign in to ClickHouse as its default user with no password (%s); "+
				"put user = and password = for a user with access management in %s, readable by root only",
				chMessage(err), file)
		}
		return nil, fmt.Errorf("ClickHouse refused the user in %s: %s", file, chMessage(err))
	}
	a := &chAdmin{conn: conn, creds: creds, version: conn.Server().Version()}
	if conn.Server().Major < clickhouseMinMajor {
		a.close()
		return nil, fmt.Errorf("ClickHouse %s is older than Argus manages users on; it needs %d.1 or later",
			a.version, clickhouseMinMajor)
	}
	return a, nil
}

/* ── Session ─────────────────────────────────────────────────────────── */

// chSession is one open session.
type chSession struct {
	f   *chFactory
	g   tunnel.Grant
	db  tunnel.GrantDB
	id  string
	rec *stmtRecorder
	log *slog.Logger

	user    string
	pw      string
	key     string
	version string

	conn    *clickhouse.Conn
	timeout time.Duration

	cmu   sync.Mutex
	curID uint32
	// stop ends the running statement: its connection is closed.
	stop context.CancelFunc
	// killed says the running statement was stopped by the agent: a cancel
	// or the timeout.
	killed string
}

func (f *chFactory) admin(ctx context.Context, db tunnel.GrantDB) (*chAdmin, error) {
	return chAdminConn(ctx, db.Host, db.Port, db.ConfigPath, f.cfg.AdminFile)
}

func (f *chFactory) open(ctx context.Context, g tunnel.Grant, id string) (*chSession, error) {
	db := *g.DB
	admin, err := f.admin(ctx, db)
	if err != nil {
		return nil, err
	}
	defer admin.close()
	s := &chSession{f: f, g: g, db: db, id: id, log: f.cfg.Log, version: admin.version,
		user:    tunnel.ClickHouseUser(g.Principal, db.Level),
		timeout: ms(db.StatementTimeoutMS, defaultStmtTimeout)}
	s.key = strconv.Itoa(db.Port) + "\x00" + s.user

	var exists uint64
	if err := admin.conn.QueryRow(ctx, "SELECT count() FROM system.databases WHERE name = {db:String}",
		clickhouse.Named("db", db.Name)).Scan(&exists); err != nil {
		return nil, fmt.Errorf("ClickHouse did not answer: %s", chMessage(err))
	}
	if exists == 0 {
		return nil, fmt.Errorf("ClickHouse on port %d has no database %s", db.Port, db.Name)
	}

	f.mu.Lock()
	err = s.giveUser(ctx, admin)
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if err := s.connect(ctx); err != nil {
		s.takeUser(context.WithoutCancel(ctx))
		return nil, err
	}
	return s, nil
}

// chOpenUserSQL are the statements that make the person's user for a level
// if it is new, set its grants to exactly the level's and let it in from
// this server with pw. ClickHouse keeps one password per user, so a second
// session of the same user shares the first one's.
func chOpenUserSQL(user, db, level, pw string) []string {
	who := tunnel.ClickHouseIdent(user)
	stmts := []string{
		"CREATE USER IF NOT EXISTS " + who + " IDENTIFIED WITH sha256_password BY " + tunnel.ClickHouseString(pw) + " HOST NONE",
		"REVOKE ALL ON *.* FROM " + who,
	}
	stmts = append(stmts, tunnel.ClickHouseGrantSQL(user, db, level)...)
	return append(stmts, "ALTER USER "+who+" IDENTIFIED WITH sha256_password BY "+tunnel.ClickHouseString(pw)+" HOST LOCAL")
}

// chShutSQL lets a user in from nowhere, with a password nobody knows.
func chShutSQL(user, pw string) string {
	return "ALTER USER " + tunnel.ClickHouseIdent(user) + " IDENTIFIED WITH sha256_password BY " +
		tunnel.ClickHouseString(pw) + " HOST NONE"
}

// giveUser makes the person's user ready for this session. Users Argus left
// open -- an agent that stopped mid-session -- are shut first.
func (s *chSession) giveUser(ctx context.Context, admin *chAdmin) error {
	s.sweep(ctx, admin)
	first := s.f.uses.add(s.key, 1) == 1
	pw, _, err := s.f.uses.password(s.key, sessionPassword)
	if err != nil {
		s.f.uses.add(s.key, -1)
		return err
	}
	s.pw = pw
	if !first {
		return nil
	}
	for _, q := range chOpenUserSQL(s.user, s.db.Name, s.db.Level, pw) {
		if err := admin.exec(ctx, q); err != nil {
			s.f.uses.add(s.key, -1)
			return fmt.Errorf("could not prepare your ClickHouse user %s: %s", s.user, chMessage(err))
		}
	}
	return nil
}

// sweep shuts Argus's users that may sign in from somewhere and have no live
// session on this agent, and stops their queries.
func (s *chSession) sweep(ctx context.Context, admin *chAdmin) {
	rows, err := admin.strings(ctx, `SELECT name FROM system.users
	WHERE startsWith(name, 'argus-') AND (length(host_ip) > 0 OR length(host_names) > 0
	  OR length(host_names_regexp) > 0 OR length(host_names_like) > 0) LIMIT 2000`)
	if err != nil {
		return
	}
	for _, r := range rows {
		u := r[0]
		if !tunnel.IsStoreUser(u) || s.f.uses.live(strconv.Itoa(s.db.Port)+"\x00"+u) {
			continue
		}
		pw, err := sessionPassword()
		if err != nil {
			return
		}
		_ = admin.exec(ctx, chShutSQL(u, pw))
		_ = admin.exec(ctx, "KILL QUERY WHERE user = {u:String} ASYNC", clickhouse.Named("u", u))
	}
}

// takeUser ends this session's hold on the user; the last one shuts it and
// stops its queries.
func (s *chSession) takeUser(ctx context.Context) {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	if s.f.uses.add(s.key, -1) > 0 {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	admin, err := s.f.admin(cctx, s.db)
	if err != nil {
		s.log.Error("clickhouse: could not shut a user after its session", "user", s.user, "error", err,
			"detail", "it is shut at the next session on this server")
		return
	}
	defer admin.close()
	pw, err := sessionPassword()
	if err == nil {
		err = admin.exec(cctx, chShutSQL(s.user, pw))
	}
	if err != nil {
		s.log.Error("clickhouse: could not shut a user after its session", "user", s.user, "error", err)
	}
	_ = admin.exec(cctx, "KILL QUERY WHERE user = {u:String} ASYNC", clickhouse.Named("u", s.user))
}

// settings are what every statement of the session runs with: the server
// stops a long statement itself, and a read session cannot change data or
// make temporary tables whatever its grants (readonly 2 still lets it set
// other settings).
func (s *chSession) settings() map[string]string {
	m := map[string]string{
		"max_execution_time": strconv.Itoa(max(1, int(s.timeout.Seconds()))),
	}
	if s.db.Level == tunnel.LevelRead {
		m["readonly"] = "2"
	}
	return m
}

// connect signs in as the person's user in the entry's database.
func (s *chSession) connect(ctx context.Context) error {
	c, err := chConnect(ctx, s.db.Host, s.db.Port, s.user, s.pw, s.db.Name, s.settings())
	if err != nil {
		return fmt.Errorf("could not sign in to ClickHouse as %s: %s", s.user, chMessage(err))
	}
	s.conn = c
	return nil
}

// ready makes sure the session has a connection: the last one may have been
// closed to stop a statement.
func (s *chSession) ready(ctx context.Context) error {
	if s.conn != nil && !s.conn.IsClosed() {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return s.connect(cctx)
}

func (s *chSession) close(ctx context.Context) {
	if s.conn != nil {
		_ = s.conn.Close(ctx)
	}
	s.takeUser(ctx)
}

// kill stops the running statement by closing its connection, which
// ClickHouse notices and stops the query.
func (s *chSession) kill(why string) {
	s.cmu.Lock()
	defer s.cmu.Unlock()
	if s.killed == "" {
		s.killed = why
	}
	if s.stop != nil {
		s.stop()
	}
}

func (s *chSession) send(a tunnel.PGAnswer) error {
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return s.rec.answer(b, func() ([]byte, error) {
		return json.Marshal(tunnel.PGAnswer{ID: a.ID, Type: "error", Error: tunnel.ErrAnswerTooLarge.Error()})
	})
}

func (s *chSession) serve(ctx context.Context, st tunnel.Stream) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	s.rec.attach(st)
	reason := "closed"
	defer func() {
		s.close(context.WithoutCancel(ctx))
		s.rec.close(reason)
		s.log.Info("tunnel: clickhouse session closed", "session", s.id, "user", s.user, "reason", reason)
	}()
	if s.rec.write(tunnel.PGRecord{Kind: "open", Actor: s.g.Email, Role: s.user,
		Level: s.db.Level, Grant: s.g.ID}) != nil {
		reason = "the recording failed"
		return
	}
	if s.send(tunnel.PGAnswer{Type: "ready", Role: s.user, Level: s.db.Level, Version: s.version,
		Session: s.id, ReadOnly: s.db.Level == tunnel.LevelRead, Via: "tcp"}) != nil {
		return
	}

	reqs := make(chan tunnel.PGRequest, maxQueuedRequests)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer stop()
		s.read(ctx, st, reqs)
	}()

	idle := secs(s.db.IdleTimeoutS, defaultIdleTimeout)
	deadline := time.NewTimer(secs(s.db.MaxSessionS, defaultMaxSession))
	defer deadline.Stop()
	idleT := time.NewTimer(idle)
	defer idleT.Stop()
	limiter := newRateLimit(s.f.cfg.MaxRequestsPerMinute, time.Minute)
	end := func(why string) {
		reason = why
		_ = s.send(tunnel.PGAnswer{Type: "closed", Error: why})
		stop()
		<-readerDone
	}
	for {
		select {
		case <-ctx.Done():
			<-readerDone
			return
		case <-deadline.C:
			end("the session reached its longest allowed length")
			return
		case <-idleT.C:
			end("the session was idle too long")
			return
		case req := <-reqs:
			idleT.Reset(idle)
			var err error
			switch req.Op {
			case "run":
				if !limiter.allow(time.Now()) {
					err = s.send(tunnel.PGAnswer{ID: req.ID, Type: "error",
						Error: "too many statements in a minute; wait a moment"})
					break
				}
				err = s.run(ctx, req)
			case "schema":
				err = s.schema(ctx, req)
			case "admin":
				if req.Admin != nil && req.Admin.Kind == tunnel.AdminClickHousePerf {
					err = s.perf(ctx, req)
					break
				}
				err = s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: "extensions and replication are Postgres's"})
			default:
				// check is Postgres's: the console treats this answer as an
				// agent without it and runs as before.
				err = s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: "unknown operation " + req.Op +
					" for ClickHouse"})
			}
			if err != nil {
				reason = err.Error()
				return
			}
		}
	}
}

// read takes requests off the stream. A cancel acts at once.
func (s *chSession) read(ctx context.Context, st tunnel.Stream, reqs chan<- tunnel.PGRequest) {
	fr := tunnel.NewFrameReader(st)
	for {
		typ, p, err := fr.Next()
		if err != nil || typ != tunnel.FramePGRequest {
			return
		}
		var req tunnel.PGRequest
		if json.Unmarshal(p, &req) != nil {
			return
		}
		if req.Op == "cancel" {
			s.cmu.Lock()
			running := s.curID != 0 && (req.ID == 0 || req.ID == s.curID)
			s.cmu.Unlock()
			if running {
				s.kill("cancelled")
			}
			continue
		}
		select {
		case reqs <- req:
		case <-ctx.Done():
			return
		default:
			_ = s.send(tunnel.PGAnswer{ID: req.ID, Type: "error",
				Error: "the session is busy; wait for the running statement or cancel it"})
		}
	}
}

// chTimeoutExceeded is ClickHouse's own stop at max_execution_time.
const chTimeoutExceeded = 159

// run executes one statement. An error return ends the session: the
// recording or the stream failed. A statement's own failure is an answer.
func (s *chSession) run(ctx context.Context, req tunnel.PGRequest) error {
	text := strings.TrimSpace(req.SQL)
	switch {
	case text == "":
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: "there is no statement to run"})
	case !tunnel.RecordedTextFits(text):
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: tunnel.ErrRecordTooLong.Error()})
	case !utf8.ValidString(text) || strings.IndexByte(text, 0) >= 0:
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: "the statement is not valid text"})
	}
	params, bad := tunnel.PGParamArgs(req.Params)
	if bad != "" {
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: bad})
	}
	query, bad := chPlaceholders(text, len(params))
	if bad != "" {
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: bad})
	}
	var args []any
	for i, p := range params {
		var v any
		if p != nil {
			v = string(p)
		}
		args = append(args, clickhouse.Named("p"+strconv.Itoa(i+1), v))
	}
	class := tunnel.ClassifySQL(text)
	if g := tunnel.GuardSQL(class, s.db.Name, req.Confirm); g != nil {
		if err := s.rec.write(tunnel.PGRecord{Kind: "stmt", Request: req.ID, SQL: text, Params: req.Params, Approval: req.Approval}); err != nil {
			return fmt.Errorf("the recording failed: %w", err)
		}
		if err := s.rec.write(tunnel.PGRecord{Kind: "error", Request: req.ID, Code: g.Code, Error: g.Reason}); err != nil {
			return err
		}
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Code: g.Code, Error: g.Reason, Guard: g})
	}
	maxRows := req.MaxRows
	if maxRows <= 0 {
		maxRows = tunnel.DefaultMaxRows
	}
	if s.db.MaxRows > 0 && maxRows > s.db.MaxRows {
		maxRows = s.db.MaxRows
	}
	maxRows = min(maxRows, tunnel.MaxRowsCeiling)

	// Recorded and sent before ClickHouse sees it. No record, no statement.
	if err := s.rec.write(tunnel.PGRecord{Kind: "stmt", Request: req.ID, SQL: text, Params: req.Params, Approval: req.Approval}); err != nil {
		if errors.Is(err, tunnel.ErrRecordTooLong) {
			return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: err.Error()})
		}
		return fmt.Errorf("the recording failed: %w", err)
	}
	if req.RowCap != nil && tunnel.ClickHouseWrites(text) {
		// ClickHouse cannot take a change back, so a change cannot be held
		// to the rows an approver saw counted.
		err := errors.New("ClickHouse cannot undo a change, so an approval that counted rows cannot hold it to them; ask for approval again")
		return s.failed(ctx, req.ID, err, 0, 0)
	}
	if err := s.ready(ctx); err != nil {
		return s.failed(ctx, req.ID, err, 0, 0)
	}

	rctx, rcancel := context.WithCancel(ctx)
	defer rcancel()
	s.cmu.Lock()
	s.curID, s.killed, s.stop = req.ID, "", rcancel
	s.cmu.Unlock()
	defer func() {
		s.cmu.Lock()
		s.curID, s.stop = 0, nil
		s.cmu.Unlock()
	}()
	// The server stops a statement at max_execution_time; this is for what
	// it does not stop, such as an INSERT waiting on a full queue.
	timer := time.AfterFunc(s.timeout+5*time.Second, func() { s.kill("the statement ran longer than the timeout") })
	defer timer.Stop()

	start := time.Now()
	rows, err := s.conn.Query(rctx, query, args...)
	if err != nil {
		return s.failed(ctx, req.ID, err, 0, time.Since(start).Milliseconds())
	}
	cols := rows.Columns()
	h := sha256.New()
	enc := tunnel.NewRowEncoder(req.ID)
	var (
		n         int64
		truncated bool
		sendErr   error
		whole     int
	)
	if len(cols) > 0 {
		sendErr = s.sendCols(req.ID, cols)
	}
	flush := func() {
		if enc.Rows() == 0 || sendErr != nil {
			return
		}
		h.Write(enc.Batch()[4:])
		sendErr = s.rec.frame(tunnel.FramePGRows, enc.Batch())
		enc.Reset()
	}
	vals := make([][]byte, len(cols))
	for sendErr == nil && rows.Next() {
		if n >= int64(maxRows) {
			truncated = true
			break
		}
		for i := range cols {
			vals[i] = chValueText(rows.Value(i), cols[i].Type)
		}
		if !enc.Fits(vals) {
			flush()
		}
		kept := enc.Add(vals)
		if req.Whole && kept != nil && sendErr == nil {
			flush()
			for col, k := range kept {
				v := vals[col]
				if len(v) > tunnel.MaxWholeValue || whole+len(v)-k > tunnel.MaxWholeResult {
					continue
				}
				whole += len(v) - k
				h.Write(v[k:])
				for _, b := range tunnel.PartAnswers(req.ID, n, col, v, k) {
					if sendErr == nil {
						sendErr = s.rec.frame(tunnel.FramePGAnswer, b)
					}
				}
			}
		}
		n++
		if enc.Full() {
			flush()
		}
	}
	flush()
	err = rows.Err()
	// Close reads what is left, or, past the row limit, tells the server
	// to stop; the connection stays.
	if cerr := rows.Close(); err == nil && !truncated {
		err = cerr
	}
	progress := rows.Progress()
	elapsed := time.Since(start).Milliseconds()
	if sendErr != nil {
		return sendErr
	}
	if err != nil {
		return s.failed(ctx, req.ID, err, n, elapsed)
	}
	verb := strings.ToUpper(class.Verb)
	tag := verb
	rowsOut := n
	if len(cols) > 0 {
		if verb == "" || !class.Writes {
			tag = "SELECT"
		}
		tag += " " + strconv.FormatInt(n, 10)
	} else {
		if w := int64(max(progress.WrittenRows, progress.InsertedRows)); w > 0 || verb == "INSERT" {
			rowsOut = w
			tag += " " + strconv.FormatInt(w, 10)
		}
		if tag == "" {
			tag = "OK"
		}
	}
	if err := s.rec.write(tunnel.PGRecord{Kind: "done", Request: req.ID, Tag: tag, Rows: rowsOut, MS: elapsed,
		ResultSHA256: hex.EncodeToString(h.Sum(nil)), Truncated: truncated}); err != nil {
		return err
	}
	return s.send(tunnel.PGAnswer{ID: req.ID, Type: "done", Tag: tag, Rows: rowsOut, MS: elapsed, Truncated: truncated})
}

// chMessage is ClickHouse's own message for an error, without the driver's
// "clickhouse: code N:" in front.
func chMessage(err error) string {
	var ex *clickhouse.Exception
	if errors.As(err, &ex) {
		return strings.TrimPrefix(ex.Message, ex.Name+": ")
	}
	return err.Error()
}

// failed records and answers a statement's failure. ClickHouse's own error
// is passed on as it is; a statement the agent stopped says why, and that
// the connection was opened again.
func (s *chSession) failed(ctx context.Context, id uint32, err error, rows, elapsed int64) error {
	a := tunnel.PGAnswer{ID: id, Type: "error", Error: err.Error(), MS: elapsed}
	s.cmu.Lock()
	killed := s.killed
	s.cmu.Unlock()
	var ex *clickhouse.Exception
	switch {
	case killed != "":
		a.Error, a.Code = "stopped: "+killed, "57014"
		a.Detail = "ClickHouse stops a statement when its connection closes; the session opened another, " +
			"so settings made with SET and temporary tables are gone"
	case errors.As(err, &ex):
		a.Error, a.Detail = chMessage(err), "ClickHouse error "+strconv.Itoa(int(ex.Code))
		if ex.Code == chTimeoutExceeded {
			a.Error, a.Code = "stopped: the statement ran longer than the timeout", "57014"
		}
	case ctx.Err() == nil && (s.conn == nil || s.conn.IsClosed()):
		a.Detail = "the connection to ClickHouse ended; the next statement opens another"
	}
	if rerr := s.rec.write(tunnel.PGRecord{Kind: "error", Request: id, Code: a.Code,
		Error: a.Error, MS: elapsed, Rows: rows}); rerr != nil {
		return rerr
	}
	return s.send(a)
}

func (s *chSession) sendCols(id uint32, cs []clickhouse.Column) error {
	cols := make([]tunnel.PGColumn, len(cs))
	for i, c := range cs {
		cols[i] = tunnel.PGColumn{Name: c.Name, Type: c.Type}
	}
	return s.send(tunnel.PGAnswer{ID: id, Type: "cols", Cols: cols})
}

/* ── Values as text ──────────────────────────────────────────────────── */

// chValueText writes a value the way clickhouse-client shows it: NULL as nil
// (the workspace shows it as NULL), strings as they are, dates by their
// type, arrays, maps and tuples in ClickHouse's own syntax with their
// strings quoted.
func chValueText(v any, typ string) []byte {
	if v == nil {
		return nil
	}
	if s, ok := v.(string); ok {
		return []byte(s)
	}
	return []byte(chText(v, typ, false))
}

// chTypeInner unwraps Nullable(...) and LowCardinality(...).
func chTypeInner(typ string) string {
	for {
		switch {
		case strings.HasPrefix(typ, "Nullable(") && strings.HasSuffix(typ, ")"):
			typ = typ[len("Nullable(") : len(typ)-1]
		case strings.HasPrefix(typ, "LowCardinality(") && strings.HasSuffix(typ, ")"):
			typ = typ[len("LowCardinality(") : len(typ)-1]
		default:
			return typ
		}
	}
}

// chTimeText writes a time by its column type: a Date as a day, a DateTime
// to the second, a DateTime64(p) with p digits.
func chTimeText(t time.Time, typ string) string {
	typ = chTypeInner(typ)
	switch {
	case strings.HasPrefix(typ, "Date32"), typ == "Date":
		return t.Format("2006-01-02")
	case strings.HasPrefix(typ, "DateTime64("):
		p, _ := strconv.Atoi(strings.TrimSpace(strings.TrimRight(strings.Split(strings.TrimPrefix(typ, "DateTime64("), ",")[0], ")")))
		if p > 0 && p <= 9 {
			return t.Format("2006-01-02 15:04:05." + strings.Repeat("0", p))
		}
	case strings.HasPrefix(typ, "DateTime"):
		return t.Format("2006-01-02 15:04:05")
	}
	if t.Nanosecond() != 0 {
		return t.Format("2006-01-02 15:04:05.999999999")
	}
	if t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 {
		return t.Format("2006-01-02")
	}
	return t.Format("2006-01-02 15:04:05")
}

// chText writes v; nested says it is inside an array, map or tuple, where
// strings and dates are quoted.
func chText(v any, typ string, nested bool) string {
	quote := func(s string) string {
		if nested {
			return tunnel.ClickHouseString(s)
		}
		return s
	}
	switch x := v.(type) {
	case nil:
		return "NULL"
	case string:
		return quote(x)
	case []byte:
		if !strings.HasPrefix(chTypeInner(typ), "Array(") {
			return quote(string(x))
		}
	case bool:
		return strconv.FormatBool(x)
	case float32:
		return strconv.FormatFloat(float64(x), 'g', -1, 32)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case time.Time:
		return quote(chTimeText(x, typ))
	case time.Duration:
		return x.String()
	case *big.Int:
		if x == nil {
			return "NULL"
		}
		return x.String()
	case netip.Addr:
		return quote(x.String())
	case fmt.Stringer:
		return quote(x.String())
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(rv.Int(), 10)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return strconv.FormatUint(rv.Uint(), 10)
	case reflect.Pointer:
		if rv.IsNil() {
			return "NULL"
		}
		return chText(rv.Elem().Interface(), typ, nested)
	case reflect.Slice, reflect.Array:
		inner := chTypeInner(typ)
		open, shut, elem := "[", "]", ""
		if _, ok := v.([]any); ok && strings.HasPrefix(inner, "Tuple(") {
			open, shut = "(", ")"
		}
		if strings.HasPrefix(inner, "Array(") && strings.HasSuffix(inner, ")") {
			elem = inner[len("Array(") : len(inner)-1]
		}
		parts := make([]string, rv.Len())
		for i := range parts {
			parts[i] = chText(rv.Index(i).Interface(), elem, true)
		}
		return open + strings.Join(parts, ",") + shut
	case reflect.Map:
		keys := rv.MapKeys()
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, chText(k.Interface(), "", true)+":"+chText(rv.MapIndex(k).Interface(), "", true))
		}
		slices.Sort(parts)
		return "{" + strings.Join(parts, ",") + "}"
	}
	return quote(fmt.Sprint(v))
}

// chTable runs q and reads its rows as text, at most limit of them.
func chTable(ctx context.Context, c *clickhouse.Conn, limit int, q string, args ...any) (*tunnel.PoolerTable, error) {
	rows, err := c.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := rows.Columns()
	t := &tunnel.PoolerTable{Cols: make([]string, len(cols)), Rows: [][]string{}}
	for i, c := range cols {
		t.Cols[i] = c.Name
	}
	for rows.Next() {
		if len(t.Rows) >= limit {
			break
		}
		r := make([]string, len(cols))
		for i := range cols {
			if v := rows.Value(i); v != nil {
				r[i] = string(chValueText(v, cols[i].Type))
			}
		}
		t.Rows = append(t.Rows, r)
	}
	return t, rows.Err()
}

// chPlaceholders turns the console's $1, $2 ... into ClickHouse's query
// parameters {p1:Nullable(String)}, which the server binds: a value is never
// written into the statement. Quoted text, quoted names and comments are
// left alone.
func chPlaceholders(s string, n int) (string, string) {
	if n == 0 {
		return s, ""
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			j := i + 1
			for j < len(s) {
				if s[j] == '\\' {
					j += 2
					continue
				}
				if s[j] == c {
					if j+1 < len(s) && s[j+1] == c {
						j += 2
						continue
					}
					break
				}
				j++
			}
			j = min(j+1, len(s))
			b.WriteString(s[i:j])
			i = j
		case c == '#' || (c == '-' && i+1 < len(s) && s[i+1] == '-'):
			j := strings.IndexByte(s[i:], '\n')
			if j < 0 {
				j = len(s) - i
			}
			b.WriteString(s[i : i+j])
			i += j
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			j := strings.Index(s[i+2:], "*/")
			if j < 0 {
				j = len(s) - i - 2
			} else {
				j += 2
			}
			b.WriteString(s[i : i+2+j])
			i += 2 + j
		case c == '$' && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9':
			j := i + 1
			for j < len(s) && s[j] >= '0' && s[j] <= '9' {
				j++
			}
			k, _ := strconv.Atoi(s[i+1 : j])
			if k < 1 || k > n {
				return "", fmt.Sprintf("$%d has no value", k)
			}
			b.WriteString("{p" + strconv.Itoa(k) + ":Nullable(String)}")
			i = j
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String(), ""
}

/* ── Object tree ─────────────────────────────────────────────────────── */

// Object tree queries, as the person's user. system.tables and
// system.columns show a user only what it holds some grant on.
const (
	chSchemasSQL = `SELECT name, (SELECT count() FROM system.tables WHERE database = {db:String} AND NOT is_temporary)
	FROM system.databases WHERE name = {db:String}`
	chObjectsSQL = `SELECT name,
	  multiIf(engine IN ('View', 'MaterializedView', 'LiveView', 'WindowView'), 'view', engine = 'Dictionary', 'dictionary', 'table'),
	  ifNull(toInt64(total_bytes), -1), ifNull(toInt64(total_rows), 0),
	  formatDateTime(metadata_modification_time, '%Y-%m-%dT%H:%i:%S'), engine
	FROM system.tables WHERE database = {db:String} AND NOT is_temporary
	ORDER BY 2, 1 LIMIT 5000`
	chColumnsSQL = `SELECT name, 'column',
	  concat(type, if(is_in_primary_key, ' · primary key', if(is_in_sorting_key, ' · sorting key', ''))), toInt64(position)
	FROM system.columns WHERE database = {db:String} AND table = {t:String}
	ORDER BY position LIMIT 2000`
	chCompletionSQL = `SELECT name, multiIf(engine IN ('View', 'MaterializedView', 'LiveView', 'WindowView'), 'view',
	  engine = 'Dictionary', 'dictionary', 'table')
	FROM system.tables WHERE database = {db:String} AND NOT is_temporary LIMIT 20000`
)

// schema answers the object tree and autocomplete. Not recorded: it reads
// the catalogue as the person's user and changes nothing.
func (s *chSession) schema(ctx context.Context, req tunnel.PGRequest) error {
	if err := s.ready(ctx); err != nil {
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: err.Error()})
	}
	qctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	name := s.db.Name
	dbArg := clickhouse.Named("db", name)
	var out []tunnel.PGObject
	var err error
	scan := func(q string, each func(r *clickhouse.Rows) error, args ...any) error {
		rows, err := s.conn.Query(qctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if err := each(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	switch req.Kind {
	case "schemas":
		err = scan(chSchemasSQL, func(r *clickhouse.Rows) error {
			var a string
			var d uint64
			if err := r.Scan(&a, &d); err != nil {
				return err
			}
			out = append(out, tunnel.PGObject{Name: a, Kind: "schema", Count: int64(d)})
			return nil
		}, dbArg)
	case "objects":
		err = scan(chObjectsSQL, func(r *clickhouse.Rows) error {
			o := tunnel.PGObject{}
			var size, count int64
			var engine string
			if err := r.Scan(&o.Name, &o.Kind, &size, &count, &o.Created, &engine); err != nil {
				return err
			}
			o.Count = count
			switch {
			case size >= 0 && o.Kind == "table":
				o.Detail = engine + " · " + prettyBytes(size)
			default:
				o.Detail = engine
			}
			out = append(out, o)
			return nil
		}, dbArg)
	case "columns":
		err = scan(chColumnsSQL, func(r *clickhouse.Rows) error {
			o := tunnel.PGObject{}
			var pos int64
			if err := r.Scan(&o.Name, &o.Kind, &o.Detail, &pos); err != nil {
				return err
			}
			out = append(out, o)
			return nil
		}, dbArg, clickhouse.Named("t", req.Object))
	case "completion":
		out = append(out, tunnel.PGObject{Schema: name, Name: name, Kind: "path", Detail: "1"},
			tunnel.PGObject{Schema: name, Name: name, Kind: "schema"})
		err = scan(chCompletionSQL, func(r *clickhouse.Rows) error {
			o := tunnel.PGObject{Schema: name}
			if err := r.Scan(&o.Name, &o.Kind); err != nil {
				return err
			}
			out = append(out, o)
			return nil
		}, dbArg)
	default:
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: "unknown schema request " + req.Kind})
	}
	if err != nil {
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: chMessage(err)})
	}
	return s.sendObjects(req.ID, out)
}

// sendObjects answers a schema request in parts under one frame each, as
// the Postgres session does.
func (s *chSession) sendObjects(id uint32, objs []tunnel.PGObject) error {
	start, size := 0, 0
	for i, o := range objs {
		b, _ := json.Marshal(o)
		n := len(b) + 1
		if size+n > schemaPartBudget && i > start {
			if err := s.send(tunnel.PGAnswer{ID: id, Type: "schema", Objects: objs[start:i], More: true}); err != nil {
				return err
			}
			start, size = i, 0
		}
		size += n
	}
	return s.send(tunnel.PGAnswer{ID: id, Type: "schema", Objects: objs[start:]})
}

/* ── Discover ────────────────────────────────────────────────────────── */

// discoverClickHouse lists the databases of a ClickHouse on this server,
// with their size on disk, leaving out ClickHouse's own.
func discoverClickHouse(ctx context.Context, d tunnel.GrantDiscover, defFile string) tunnel.DiscoverResult {
	admin, err := chAdminConn(ctx, d.Host, d.Port, d.ConfigPath, defFile)
	if err != nil {
		return tunnel.DiscoverResult{Error: err.Error()}
	}
	defer admin.close()
	rows, err := admin.strings(ctx, `SELECT d.name, toString(ifNull(p.b, 0))
	FROM system.databases d
	LEFT JOIN (SELECT database, sum(bytes_on_disk) b FROM system.parts WHERE active GROUP BY database) p ON p.database = d.name
	ORDER BY d.name`)
	if err != nil {
		return tunnel.DiscoverResult{Error: "ClickHouse did not answer: " + chMessage(err), Version: admin.version}
	}
	res := tunnel.DiscoverResult{OK: true, Version: admin.version}
	for _, r := range rows {
		// A test restore's throwaway copy is not a database to add.
		if tunnel.IsClickHouseSystemDB(r[0]) || strings.HasPrefix(r[0], tunnel.TestDBPrefix) {
			continue
		}
		if len(res.Databases) >= tunnel.MaxDiscovered {
			res.Truncated = true
			break
		}
		size, _ := strconv.ParseInt(r[1], 10, 64)
		res.Databases = append(res.Databases, tunnel.Discovered{Name: r[0], Bytes: size})
	}
	return res
}
