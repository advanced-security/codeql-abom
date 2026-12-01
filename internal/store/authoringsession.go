package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/audit"
)

// authoringSessionTable is the session table's columns. A request's session writes its query; a
// run's drafts a request, which a person files or not.
const authoringSessionTable = `(
  row_id     INTEGER PRIMARY KEY,
  request_id INTEGER REFERENCES abom_query_request(row_id),
  run_id     INTEGER REFERENCES abom_analysis_run(row_id),
  query_id   TEXT NOT NULL DEFAULT '',
  state      TEXT NOT NULL,
  started_by TEXT NOT NULL,
  model      TEXT NOT NULL,
  started_at TEXT NOT NULL,
  ended_at   TEXT,
  detail     TEXT NOT NULL DEFAULT '',
  -- NULL until the CLI reports a figure, which is not a session that cost nothing.
  model_calls   INTEGER,
  input_tokens  INTEGER,
  output_tokens INTEGER,
  nano_aiu      INTEGER,
  -- The last report a worker's journal was replayed through, and its digest, which the next follows.
  journal_seq   INTEGER NOT NULL DEFAULT 0,
  journal_head  TEXT NOT NULL DEFAULT '',
  -- When a session past the limit began waiting, NULL for one that never waited.
  queued_at     TEXT,
  -- The signed decision that asked for the session, which a waiting one is checked against as it begins.
  decision      TEXT NOT NULL DEFAULT '',
  -- The worker attempt running the session and the digest of its grant, so a coordinator that
  -- restarts can find and verify what the worker reported.
  attempt       TEXT NOT NULL DEFAULT '',
  grant_digest  TEXT NOT NULL DEFAULT '',
  -- What a draft that waited its turn drafts from, as JSON; empty for one handed its picks directly.
  draft_picks   TEXT NOT NULL DEFAULT ''
)`

// sessionCopyColumns are the columns a rebuild carries forward.
const sessionCopyColumns = `row_id, request_id, run_id, query_id, state, started_by, model, started_at,
  ended_at, detail, model_calls, input_tokens, output_tokens, nano_aiu, journal_seq, journal_head, queued_at,
  decision, attempt, grant_digest, draft_picks`

// authoringSessionDDL keeps every agent session on a request, and every hook invocation in one.
const authoringSessionDDL = `
CREATE TABLE IF NOT EXISTS abom_authoring_session ` + authoringSessionTable + `;

-- Two agents writing one query's files would each read the other's work as its own, and one waiting
-- to write them would follow another's work on the same request.
CREATE UNIQUE INDEX IF NOT EXISTS idx_authoring_session_waiting
  ON abom_authoring_session(request_id) WHERE state IN ('queued', 'running');

-- Append-only: what an agent tried, as it was decided, including everything refused.
CREATE TABLE IF NOT EXISTS abom_authoring_event (
  row_id     INTEGER PRIMARY KEY,
  session_id INTEGER NOT NULL REFERENCES abom_authoring_session(row_id),
  at         TEXT NOT NULL,
  hook       TEXT NOT NULL,
  tool       TEXT NOT NULL,
  subject    TEXT NOT NULL DEFAULT '',
  decision   TEXT NOT NULL,
  step       TEXT NOT NULL DEFAULT '',
  reason     TEXT NOT NULL DEFAULT '',
  detail     TEXT NOT NULL DEFAULT '',
  took_ms    INTEGER,
  source TEXT NOT NULL DEFAULT '',
  source_id TEXT NOT NULL DEFAULT '',
  received_at TEXT NOT NULL DEFAULT '',
  query_id TEXT NOT NULL DEFAULT '',
  query_version TEXT NOT NULL DEFAULT '',
  policy_id INTEGER NOT NULL DEFAULT 0,
  capture TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_authoring_event_session ON abom_authoring_event(session_id, row_id);`

