package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/tunnel"
	"github.com/gsoultan/caduceus"
)

/*
Approval for each statement on a production database. See migration 046 and
internal/tunnel/approval.go for which statements.

	POST /api/v1/databases/{id}/statements             ask: the statements, exactly as they will run
	GET  /api/v1/databases/{id}/statements/{request}   how the ask stands

The ask is an ordinary access request (principal db:statement), so it waits
in Approvals beside the others, alerts whoever may decide it, and cannot be
decided by the person who asked. Once approved, each of its statements may run
once, within the hour, from that person's session on that database: the relay
compares the statement and its values with what was approved (by digest),
marks it used and only then passes it to the agent, which records the
approval's id with the statement.
*/

const (
	// statementApprovalMin is how long an approval stays usable.
	statementApprovalMin = 60
	maxApprovalItems     = 500
	maxApprovalSQL       = 100000
	maxApprovalTotal     = 2 << 20
	// maxApprovalSummary holds the per-table counts and a preview of 20 rows
	// a statement, cut to 200 characters a value, for a few statements.
	maxApprovalSummary = 512 << 10
	statementPrincipal = "db:statement"
)

// StatementItem is one statement of an ask.
type StatementItem struct {
	SQL    string    `json:"sql"`
	Params []*string `json:"params,omitempty"`
	// Rows is how many rows the dry run counted when it was asked for, and
	// the most it may change once approved. Nil is a statement that does not
	// count rows, or one asked for without a dry run.
	Rows *int64 `json:"rows,omitempty"`
	Used bool   `json:"used,omitempty"`
}

// StatementAsk is what a db:statement request is for, for the approver's
// card and the asker's wait.
type StatementAsk struct {
	RequestID    string `json:"requestId"`
	DatabaseID   string `json:"databaseId"`
	DatabaseName string `json:"databaseName"`
	// DatabaseLabel is its environment: production, staging or development.
	DatabaseLabel string          `json:"databaseLabel,omitempty"`
	Items         []StatementItem `json:"items"`
	Summary       json.RawMessage `json:"summary,omitempty"`
	State         string          `json:"state"`
	ExpiresAt     *time.Time      `json:"expiresAt,omitempty"`
	DecidedBy     *string         `json:"decidedBy,omitempty"`
	Note          *string         `json:"note,omitempty"`
}

var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// errNoApproval is a statement's approval not standing; its text says why.
type errNoApproval struct{ why string }

func (e errNoApproval) Error() string { return e.why }

