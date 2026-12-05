package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
)

/*
MySQL and MariaDB's Integrity and Events panels (see
tunnel/mysqlintegrity.go). Each read and change runs as the server's
administrator, on this session's schema only: a CHECK TABLE names only
tables the read listed there, and ALTER EVENT only an event it holds.
*/

func myIntegrityKind(kind string) bool {
	switch kind {
	case tunnel.AdminMySQLIntegrity, tunnel.AdminMySQLCheck, tunnel.AdminMySQLEvents, tunnel.AdminMySQLEventEnable:
		return true
	}
	return false
}

// mysqlCheckTimeout bounds one CHECK TABLE: a large table takes a while,
// and the person can cancel sooner.
const mysqlCheckTimeout = 2 * time.Hour

func (s *mysqlSession) integrity(ctx context.Context, req tunnel.PGRequest) error {
	op := req.Admin
	fail := func(msg string) error { return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Error: msg}) }
	if s.db.Level != tunnel.LevelDBA {
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "error", Code: "42501",
			Error: "checking tables and their events is DBA work; this session is at " + s.db.Level})
	}
	var text string
	if tunnel.MySQLAdminKind(op.Kind) {
		var err error
		if text, err = tunnel.MySQLAdminText(op, s.db.Name); err != nil {
			return fail(err.Error())
		}
		if op.Preview {
			b, _ := json.Marshal(PGAdminDone{SQL: text})
			return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b})
		}
	}
	timeout := 60 * time.Second
	if op.Kind == tunnel.AdminMySQLCheck {
		timeout = mysqlCheckTimeout
	}
	actx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	admin, err := adminConn(actx, s.f.cfg.Sockets, s.db)
	if err != nil {
		return fail(err.Error())
	}
	defer admin.close()

	switch op.Kind {
	case tunnel.AdminMySQLIntegrity:
		v, err := readMySQLIntegrity(actx, admin, s.db.Name)
		if err != nil {
			return fail(mysqlMessage(err))
		}
		b, _ := json.Marshal(v)
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b})
	case tunnel.AdminMySQLEvents:
		v, err := readMySQLEvents(actx, admin, s.db.Name)
		if err != nil {
			return fail(mysqlMessage(err))
		}
		b, _ := json.Marshal(v)
		return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b})
	}

	// A change names only what is in this schema now.
	if why := myIntegrityReach(actx, admin, s.db.Name, op); why != "" {
		return fail(why)
	}
	// Recorded before anything runs. No record, no change.
	if err := s.rec.write(tunnel.PGRecord{Kind: "admin", Request: req.ID, SQL: text, Approval: req.Approval}); err != nil {
		return fmt.Errorf("the recording failed: %w", err)
	}
	start := time.Now()
	failed := func(err error) error {
		msg := mysqlMessage(err)
		if ctx.Err() != nil {
			msg = "cancelled"
		}
		if rerr := s.rec.write(tunnel.PGRecord{Kind: "error", Request: req.ID, Error: msg, MS: time.Since(start).Milliseconds()}); rerr != nil {
			return rerr
		}
		return fail(msg)
	}
	var out any
	if op.Kind == tunnel.AdminMySQLCheck {
		rows, err := runMySQLCheck(actx, admin, text)
		if err != nil {
			return failed(err)
		}
		out = tunnel.MySQLCheckResult{SQL: text, Rows: rows, MS: time.Since(start).Milliseconds()}
	} else {
		if err := admin.exec(actx, text); err != nil {
			return failed(err)
		}
		out = PGAdminDone{SQL: text, Tag: myTag(text)}
	}
	ms := time.Since(start).Milliseconds()
	tag := myTag(text)
	if rerr := s.rec.write(tunnel.PGRecord{Kind: "done", Request: req.ID, Tag: tag, MS: ms}); rerr != nil {
		return rerr
	}
	b, _ := json.Marshal(out)
	return s.send(tunnel.PGAnswer{ID: req.ID, Type: "admin", Admin: b, Tag: tag, MS: ms})
}

// myIntegrityReach refuses a check of a table, or a change to an event,
// that is not in this schema.
func myIntegrityReach(ctx context.Context, a *mysqlAdmin, schema string, op *tunnel.PGAdminOp) string {
	switch op.Kind {
	case tunnel.AdminMySQLCheck:
		v, err := readMySQLIntegrity(ctx, a, schema)
		if err != nil {
			return mysqlMessage(err)
		}
		for _, t := range op.MyCheck.Tables {
			if !slices.ContainsFunc(v.Tables, func(h tunnel.MySQLTableHealth) bool { return h.Name == t }) {
				return t + " is not a table in " + schema
			}
		}
	case tunnel.AdminMySQLEventEnable:
		v, err := readMySQLEvents(ctx, a, schema)
		if err != nil {
			return mysqlMessage(err)
		}
		if !slices.ContainsFunc(v.Events, func(e tunnel.MySQLEvent) bool { return e.Name == op.MyEvent.Event }) {
			return op.MyEvent.Event + " is not an event in " + schema
		}
	}
	return ""
}