// Where a session stands.
const (
	// SessionQueued is a session past the limit of sessions at once, waiting its turn.
	SessionQueued  = "queued"
	SessionRunning = "running"
	// SessionFinished is an agent that stopped on its own.
	SessionFinished = "finished"
	// SessionStopped is a session a person or a limit stopped.
	SessionStopped = "stopped"
	// SessionFailed is a session that could not go on: the CLI, the model or ABOM failed under it.
	SessionFailed = "failed"
	// SessionInterrupted is a session the server went away under, which nothing ended.
	SessionInterrupted = "interrupted"
)

var sessionEnds = []string{SessionFinished, SessionStopped, SessionFailed}

var (
	// ErrSessionUnderWay is a second session on a request one is already working.
	ErrSessionUnderWay = errors.New("a session is already working this request")
	// ErrSessionNotUnderWay is ending a session that has already ended, or never began.
	ErrSessionNotUnderWay = errors.New("this session is not under way")
)

// AuthoringSession is one agent session on a request.
type AuthoringSession struct {
	RowID     int64  `json:"rowId"`
	RequestID int64  `json:"requestId"`
	State     string `json:"state"`
	StartedBy string `json:"startedBy"`
	Model     string `json:"model"`
	StartedAt string `json:"startedAt"`
	EndedAt   string `json:"endedAt"`
	Detail    string `json:"detail"`
	Events    int    `json:"events"`
	Refused   int    `json:"refused"`
	// QueuedAt is when a session past the limit began waiting, and Ahead how many wait before it,
	// always said, so none ahead is not read as not known.
	QueuedAt string `json:"queuedAt,omitempty"`
	Ahead    int    `json:"ahead"`
	// Held is why a session waiting cannot begin now, whatever its turn, as the server running it says
	// when it is read; it is not kept, and is empty where nothing but its turn holds it back.
	Held string `json:"held,omitempty"`
	// What the session spent, each nil until the CLI reported it.
	ModelCalls   *int64 `json:"modelCalls"`
	InputTokens  *int64 `json:"inputTokens"`
	OutputTokens *int64 `json:"outputTokens"`
	NanoAIU      *int64 `json:"nanoAiu"`
}

// AuthoringSpend is what one model call in a session cost, as far as the CLI reported it.
type AuthoringSpend struct {
	InputTokens  *int64 `json:"inputTokens,omitempty"`
	OutputTokens *int64 `json:"outputTokens,omitempty"`
	NanoAIU      *int64 `json:"nanoAiu,omitempty"`
}

// AuthoringEvent is one hook invocation in a session.
type AuthoringEvent struct {
	RowID     int64  `json:"rowId"`
	SessionID int64  `json:"sessionId"`
	At        string `json:"at"`
	Hook      string `json:"hook"`
	Tool      string `json:"tool"`
	Subject   string `json:"subject"`
	Decision  string `json:"decision"`
	Step      string `json:"step"`
	Reason    string `json:"reason"`
	Detail    string `json:"detail"`
	// TookMs is how long the call ran, nil where nothing measured it, which is not zero.
	TookMs       *int64       `json:"tookMs"`
	Source       string       `json:"source"`
	SourceID     string       `json:"sourceId"`
	ReceivedAt   string       `json:"receivedAt"`
	QueryID      string       `json:"queryId"`
	QueryVersion string       `json:"queryVersion"`
	PolicyID     int64        `json:"policyId"`
	Capture      AuditCapture `json:"capture"`
	RequestID    int64        `json:"requestId"`
	RunID        int64        `json:"runId"`
	Purpose      string       `json:"purpose"`
	Actor        string       `json:"actor"`
}

// StartAuthoringSession records a session beginning on a request.
func (s *Store) StartAuthoringSession(request int64, startedBy, model string) (int64, error) {
	return s.insertSession(newSession{request: request, startedBy: startedBy, model: model})
}

// newSession is a session on a request, or drafting about a query from a run, begun now or queued.
type newSession struct {
	request, run                        int64
	queryID, startedBy, model, decision string
	picks                               []DraftPick
	queued                              bool
}