// CreateStatementAsk files a request to run items on db.
func (s *Store) CreateStatementAsk(ctx context.Context, email string, db Database, items []StatementItem,
	summary json.RawMessage, justification string) (AccessRequest, error) {
	justification = strings.TrimSpace(justification)
	if len(justification) < 20 {
		return AccessRequest{}, ErrInvalidDatabase{"say why, in at least 20 characters; the approver reads it"}
	}
	if len(items) == 0 || len(items) > maxApprovalItems {
		return AccessRequest{}, ErrInvalidDatabase{fmt.Sprintf("ask for 1 to %d statements at a time", maxApprovalItems)}
	}
	total := 0
	for _, it := range items {
		if strings.TrimSpace(it.SQL) == "" || len(it.SQL) > maxApprovalSQL {
			return AccessRequest{}, ErrInvalidDatabase{fmt.Sprintf("each statement is 1 to %d characters", maxApprovalSQL)}
		}
		total += len(it.SQL)
		if it.Rows != nil && *it.Rows < 0 {
			return AccessRequest{}, ErrInvalidDatabase{"a statement's row count cannot be negative"}
		}
		for _, p := range it.Params {
			if p != nil {
				total += len(*p)
			}
		}
	}
	if total > maxApprovalTotal {
		return AccessRequest{}, ErrInvalidDatabase{"the statements are too long to ask for at once"}
	}
	if len(summary) > maxApprovalSummary {
		return AccessRequest{}, ErrInvalidDatabase{"the dry run's summary is too long to keep with the ask"}
	}
	if len(summary) == 0 || !json.Valid(summary) {
		summary = json.RawMessage(`{}`)
	}

	tx, err := s.db(ctx).Begin(ctx)
	if err != nil {
		return AccessRequest{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	r := AccessRequest{RequesterEmail: email, AssetHostnames: []string{db.Hostname}, Principal: statementPrincipal,
		Justification: justification, DurationMinutes: statementApprovalMin, State: "pending"}
	if err := tx.QueryRow(ctx, `
		INSERT INTO access_requests
			(requester_email, asset_hostnames, principal, justification,
			 duration_minutes, state, break_glass, database_id)
		VALUES ($1,$2,$3,$4,$5,'pending',false,$6::uuid)
		RETURNING id::text, created_at`,
		r.RequesterEmail, r.AssetHostnames, r.Principal, r.Justification, r.DurationMinutes, db.ID).
		Scan(&r.ID, &r.CreatedAt); err != nil {
		return r, fmt.Errorf("create request: %w", err)
	}
	var sid string
	if err := tx.QueryRow(ctx, `
		INSERT INTO database_statements (request_id, database_id, requester_email, summary)
		VALUES ($1::uuid, $2::uuid, $3, $4::jsonb) RETURNING id::text`,
		r.ID, db.ID, email, string(summary)).Scan(&sid); err != nil {
		return r, fmt.Errorf("create statement ask: %w", err)
	}
	for n, it := range items {
		params := it.Params
		if params == nil {
			params = []*string{}
		}
		p, _ := json.Marshal(params)
		if _, err := tx.Exec(ctx, `
			INSERT INTO database_statement_items (statement_id, seq, sql, params, digest, row_cap)
			VALUES ($1::uuid, $2, $3, $4::jsonb, $5, $6)`,
			sid, n, it.SQL, string(p), tunnel.StatementDigest(it.SQL, it.Params), it.Rows); err != nil {
			return r, fmt.Errorf("create statement ask: %w", err)
		}
	}
	return r, tx.Commit(ctx)
}

// StatementAsks reads what the db:statement requests ids are for.
func (s *Store) StatementAsks(ctx context.Context, ids []string) (map[string]*StatementAsk, error) {
	out := map[string]*StatementAsk{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.db(ctx).Query(ctx, `
		SELECT r.id::text, s.database_id::text, coalesce(d.dbname, ''), coalesce(d.label, ''), s.summary::text, r.state,
		       r.expires_at, r.decided_by_email, r.decision_note,
		       i.sql, i.params::text, i.row_cap, i.used_at IS NOT NULL
		FROM access_requests r
		JOIN database_statements s ON s.request_id = r.id
		LEFT JOIN databases d ON d.id = s.database_id
		JOIN database_statement_items i ON i.statement_id = s.id
		WHERE r.id = ANY($1::uuid[])
		ORDER BY r.id, i.seq`, ids)
	if err != nil {
		return nil, fmt.Errorf("statement asks: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var a StatementAsk
		var summary, params string
		var it StatementItem
		if err := rows.Scan(&a.RequestID, &a.DatabaseID, &a.DatabaseName, &a.DatabaseLabel, &summary, &a.State,
			&a.ExpiresAt, &a.DecidedBy, &a.Note, &it.SQL, &params, &it.Rows, &it.Used); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(params), &it.Params)
		cur := out[a.RequestID]
		if cur == nil {
			a.Summary = json.RawMessage(summary)
			a.Items = []StatementItem{}
			cur = &a
			out[a.RequestID] = cur
		}
		cur.Items = append(cur.Items, it)
	}
	return out, rows.Err()
}

// UseStatementApproval marks the approved statement used, or says why it
// cannot run. Each approved statement runs once. It returns the most rows
// the statement may change, or nil for no cap.
func (s *Store) UseStatementApproval(ctx context.Context, requestID, email, dbID string, sql string, params []*string) (*int64, error) {
	if !uuidRE.MatchString(requestID) {
		return nil, errNoApproval{"that approval does not exist"}
	}
	digest := tunnel.StatementDigest(sql, params)
	var n int
	var rowCap *int64
	err := s.db(ctx).QueryRow(ctx, `
		UPDATE database_statement_items i SET used_at = now()
		WHERE (i.statement_id, i.seq) = (
			SELECT i2.statement_id, i2.seq
			FROM database_statement_items i2
			JOIN database_statements s ON s.id = i2.statement_id
			JOIN access_requests r ON r.id = s.request_id
			WHERE r.id = $1::uuid AND r.principal = 'db:statement' AND r.state = 'approved'
			  AND r.expires_at > now() AND lower(s.requester_email) = lower($2)
			  AND s.database_id = $3::uuid AND i2.digest = $4 AND i2.used_at IS NULL
			ORDER BY i2.seq LIMIT 1
			FOR UPDATE OF i2)
		  AND i.used_at IS NULL
		RETURNING i.seq, i.row_cap`, requestID, email, dbID, digest).Scan(&n, &rowCap)
	if err == nil {
		return rowCap, nil
	}
	if !errors.Is(err, caduceus.ErrNoRows) {
		return nil, fmt.Errorf("checking the approval: %w", err)
	}
	// Why not, in words.
	var state, requester, db string
	var expires *time.Time
	var matching, unused int
	err = s.db(ctx).QueryRow(ctx, `
		SELECT r.state, s.requester_email, s.database_id::text, r.expires_at,
		       count(*) FILTER (WHERE i.digest = $2),
		       count(*) FILTER (WHERE i.digest = $2 AND i.used_at IS NULL)
		FROM access_requests r
		JOIN database_statements s ON s.request_id = r.id
		JOIN database_statement_items i ON i.statement_id = s.id
		WHERE r.id = $1::uuid
		GROUP BY r.state, s.requester_email, s.database_id, r.expires_at`, requestID, digest).
		Scan(&state, &requester, &db, &expires, &matching, &unused)
	switch {
	case errors.Is(err, caduceus.ErrNoRows):
		return nil, errNoApproval{"that approval does not exist"}
	case err != nil:
		return nil, fmt.Errorf("checking the approval: %w", err)
	case !strings.EqualFold(requester, email) || db != dbID:
		return nil, errNoApproval{"that approval is for someone else's statement"}
	case state == "pending":
		return nil, errNoApproval{"the approval is still waiting for a decision"}
	case state == "denied":
		return nil, errNoApproval{"the approval was denied"}
	case state == "cancelled":
		return nil, errNoApproval{"the ask was cancelled; ask again"}
	case state != "approved" || expires == nil || !expires.After(time.Now()):
		return nil, errNoApproval{"the approval has expired; ask again"}
	case matching == 0:
		return nil, errNoApproval{"this statement is not the one that was approved; it changed after the ask, so ask again"}
	case unused == 0:
		return nil, errNoApproval{"this statement already ran under that approval; each approved statement runs once"}
	}
	return nil, errNoApproval{"the approval does not cover this statement"}
}

type statementAskInput struct {
	Items         []StatementItem `json:"items"`
	Summary       json.RawMessage `json:"summary"`
	Justification string          `json:"justification"`
}

// POST /api/v1/databases/{id}/statements
func (a *API) postStatementAsk(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	var in statementAskInput
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Opening a database to anywhere, and making a role a superuser, wait
	// for approval on every database, so they may be asked for where
	// nothing else is.
	if !db.WritesNeedApproval() && !opensToAnywhere(in.Items) && !makesSuperuser(in.Items) && !makesDBOwner(db, in.Items) && !hbaAlwaysWaits(db, in.Items) {
		writeErr(w, http.StatusBadRequest, "statements on "+db.Name+" run without approval")
		return
	}
	for i := range in.Items {
		in.Items[i].Used = false
	}
	req, err := a.store.CreateStatementAsk(r.Context(), email, db, in.Items, in.Summary, in.Justification)
	if err != nil {
		a.dbErr(w, "statement approval", err)
		return
	}
	what := "1 statement"
	if len(in.Items) != 1 {
		what = itoa(len(in.Items)) + " statements"
	}
	a.auditDB(r.Context(), "db.statement_requested", "notice", email, db.Hostname,
		fmt.Sprintf("Asked to run %s on %s (%s): %s. Waiting for an approver (request %s).",
			what, db.Name, db.Label, req.Justification, req.ID))
	if !a.approveAskByPolicy(r.Context(), req, db, in.Items) {
		a.alertRequestWaiting(r.Context(), req)
		a.alertEditorsWaiting(r.Context(), db, req, in.Summary)
	}
	asks, err := a.store.StatementAsks(r.Context(), []string{req.ID})
	if err != nil || asks[req.ID] == nil {
		a.fail(w, "statement approval", err)
		return
	}
	writeJSON(w, http.StatusCreated, asks[req.ID])
}

// GET /api/v1/databases/{id}/statements/{request}
func (a *API) getStatementAsk(w http.ResponseWriter, r *http.Request, email string, db Database, _ string) {
	id := r.PathValue("request")
	if !uuidRE.MatchString(id) {
		writeErr(w, http.StatusNotFound, "no such approval")
		return
	}
	asks, err := a.store.StatementAsks(r.Context(), []string{id})
	if err != nil {
		a.fail(w, "statement approval", err)
		return
	}
	ask := asks[id]
	if ask == nil || ask.DatabaseID != db.ID {
		writeErr(w, http.StatusNotFound, "no such approval")
		return
	}
	var requester string
	if err := a.store.db(r.Context()).QueryRow(r.Context(),
		`SELECT requester_email FROM access_requests WHERE id = $1::uuid`, id).Scan(&requester); err != nil ||
		!strings.EqualFold(requester, email) {
		writeErr(w, http.StatusNotFound, "no such approval")
		return
	}
	if ask.State == "approved" && ask.ExpiresAt != nil && !ask.ExpiresAt.After(time.Now()) {
		ask.State = "expired"
	}
	writeJSON(w, http.StatusOK, ask)
}

// approvalWhy is what a refusal says about why db's changes wait.
func approvalWhy(db Database) string {
	if db.Label == "production" && db.Policy.WriteApproval == nil {
		return " is production"
	}
	return " asks for approval of changes"
}

// statementGate decides, in the relay, whether a run request on db may pass
// to the agent. It returns the refusal to answer with, or nil.
//
// It also sets req.RowCap from the approval the statement runs under, and
// clears whatever the browser sent there.
func (a *API) statementGate(ctx context.Context, email string, db Database, level string, req *tunnel.PGRequest) *tunnel.PGAnswer {
	req.RowCap = nil
	if req.Op == "admin" && req.Admin != nil && req.Admin.Kind == tunnel.AdminNetworkSet {
		return a.pgNetworkGate(ctx, email, db, req)
	}
	if req.Op == "admin" && req.Admin != nil && req.Admin.Kind == tunnel.AdminHBASet {
		return a.pgHBAGate(ctx, email, db, req)
	}
	if req.Op == "admin" && req.Admin != nil && tunnel.PGRoleKind(req.Admin.Kind) {
		return a.pgRoleGate(ctx, email, db, req)
	}
	if req.Op == "admin" && req.Admin != nil && tunnel.MSSQLAdminKind(req.Admin.Kind) {
		return a.mssqlAdminGate(ctx, email, db, req)
	}
	if req.Op == "admin" && req.Admin != nil && tunnel.MySQLAdminKind(req.Admin.Kind) {
		return a.mysqlAdminGate(ctx, email, db, req)
	}
	if req.Op == "admin" && req.Admin != nil && req.Admin.Kind == tunnel.AdminSubscriptionSkip {
		return a.pgSkipGate(ctx, email, db, req)
	}
	if req.Op == "admin" && req.Admin != nil && req.Admin.Kind == tunnel.AdminSettingsSet {
		return a.pgSettingsGate(ctx, email, db, req)
	}
	if req.Op == "admin" && req.Admin != nil && req.Admin.Kind == tunnel.AdminExtensionSetup {
		return a.pgExtensionSetupGate(ctx, email, db, req)
	}
	if req.Op == "admin" && req.Admin != nil && tunnel.PGConnsKind(req.Admin.Kind) {
		return a.pgConnsGate(ctx, email, db, req)
	}
	if req.Op == "admin" && req.Admin != nil && (req.Admin.Kind == tunnel.AdminSlotDrop || req.Admin.Kind == tunnel.AdminSlotCreate) {
		return a.pgSlotGate(ctx, email, db, req)
	}
	if req.Op != "run" || !db.WritesNeedApproval() || level == "" || level == tunnel.LevelRead {
		return nil
	}
	c := tunnel.ClassifySQL(req.SQL)
	// An approver approves a statement's text, which does not say that the
	// tables go without a copy; where changes wait for approval, Trash
	// always keeps one.
	if tunnel.TruncateNoCopy(c, db.Name, req.Confirm) {
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNoCopy,
			Error: db.Name + approvalWhy(db) + ", so a TRUNCATE there always keeps a copy in Trash. Empty the tables in smaller sets."}
	}
	if db.Engine == tunnel.EngineMSSQL {
		// A T-SQL batch is many statements with nothing between them; the
		// first word alone would call "SELECT 1 DELETE FROM t" a read.
		if !tunnel.MSSQLWrites(req.SQL) {
			return nil
		}
	} else if db.Engine == tunnel.EngineClickHouse {
		// DESCRIBE, EXISTS and CHECK TABLE read.
		if !tunnel.ClickHouseWrites(req.SQL) {
			return nil
		}
	} else if !tunnel.NeedsApproval(c, req.SQL) {
		return nil
	}
	// The agent refuses what its guard stops, so nothing is used up on it;
	// the person confirms first, then asks.
	if tunnel.GuardSQL(c, db.Name, req.Confirm) != nil {
		return nil
	}
	if req.Approval == "" {
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval,
			Error: db.Name + approvalWhy(db) + ": a statement that changes it runs once someone else approves it"}
	}
	rowCap, err := a.store.UseStatementApproval(ctx, req.Approval, email, db.ID, req.SQL, req.Params)
	if err == nil {
		req.RowCap = rowCap
		return nil
	}
	var why errNoApproval
	if !errors.As(err, &why) {
		a.log.Error("checking a statement approval failed", "database", db.Name, "email", email, "error", err)
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval,
			Error: "could not check the approval; try again"}
	}
	return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval, Error: why.why}
}