func readMySQLIntegrity(ctx context.Context, a *mysqlAdmin, schema string) (tunnel.MySQLIntegrity, error) {
	v := tunnel.MySQLIntegrity{Version: a.version, Tables: []tunnel.MySQLTableHealth{}}
	rows, err := a.db.QueryContext(ctx, `SELECT TABLE_NAME, COALESCE(ENGINE, ''), COALESCE(TABLE_ROWS, 0),
 COALESCE(DATA_LENGTH, 0) + COALESCE(INDEX_LENGTH, 0), TABLE_TYPE,
 COALESCE(DATE_FORMAT(CHECK_TIME, '%Y-%m-%dT%H:%i:%s'), ''), COALESCE(DATE_FORMAT(UPDATE_TIME, '%Y-%m-%dT%H:%i:%s'), '')
 FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? ORDER BY TABLE_NAME`, schema)
	if err != nil {
		return v, err
	}
	defer rows.Close()
	for rows.Next() {
		var t tunnel.MySQLTableHealth
		var typ string
		if err := rows.Scan(&t.Name, &t.Engine, &t.Rows, &t.Bytes, &typ, &t.Checked, &t.Updated); err != nil {
			return v, err
		}
		t.Kind = "table"
		if typ == "VIEW" {
			t.Kind = "view"
		}
		v.Tables = append(v.Tables, t)
	}
	if err := rows.Err(); err != nil {
		return v, err
	}
	// The admin's pool holds one connection, so the next read waits for
	// this one to let it go.
	rows.Close()
	var algo sql.NullString
	_ = a.db.QueryRowContext(ctx, "SELECT @@innodb_checksum_algorithm").Scan(&algo)
	v.InnoDBChecksums = algo.String
	return v, nil
}

// runMySQLCheck runs CHECK TABLE and reads its answer, one row per message.
func runMySQLCheck(ctx context.Context, a *mysqlAdmin, text string) ([]tunnel.MySQLCheckRow, error) {
	rows, err := a.db.QueryContext(ctx, text)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []tunnel.MySQLCheckRow{}
	for rows.Next() {
		var table, op, typ, msg sql.NullString
		if err := rows.Scan(&table, &op, &typ, &msg); err != nil {
			return nil, err
		}
		name := table.String
		if _, t, ok := strings.Cut(name, "."); ok {
			name = t
		}
		out = append(out, tunnel.MySQLCheckRow{Table: name, MsgType: strings.ToLower(typ.String), Text: msg.String})
	}
	return out, rows.Err()
}

func readMySQLEvents(ctx context.Context, a *mysqlAdmin, schema string) (tunnel.MySQLEvents, error) {
	v := tunnel.MySQLEvents{Events: []tunnel.MySQLEvent{}}
	if err := a.db.QueryRowContext(ctx, "SELECT @@event_scheduler").Scan(&v.Scheduler); err != nil {
		return v, err
	}
	rows, err := a.db.QueryContext(ctx, `SELECT EVENT_NAME, DEFINER, STATUS, EVENT_TYPE,
 COALESCE(CONCAT(INTERVAL_VALUE, ' ', INTERVAL_FIELD), ''), COALESCE(DATE_FORMAT(EXECUTE_AT, '%Y-%m-%d %H:%i:%s'), ''),
 COALESCE(DATE_FORMAT(STARTS, '%Y-%m-%d %H:%i:%s'), ''), COALESCE(DATE_FORMAT(ENDS, '%Y-%m-%d %H:%i:%s'), ''),
 COALESCE(DATE_FORMAT(LAST_EXECUTED, '%Y-%m-%dT%H:%i:%s'), ''), ON_COMPLETION, COALESCE(EVENT_DEFINITION, ''), EVENT_COMMENT
 FROM information_schema.EVENTS WHERE EVENT_SCHEMA = ? ORDER BY EVENT_NAME`, schema)
	if err != nil {
		return v, err
	}
	defer rows.Close()
	for rows.Next() {
		var e tunnel.MySQLEvent
		var typ, every, at string
		if err := rows.Scan(&e.Name, &e.Definer, &e.Status, &typ, &every, &at, &e.Starts, &e.Ends, &e.LastRun,
			&e.OnCompletion, &e.Body, &e.Comment); err != nil {
			return v, err
		}
		if strings.EqualFold(typ, "ONE TIME") {
			e.Schedule = "at " + at
		} else {
			e.Schedule = "every " + every
		}
		if r := []rune(e.Body); len(r) > 4000 {
			e.Body = string(r[:4000]) + "…"
		}
		v.Events = append(v.Events, e)
	}
	return v, rows.Err()
}