// check refuses a session that does not say who started it and the model it runs, or a draft that does not name its query.
func (n newSession) check() error {
	blank := func(s string) bool { return strings.TrimSpace(s) == "" }
	switch {
	case n.run == 0 && (blank(n.startedBy) || blank(n.model)):
		return errors.New("a session records who started it and the model it runs")
	case n.run != 0 && (blank(n.queryID) || blank(n.startedBy) || blank(n.model)):
		return errors.New("a drafting session records the query, who started it and the model it runs")
	case n.run != 0 && n.queued && len(n.picks) == 0:
		return errors.New("a draft is written from picked results; pick one")
	}
	return nil
}

// insertSession records n where its request or run exists and has no session under way.
func (s *Store) insertSession(n newSession) (int64, error) {
	if err := n.check(); err != nil {
		return 0, err
	}
	what, of, subject, table, busy := "a session on request", n.request, "request", "abom_query_request", "request_id = ?"
	if n.run != 0 {
		what, of, subject, table, busy = "a draft from run", n.run, "run", "abom_analysis_run", "run_id = ? AND request_id IS NULL"
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("beginning transaction: %w", err)
	}
	defer tx.Rollback()
	var exists, under int
	err = tx.QueryRow(`
		SELECT (SELECT COUNT(*) FROM `+table+` WHERE row_id = ?),
		       (SELECT COUNT(*) FROM abom_authoring_session WHERE `+busy+` AND state IN (?, ?))`,
		of, of, SessionRunning, SessionQueued).Scan(&exists, &under)
	if err != nil {
		return 0, fmt.Errorf("reading %s %d: %w", subject, of, err)
	}
	asking := "starting"
	if n.queued {
		asking = "asking for"
	}
	switch {
	case exists == 0 && n.run != 0:
		return 0, fmt.Errorf("drafting from run %d: there is no such run", n.run)
	case exists == 0:
		return 0, fmt.Errorf("%s %s %d: %w", asking, what, of, ErrNoQueryRequest)
	case under > 0 && n.run != 0:
		return 0, fmt.Errorf("drafting from run %d: %w", n.run, ErrSessionUnderWay)
	case under > 0:
		return 0, fmt.Errorf("request %d: %w", n.request, ErrSessionUnderWay)
	}
	state, started, queuedAt, picks := SessionRunning, time.Now().UTC().Format(time.RFC3339), "", ""
	if n.queued {
		// At a fixed width, so the text order sessions wait in is the order they were asked for.
		state, started, queuedAt = SessionQueued, "", sessionTime(time.Now())
	}
	if len(n.picks) > 0 {
		body, err := json.Marshal(n.picks)
		if err != nil {
			return 0, err
		}
		picks = string(body)
	}
	res, err := tx.Exec(`
		INSERT INTO abom_authoring_session (request_id, run_id, query_id, state, started_by, model, started_at,
		  queued_at, decision, draft_picks)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		nullableID(n.request), nullableID(n.run), n.queryID, state, n.startedBy, n.model, started,
		nullable(queuedAt), n.decision, picks)
	if err != nil {
		return 0, fmt.Errorf("%s %s %d: %w", asking, what, of, err)
	}
	// A plain INSERT, so LastInsertId is the row it just wrote.
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("reading back a session: %w", err)
	}
	return id, tx.Commit()
}

// CheckSessionEnd refuses a way of ending a session other than those a session ends in.
func CheckSessionEnd(state string) error {
	if !slices.Contains(sessionEnds, state) {
		return fmt.Errorf("a session ends %s, not %q", strings.Join(sessionEnds, ", "), state)
	}
	return nil
}

// EndAuthoringSession records how a session under way, or waiting its turn, ended.
func (s *Store) EndAuthoringSession(session int64, state, detail string) error {
	if err := CheckSessionEnd(state); err != nil {
		return err
	}
	res, err := s.db.Exec(`
		UPDATE abom_authoring_session SET state = ?, detail = ?, ended_at = ?
		WHERE row_id = ? AND state IN (?, ?)`,
		state, audit.Text(detail), time.Now().UTC().Format(time.RFC3339), session, SessionRunning, SessionQueued)
	if err != nil {
		return fmt.Errorf("ending session %d: %w", session, err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return fmt.Errorf("ending session %d: %w", session, ErrSessionNotUnderWay)
	}
	return nil
}

// InterruptAuthoringSessions ends sessions still marked running; valid only before serving starts.
func (s *Store) InterruptAuthoringSessions() (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	at := time.Now().UTC().Format(time.RFC3339Nano)
	capture, err := marshalCapture(AuditCapture{Version: audit.Version, Correlation: "ABOM restart recovery; the missing terminal callback was not observed"})
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`INSERT INTO abom_authoring_event
		(session_id,at,hook,tool,decision,reason,detail,source,received_at,capture)
		SELECT row_id,?,'abom-session-recovery','session',?,
		'the server stopped before this session ended',
		'{"omitted":"terminal runtime observations unavailable after restart"}','abom',?,?
		FROM abom_authoring_session WHERE state=?`, at, SessionInterrupted, at, capture, SessionRunning); err != nil {
		return 0, err
	}
	res, err := tx.Exec(`
		UPDATE abom_authoring_session SET state = ?, ended_at = ?,
		       detail = 'the server running this session stopped before the session ended'
		WHERE state = ?`,
		SessionInterrupted, at, SessionRunning)
	if err != nil {
		return 0, fmt.Errorf("interrupting abandoned sessions: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), tx.Commit()
}

// queueStanding selects, for the session s, since when it waited, empty where it never did, and how many
// sessions wait ahead of it, none unless it waits now.
const queueStanding = `COALESCE(s.queued_at, ''),
		       (SELECT COUNT(*) FROM abom_authoring_session q WHERE s.state = 'queued' AND q.state = 'queued'
		          AND (q.queued_at < s.queued_at OR (q.queued_at = s.queued_at AND q.row_id < s.row_id)))`

// AuthoringSessions lists a request's sessions, newest first, with how much each did and how often
// it was refused.
func (s *Store) AuthoringSessions(request int64) ([]AuthoringSession, error) {
	rows, err := s.db.Query(`
		SELECT s.row_id, s.request_id, s.state, s.started_by, s.model, s.started_at,
		       COALESCE(s.ended_at, ''), s.detail, COUNT(e.row_id),
		       COALESCE(SUM(e.decision = 'refused'), 0),
		       s.model_calls, s.input_tokens, s.output_tokens, s.nano_aiu, `+queueStanding+`
		FROM abom_authoring_session s
		LEFT JOIN abom_authoring_event e ON e.session_id = s.row_id
		WHERE s.request_id = ?
		GROUP BY s.row_id
		ORDER BY s.row_id DESC`, request)
	if err != nil {
		return nil, fmt.Errorf("reading the sessions on request %d: %w", request, err)
	}
	return collectRows(rows, func(rows *sql.Rows) (AuthoringSession, error) {
		var a AuthoringSession
		var calls, input, output, nano sql.NullInt64
		if err := rows.Scan(&a.RowID, &a.RequestID, &a.State, &a.StartedBy, &a.Model, &a.StartedAt,
			&a.EndedAt, &a.Detail, &a.Events, &a.Refused, &calls, &input, &output, &nano, &a.QueuedAt,
			&a.Ahead); err != nil {
			return AuthoringSession{}, fmt.Errorf("scanning a session: %w", err)
		}
		a.ModelCalls, a.InputTokens = reported(calls), reported(input)
		a.OutputTokens, a.NanoAIU = reported(output), reported(nano)
		a.Detail, a.StartedBy, a.Model = audit.Text(a.Detail), audit.Text(a.StartedBy), audit.Text(a.Model)
		return a, nil
	})
}

// RunningAuthoringSessions maps each request an agent is working on to its running session.
func (s *Store) RunningAuthoringSessions() (map[int64]int64, error) {
	rows, err := s.db.Query(`SELECT request_id, row_id FROM abom_authoring_session WHERE state = ?`,
		SessionRunning)
	if err != nil {
		return nil, fmt.Errorf("reading the sessions under way: %w", err)
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var request, session int64
		if err := rows.Scan(&request, &session); err != nil {
			return nil, fmt.Errorf("scanning a session under way: %w", err)
		}
		out[request] = session
	}
	return out, rows.Err()
}

func reported(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	return &n.Int64
}

// SetAuthoringSessionModel records the models a session's calls ran on, which the runtime chose
// where it did not offer the one asked for.
func (s *Store) SetAuthoringSessionModel(session int64, model string) error {
	return setAuthoringSessionModel(s.db, session, model)
}

func setAuthoringSessionModel(w execer, session int64, model string) error {
	res, err := w.Exec(`UPDATE abom_authoring_session SET model = ? WHERE row_id = ?`, model, session)
	if err != nil {
		return fmt.Errorf("recording session %d's model: %w", session, err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return fmt.Errorf("recording session %d's model: there is no such session", session)
	}
	return nil
}

// AddAuthoringSpend adds one model call's cost to its session as it arrives, so a session stopped
// part way still says what it cost. A figure the call did not report leaves the total as it was.
func (s *Store) AddAuthoringSpend(session int64, spent AuthoringSpend) error {
	return addAuthoringSpend(s.db, session, spent)
}

func addAuthoringSpend(w execer, session int64, spent AuthoringSpend) error {
	for _, n := range []*int64{spent.InputTokens, spent.OutputTokens, spent.NanoAIU} {
		if n != nil && *n < 0 {
			return fmt.Errorf("session %d cannot have spent less than nothing", session)
		}
	}
	res, err := w.Exec(`
		UPDATE abom_authoring_session SET
		  model_calls = COALESCE(model_calls, 0) + 1,
		  input_tokens = CASE WHEN CAST(?1 AS BIGINT) IS NULL THEN input_tokens ELSE COALESCE(input_tokens, 0) + ?1 END,
		  output_tokens = CASE WHEN CAST(?2 AS BIGINT) IS NULL THEN output_tokens ELSE COALESCE(output_tokens, 0) + ?2 END,
		  nano_aiu = CASE WHEN CAST(?3 AS BIGINT) IS NULL THEN nano_aiu ELSE COALESCE(nano_aiu, 0) + ?3 END
		WHERE row_id = ?4`,
		spent.InputTokens, spent.OutputTokens, spent.NanoAIU, session)
	if err != nil {
		return fmt.Errorf("adding what session %d spent: %w", session, err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return fmt.Errorf("adding what session %d spent: there is no such session", session)
	}
	return nil
}

// RecordAuthoringEvent appends one hook invocation to its session's timeline.
func (s *Store) RecordAuthoringEvent(e AuthoringEvent) (int64, error) {
	return recordAuthoringEvent(s.db, e)
}

// CheckAuthoringEvent refuses an event the store would not keep, before anything is kept.
func CheckAuthoringEvent(e AuthoringEvent) error {
	if e.SessionID == 0 || e.At == "" || e.Hook == "" || e.Tool == "" || e.Decision == "" {
		return errors.New("an event names its session, when, the hook, the tool and the decision")
	}
	// The interface and the guide make it a link; a worker's report is what names it.
	if d := e.Capture.ArtifactDigest; d != "" && !isDigest(d) {
		return errors.New("an event names a printed tree only by its digest")
	}
	_, err := marshalCapture(safeAuditEvent(e, false).Capture)
	return err
}

// isDigest is whether s is a SHA-256 as this store writes one: 64 lowercase hexadecimal digits.
func isDigest(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func recordAuthoringEvent(w execer, e AuthoringEvent) (int64, error) {
	if err := CheckAuthoringEvent(e); err != nil {
		return 0, err
	}
	e = safeAuditEvent(e, false)
	if e.Source != "sdk" {
		e.SourceID = ""
	}
	capture, err := marshalCapture(e.Capture)
	if err != nil {
		return 0, err
	}
	var took any
	if e.TookMs != nil {
		took = *e.TookMs
	}
	if e.ReceivedAt == "" {
		e.ReceivedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if e.PolicyID == 0 && e.Capture.Policy == nil {
		if err := w.QueryRow(`SELECT COALESCE(MAX(row_id),0) FROM abom_authoring_event
			WHERE session_id=? AND hook='policy'`, e.SessionID).Scan(&e.PolicyID); err != nil {
			return 0, err
		}
	}
	// Only reported SDK identities deduplicate; equal hook arguments are distinct observations.
	if e.SourceID != "" {
		var id int64
		err := w.QueryRow(`SELECT row_id FROM abom_authoring_event WHERE session_id=? AND source_id=?`,
			e.SessionID, e.SourceID).Scan(&id)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
	}
	var id int64
	err = w.QueryRow(`
		INSERT INTO abom_authoring_event
		  (session_id, at, hook, tool, subject, decision, step, reason, detail, took_ms,
		   source, source_id, received_at, query_id, query_version, policy_id, capture)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (session_id,source_id) WHERE source_id<>'' DO NOTHING RETURNING row_id`,
		e.SessionID, e.At, e.Hook, e.Tool, e.Subject, e.Decision, e.Step, e.Reason, e.Detail, took,
		e.Source, e.SourceID, e.ReceivedAt, e.QueryID, e.QueryVersion, e.PolicyID, capture).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) && e.SourceID != "" {
		err := w.QueryRow(`SELECT row_id FROM abom_authoring_event WHERE session_id=? AND source_id=?`, e.SessionID, e.SourceID).Scan(&id)
		return id, err
	}
	if err != nil {
		return 0, fmt.Errorf("recording an event in session %d: %w", e.SessionID, err)
	}
	return id, nil
}

// AuthoringEvents reads a session's timeline in order, from after the event a reader already has.
func (s *Store) AuthoringEvents(session, after int64, limit int) ([]AuthoringEvent, error) {
	if limit <= 0 {
		limit = authoringEventsLimit
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := s.db.Query(`
		SELECT `+auditColumns+` FROM abom_authoring_event e JOIN abom_authoring_session s ON s.row_id=e.session_id
		WHERE e.session_id = ? AND e.row_id > ?
		ORDER BY e.row_id LIMIT ?`, session, after, limit)
	if err != nil {
		return nil, fmt.Errorf("reading session %d: %w", session, err)
	}
	return collectRows(rows, scanAudit)
}

// authoringEventsLimit bounds one read of a timeline; a reader pages on from the last row it got.
const authoringEventsLimit = 500

// DecideTarget records the agent's choice of the query a request is about, with why. Only where
// nobody chose one: the operator's choice is theirs, and a decision is made once.
func (s *Store) DecideTarget(request int64, queryID, rationale string) error {
	return decideTarget(s.db, request, queryID, rationale)
}

// CheckTargetDecision refuses a decided target the store would not keep.
func CheckTargetDecision(queryID, rationale string) error {
	if strings.TrimSpace(queryID) == "" {
		return errors.New("a decided target names a query")
	}
	if strings.TrimSpace(rationale) == "" {
		return errors.New("a decided target says why it was chosen")
	}
	return nil
}

func decideTarget(w execer, request int64, queryID, rationale string) error {
	if err := CheckTargetDecision(queryID, rationale); err != nil {
		return err
	}
	res, err := w.Exec(`
		UPDATE abom_query_request SET query_id = ?, target_source = ?, target_detail = ?, updated_at = ?
		WHERE row_id = ? AND query_id = ''`,
		queryID, TargetAgent, rationale, time.Now().UTC().Format(time.RFC3339), request)
	if err != nil {
		return fmt.Errorf("deciding the target of request %d: %w", request, err)
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	var named string
	switch err := w.QueryRow(`SELECT query_id FROM abom_query_request WHERE row_id = ?`,
		request).Scan(&named); {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("deciding the target of request %d: %w", request, ErrNoQueryRequest)
	case err != nil:
		return fmt.Errorf("reading request %d: %w", request, err)
	}
	return fmt.Errorf("request %d is already about %s", request, named)
}