// pgNetworkGate decides whether a change of which machines can connect to a
// Postgres or MySQL may pass: after approval where the database's changes wait, and
// always after approval when it opens Postgres to anywhere. The approval is
// for the change's own text, which the agent records.
func (a *API) pgNetworkGate(ctx context.Context, email string, db Database, req *tunnel.PGRequest) *tunnel.PGAnswer {
	op := req.Admin
	if op.Preview {
		return nil
	}
	if err := tunnel.ValidatePGNetwork(op); err != nil {
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Error: err.Error()}
	}
	text := tunnel.NetworkText(db.Engine, *op)
	always := tunnel.PGAlwaysApproval(op)
	if !db.WritesNeedApproval() && !always {
		req.Approval = ""
		a.auditDB(ctx, "db.network_change", "notice", email, db.Hostname,
			"Changed which machines can connect to "+db.Noun()+" "+db.Hostname+": "+oneLine(text)+".")
		return nil
	}
	if req.Approval == "" {
		why := db.Name + approvalWhy(db)
		if always && !db.WritesNeedApproval() {
			why = "opening " + db.Hostname + " to anywhere"
		}
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval,
			Error: why + ": this change runs once someone else approves it", Approve: text}
	}
	if _, err := a.store.UseStatementApproval(ctx, req.Approval, email, db.ID, text, nil); err != nil {
		var why errNoApproval
		if errors.As(err, &why) {
			return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval, Error: why.why}
		}
		a.log.Error("checking a network approval failed", "database", db.Name, "email", email, "error", err)
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval, Error: "could not check the approval; try again"}
	}
	a.auditDB(ctx, "db.network_change", "notice", email, db.Hostname,
		"Changed which machines can connect to "+db.Noun()+" "+db.Hostname+" under approval "+req.Approval+": "+oneLine(text)+".")
	return nil
}

// pgHBAGate decides whether a change of pg_hba.conf's rules may pass. Who
// signs in to Postgres, and how, is never a quiet change: on production it
// always waits for someone else to approve it, whatever the database's own
// rules say of other changes, and so does a rule that lets a machine off the
// server in with no password, on every database. Elsewhere it waits where
// the database's changes wait. The approval is for the rules as the file
// will hold them, in order, which is what the agent records.
func (a *API) pgHBAGate(ctx context.Context, email string, db Database, req *tunnel.PGRequest) *tunnel.PGAnswer {
	op := req.Admin
	if op.Preview {
		return nil
	}
	if db.Engine != "" && db.Engine != tunnel.EnginePostgres {
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Error: "pg_hba.conf is Postgres's"}
	}
	if err := tunnel.ValidatePGHBA(op); err != nil {
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Error: err.Error()}
	}
	text := tunnel.PGHBAText(*op)
	trust := tunnel.PGHBAAlwaysApproval(op)
	production := db.Label == "production"
	audit := func(under string) {
		a.auditDB(ctx, "db.hba_change", "warning", email, db.Hostname,
			"Changed pg_hba.conf of "+db.Noun()+" "+db.Hostname+under+": "+oneLine(text)+".")
	}
	if !db.WritesNeedApproval() && !production && !trust {
		req.Approval = ""
		audit("")
		return nil
	}
	if req.Approval == "" {
		why := db.Name + approvalWhy(db)
		switch {
		case production:
			why = db.Name + " is production"
		case trust && !db.WritesNeedApproval():
			why = "a rule that lets machines off " + db.Hostname + " in with no password"
		}
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval,
			Error: why + ": changing who may sign in runs once someone else approves it", Approve: text}
	}
	if _, err := a.store.UseStatementApproval(ctx, req.Approval, email, db.ID, text, nil); err != nil {
		var why errNoApproval
		if errors.As(err, &why) {
			return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval, Error: why.why}
		}
		a.log.Error("checking a pg_hba.conf approval failed", "database", db.Name, "email", email, "error", err)
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval, Error: "could not check the approval; try again"}
	}
	audit(" under approval " + req.Approval)
	return nil
}

// hbaAlwaysWaits says every item is a pg_hba.conf change that waits for
// approval whatever the database's rules: any on production, and one that
// lets machines off the server in with no password anywhere.
func hbaAlwaysWaits(db Database, items []StatementItem) bool {
	if len(items) == 0 {
		return false
	}
	for _, it := range items {
		if !tunnel.IsPGHBAText(it.SQL) || db.Label != "production" && !tunnel.PGHBATextTrustsOffServer(it.SQL) {
			return false
		}
	}
	return true
}

// opensToAnywhere says every item is a change that opens a database to
// anywhere: the ones that wait for approval whatever the database's rules.
func opensToAnywhere(items []StatementItem) bool {
	if len(items) == 0 {
		return false
	}
	for _, it := range items {
		if !tunnel.OpensToAnywhere(it.SQL) {
			return false
		}
	}
	return true
}

// pgRoleGate decides whether a role or privilege change may pass: after
// approval where the database's changes wait, and always after approval when
// it makes a role a superuser. The approval is for the change's own text, with
// any password redacted, which is what the agent records; a password chosen
// after approval is the asker's, never the approver's to see.
//
// The change is audited by the relay when the agent's recording line for it
// arrives (db.admin), so it is not audited here as well.
func (a *API) pgRoleGate(ctx context.Context, email string, db Database, req *tunnel.PGRequest) *tunnel.PGAnswer {
	op := req.Admin
	if op.Preview || !op.Mutates() {
		return nil
	}
	if db.Engine != "" && db.Engine != tunnel.EnginePostgres {
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Error: "roles and privileges are managed here for Postgres only"}
	}
	text, err := tunnel.PGRoleText(op, db.Name)
	if err != nil {
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Error: err.Error()}
	}
	always := tunnel.PGRoleAlwaysApproval(op)
	if !db.WritesNeedApproval() && !always {
		req.Approval = ""
		return nil
	}
	if req.Approval == "" {
		why := db.Name + approvalWhy(db)
		if always && !db.WritesNeedApproval() {
			why = "making a role a superuser"
		}
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval,
			Error: why + ": this change runs once someone else approves it", Approve: text}
	}
	if _, err := a.store.UseStatementApproval(ctx, req.Approval, email, db.ID, text, nil); err != nil {
		var why errNoApproval
		if errors.As(err, &why) {
			return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval, Error: why.why}
		}
		a.log.Error("checking a role change approval failed", "database", db.Name, "email", email, "error", err)
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval, Error: "could not check the approval; try again"}
	}
	return nil
}

// pgSkipGate decides whether skipping a subscription's failed transaction may
// pass. The skip throws away everything that publisher transaction changed,
// for good, so on a database whose changes wait it waits for approval of its
// own text, as a role change does. The relay audits it from the agent's
// recording line (db.admin), as every admin change.
func (a *API) pgSkipGate(ctx context.Context, email string, db Database, req *tunnel.PGRequest) *tunnel.PGAnswer {
	op := req.Admin
	if op.Preview {
		return nil
	}
	text, err := tunnel.PGSubscriptionSkipText(op)
	if err != nil {
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Error: err.Error()}
	}
	if !db.WritesNeedApproval() {
		req.Approval = ""
		return nil
	}
	if req.Approval == "" {
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval,
			Error: db.Name + approvalWhy(db) + ": skipping a transaction runs once someone else approves it", Approve: text}
	}
	if _, err := a.store.UseStatementApproval(ctx, req.Approval, email, db.ID, text, nil); err != nil {
		var why errNoApproval
		if errors.As(err, &why) {
			return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval, Error: why.why}
		}
		a.log.Error("checking a subscription skip approval failed", "database", db.Name, "email", email, "error", err)
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval, Error: "could not check the approval; try again"}
	}
	return nil
}

// pgSlotGate decides whether creating or dropping a replication slot may
// pass: after approval of its statement where the database's changes wait
// for it. Dropping a slot loses its reader's place, and a new slot keeps WAL
// until it is read, so neither is quiet.
func (a *API) pgSlotGate(ctx context.Context, email string, db Database, req *tunnel.PGRequest) *tunnel.PGAnswer {
	op := req.Admin
	if op.Preview {
		return nil
	}
	text, err := tunnel.PGSlotText(op)
	if err != nil {
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Error: err.Error()}
	}
	if !db.WritesNeedApproval() {
		req.Approval = ""
		return nil
	}
	if req.Approval == "" {
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval,
			Error: db.Name + approvalWhy(db) + ": " + slotChange(op.Kind) + " runs once someone else approves it", Approve: text}
	}
	if _, err := a.store.UseStatementApproval(ctx, req.Approval, email, db.ID, text, nil); err != nil {
		var why errNoApproval
		if errors.As(err, &why) {
			return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval, Error: why.why}
		}
		a.log.Error("checking a slot drop approval failed", "database", db.Name, "email", email, "error", err)
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval, Error: "could not check the approval; try again"}
	}
	return nil
}

// slotChange names a slot operation in a refusal.
func slotChange(kind string) string {
	if kind == tunnel.AdminSlotCreate {
		return "creating a replication slot"
	}
	return "dropping a replication slot"
}

// pgSettingsGate decides whether a server settings change may pass: after
// approval of its statements where the database's changes wait for it.
func (a *API) pgSettingsGate(ctx context.Context, email string, db Database, req *tunnel.PGRequest) *tunnel.PGAnswer {
	op := req.Admin
	if op.Preview {
		return nil
	}
	text, err := tunnel.PGSettingsText(op)
	if err != nil {
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Error: err.Error()}
	}
	if !db.WritesNeedApproval() {
		req.Approval = ""
		return nil
	}
	if req.Approval == "" {
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval,
			Error: db.Name + approvalWhy(db) + ": changing the server's settings runs once someone else approves it", Approve: text}
	}
	if _, err := a.store.UseStatementApproval(ctx, req.Approval, email, db.ID, text, nil); err != nil {
		var why errNoApproval
		if errors.As(err, &why) {
			return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval, Error: why.why}
		}
		a.log.Error("checking a settings change approval failed", "database", db.Name, "email", email, "error", err)
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval, Error: "could not check the approval; try again"}
	}
	return nil
}

// pgExtensionSetupGate decides whether an extension setup may pass: it
// changes shared_preload_libraries and may restart Postgres, so where the
// database's changes wait for approval it waits too, for its own text.
func (a *API) pgExtensionSetupGate(ctx context.Context, email string, db Database, req *tunnel.PGRequest) *tunnel.PGAnswer {
	op := req.Admin
	if op.Preview {
		return nil
	}
	text, err := tunnel.PGExtensionSetupText(op)
	if err != nil {
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Error: err.Error()}
	}
	if !db.WritesNeedApproval() {
		req.Approval = ""
		return nil
	}
	if req.Approval == "" {
		why := ": setting up an extension that loads at start runs once someone else approves it"
		if op.Restart {
			why = ": setting up an extension and restarting Postgres runs once someone else approves it"
		}
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval,
			Error: db.Name + approvalWhy(db) + why, Approve: text}
	}
	if _, err := a.store.UseStatementApproval(ctx, req.Approval, email, db.ID, text, nil); err != nil {
		var why errNoApproval
		if errors.As(err, &why) {
			return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval, Error: why.why}
		}
		a.log.Error("checking an extension setup approval failed", "database", db.Name, "email", email, "error", err)
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval, Error: "could not check the approval; try again"}
	}
	return nil
}

// pgConnsGate decides whether a connection operation may pass. Ending
// connections cuts off whoever held them, and keeping slots changes a
// setting read at start and may restart Postgres, so where the database's
// changes wait for approval both wait too, for their own text. Reading the
// connections never waits.
func (a *API) pgConnsGate(ctx context.Context, email string, db Database, req *tunnel.PGRequest) *tunnel.PGAnswer {
	op := req.Admin
	if db.Engine != "" && db.Engine != tunnel.EnginePostgres {
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Error: "connections are read and ended this way on Postgres only"}
	}
	if op.Preview || !tunnel.PGConnsMutates(op) {
		return nil
	}
	text, err := tunnel.PGConnsText(op)
	if err != nil {
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Error: err.Error()}
	}
	if !db.WritesNeedApproval() {
		req.Approval = ""
		return nil
	}
	if req.Approval == "" {
		why := ": ending connections runs once someone else approves it"
		if op.Kind == tunnel.AdminConnsReserve {
			why = ": keeping connections for Argus runs once someone else approves it"
			if op.Restart {
				why = ": keeping connections for Argus and restarting Postgres runs once someone else approves it"
			}
		}
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval,
			Error: db.Name + approvalWhy(db) + why, Approve: text}
	}
	if _, err := a.store.UseStatementApproval(ctx, req.Approval, email, db.ID, text, nil); err != nil {
		var why errNoApproval
		if errors.As(err, &why) {
			return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval, Error: why.why}
		}
		a.log.Error("checking a connections approval failed", "database", db.Name, "email", email, "error", err)
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval, Error: "could not check the approval; try again"}
	}
	return nil
}

// makesSuperuser says every item is a role change that makes a role a
// superuser: the ones that wait for approval whatever the database's rules.
func makesSuperuser(items []StatementItem) bool {
	if len(items) == 0 {
		return false
	}
	for _, it := range items {
		if !tunnel.PGRoleTextMakesSuperuser(it.SQL) {
			return false
		}
	}
	return true
}

// mssqlAdminGate decides whether a SQL Server administrative change (a
// user, role or permission; ending a session, index and statistics upkeep,
// CHECKDB, an Agent job, a database setting) may pass: after approval where
// the database's changes wait, and always after approval when it makes
// someone db_owner, gives CONTROL or TAKE OWNERSHIP of the database, or puts
// it in simple recovery. The approval is for the change's own text,
// with any password redacted, which is what the agent records.
func (a *API) mssqlAdminGate(ctx context.Context, email string, db Database, req *tunnel.PGRequest) *tunnel.PGAnswer {
	op := req.Admin
	if op.Preview || !op.Mutates() {
		return nil
	}
	if db.Engine != tunnel.EngineMSSQL {
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Error: "this is SQL Server administration"}
	}
	text, err := tunnel.MSSQLAdminText(op, db.Name)
	if err != nil {
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Error: err.Error()}
	}
	always := tunnel.MSSQLAlwaysApproval(op)
	if !db.WritesNeedApproval() && !always {
		req.Approval = ""
		return nil
	}
	if req.Approval == "" {
		why := db.Name + approvalWhy(db)
		if always && !db.WritesNeedApproval() {
			why = "giving the whole of " + db.Name
			switch op.Kind {
			case tunnel.AdminMSDBSet:
				why = "simple recovery ends " + db.Name + "'s log backups"
			case tunnel.AdminMSAGRemove:
				why = "removing " + db.Name + " from its availability group ends its copies on the other replicas"
			case tunnel.AdminMSAGFailover:
				why = "a failover moves the primary of " + db.Name + "'s availability group"
			case tunnel.AdminMSReplDistributor:
				why = "making this server a distributor changes the whole server"
			case tunnel.AdminMSReplPubDrop, tunnel.AdminMSReplPublish:
				why = "ending a publication of " + db.Name + " stops its subscribers"
			}
		}
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval,
			Error: why + ": this change runs once someone else approves it", Approve: text}
	}
	if _, err := a.store.UseStatementApproval(ctx, req.Approval, email, db.ID, text, nil); err != nil {
		var why errNoApproval
		if errors.As(err, &why) {
			return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval, Error: why.why}
		}
		a.log.Error("checking an access change approval failed", "database", db.Name, "email", email, "error", err)
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval, Error: "could not check the approval; try again"}
	}
	return nil
}

// mysqlAdminGate decides whether a MySQL administrative change (ending
// another thread; an account, role or privilege) may pass: after approval
// where this database's changes wait, and always after approval when it
// gives all of the database's privileges or the right to give privileges or
// a role on. The approval is for the change's own text, with any password
// redacted, which is what the agent records.
func (a *API) mysqlAdminGate(ctx context.Context, email string, db Database, req *tunnel.PGRequest) *tunnel.PGAnswer {
	op := req.Admin
	if op.Preview || !op.Mutates() {
		return nil
	}
	if db.Engine != tunnel.EngineMySQL {
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Error: "this is MySQL administration"}
	}
	text, err := tunnel.MySQLAdminText(op, db.Name)
	if err != nil {
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Error: err.Error()}
	}
	always := tunnel.MySQLAlwaysApproval(op)
	if !db.WritesNeedApproval() && !always {
		req.Approval = ""
		return nil
	}
	if req.Approval == "" {
		why := db.Name + approvalWhy(db)
		if always && !db.WritesNeedApproval() {
			why = "giving the whole of " + db.Name + ", or the right to give it on,"
		}
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval,
			Error: why + ": this change runs once someone else approves it", Approve: text}
	}
	if _, err := a.store.UseStatementApproval(ctx, req.Approval, email, db.ID, text, nil); err != nil {
		var why errNoApproval
		if errors.As(err, &why) {
			return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval, Error: why.why}
		}
		a.log.Error("checking a MySQL change approval failed", "database", db.Name, "email", email, "error", err)
		return &tunnel.PGAnswer{ID: req.ID, Type: "error", Code: tunnel.GuardNeedsApproval, Error: "could not check the approval; try again"}
	}
	return nil
}

// makesDBOwner says db is SQL Server's or MySQL's and every item makes
// someone db_owner or gives the whole database: the ones that wait for
// approval whatever the database's rules.
func makesDBOwner(db Database, items []StatementItem) bool {
	always := tunnel.MSSQLTextAlwaysApproval
	switch db.Engine {
	case tunnel.EngineMSSQL:
	case tunnel.EngineMySQL:
		always = tunnel.MySQLTextAlwaysApproval
	default:
		return false
	}
	if len(items) == 0 {
		return false
	}
	for _, it := range items {
		if !always(it.SQL) {
			return false
		}
	}
	return true
}
