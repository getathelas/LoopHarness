package storage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// tsFormat stores timestamps with nanosecond precision. It is retained for
// backwards compatibility (and for the human-readable created_at/updated_at
// columns) but MUST NOT be used for polling comparisons: Format trims trailing
// zeros from the fractional part, so RFC3339Nano strings are not
// lexicographically ordered (e.g. "...00Z" > "...00.123Z"). Polling uses the
// integer nanosecond columns instead.
const tsFormat = time.RFC3339Nano

type Store struct {
	db *sql.DB
}

type Turn struct {
	ID            string          `json:"id"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
	Status        string          `json:"status"`
	MessagesJSON  json.RawMessage `json:"messages_json"`
	FinalResponse string          `json:"final_response"`
	Error         string          `json:"error,omitempty"`
	// UserID / ConversationID identify the device + chat that a turn belongs
	// to. They are only populated for async (handoff) turns — interactive SSE
	// turns leave them empty. UserID lets the completion path push back to the
	// originating device; ConversationID lets the client reconcile the reply
	// into the right conversation.
	UserID         string `json:"user_id,omitempty"`
	ConversationID string `json:"conversation_id,omitempty"`
	// CreatedAtNS / UpdatedAtNS are the authoritative monotonic cursor values.
	// They are deliberately excluded from the wire format.
	CreatedAtNS int64 `json:"-"`
	UpdatedAtNS int64 `json:"-"`
}

type Job struct {
	JobID       string          `json:"job_id"`
	TurnID      string          `json:"turn_id"`
	Tool        string          `json:"tool"`
	ArgsJSON    json.RawMessage `json:"args_json"`
	Status      string          `json:"status"`
	ResultJSON  json.RawMessage `json:"result_json,omitempty"`
	Error       string          `json:"error,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
	CompletedAt *time.Time      `json:"completed_at,omitempty"`
	// CreatedAtNS / UpdatedAtNS are the authoritative monotonic cursor values.
	CreatedAtNS int64 `json:"-"`
	UpdatedAtNS int64 `json:"-"`
}

func New(dbPath string) (*Store, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("opening db: %w", err)
	}

	// Enable WAL for concurrent reads
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		db.Close()
		return nil, fmt.Errorf("setting WAL: %w", err)
	}

	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migration: %w", err)
	}

	return &Store{db: db}, nil
}

func migrate(db *sql.DB) error {
	// Fresh databases get the nanosecond columns up front. The CREATE INDEX
	// statements are issued *after* the additive migrations below, because a
	// legacy database does not have these columns yet.
	schema := `
	CREATE TABLE IF NOT EXISTS turns (
		id TEXT PRIMARY KEY,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		created_at_ns INTEGER NOT NULL DEFAULT 0,
		updated_at_ns INTEGER NOT NULL DEFAULT 0,
		status TEXT NOT NULL DEFAULT 'running',
		messages_json TEXT NOT NULL,
		final_response TEXT NOT NULL DEFAULT '',
		error TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE IF NOT EXISTS jobs (
		job_id TEXT PRIMARY KEY,
		turn_id TEXT NOT NULL,
		tool TEXT NOT NULL,
		args_json TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'pending',
		result_json TEXT NOT NULL DEFAULT '',
		error TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		created_at_ns INTEGER NOT NULL DEFAULT 0,
		updated_at_ns INTEGER NOT NULL DEFAULT 0,
		completed_at TEXT,
		FOREIGN KEY (turn_id) REFERENCES turns(id)
	);
	`
	if _, err := db.Exec(schema); err != nil {
		return err
	}

	// Additive column migrations for already-deployed DBs. CREATE TABLE IF NOT
	// EXISTS above never alters an existing table, so new columns must be added
	// explicitly. SQLite has no "ADD COLUMN IF NOT EXISTS", so we tolerate the
	// "duplicate column name" error to keep this idempotent.
	for _, stmt := range []string{
		"ALTER TABLE turns ADD COLUMN user_id TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE turns ADD COLUMN conversation_id TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE turns ADD COLUMN created_at_ns INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE turns ADD COLUMN updated_at_ns INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE jobs ADD COLUMN created_at_ns INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE jobs ADD COLUMN updated_at_ns INTEGER NOT NULL DEFAULT 0",
	} {
		if _, err := db.Exec(stmt); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
			return err
		}
	}

	// Composite indexes match the polling ORDER BY / range predicate exactly.
	for _, stmt := range []string{
		"CREATE INDEX IF NOT EXISTS idx_turns_updated_at_ns ON turns(updated_at_ns, id)",
		"CREATE INDEX IF NOT EXISTS idx_jobs_updated_at_ns ON jobs(updated_at_ns, job_id)",
	} {
		if _, err := db.Exec(stmt); err != nil {
			return err
		}
	}

	return backfillNanos(db)
}

// parseTimestampNano accepts both RFC3339Nano (fractional, trailing zeros
// trimmed) and plain RFC3339 strings used by legacy rows.
func parseTimestampNano(s string) (int64, bool) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UnixNano(), true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UnixNano(), true
	}
	return 0, false
}

// backfillNanos converts legacy string timestamps into integer nanoseconds.
// Rows whose text cannot be parsed are left at 0 rather than blocking startup;
// they sort first and remain visible to polling.
func backfillNanos(db *sql.DB) error {
	if err := backfillTableNanos(db, "turns", "id"); err != nil {
		return err
	}
	return backfillTableNanos(db, "jobs", "job_id")
}

func backfillTableNanos(db *sql.DB, table, idColumn string) error {
	query := fmt.Sprintf(
		"SELECT %s, created_at, updated_at, created_at_ns, updated_at_ns FROM %s WHERE created_at_ns = 0 OR updated_at_ns = 0",
		idColumn, table,
	)
	rows, err := db.Query(query)
	if err != nil {
		return fmt.Errorf("scanning %s for timestamp backfill: %w", table, err)
	}

	type pending struct {
		id                   string
		createdNS, updatedNS int64
	}
	var updates []pending
	for rows.Next() {
		var id, createdStr, updatedStr string
		var createdNS, updatedNS int64
		if err := rows.Scan(&id, &createdStr, &updatedStr, &createdNS, &updatedNS); err != nil {
			rows.Close()
			return fmt.Errorf("scanning %s row: %w", table, err)
		}
		changed := false
		if createdNS == 0 {
			if ns, ok := parseTimestampNano(createdStr); ok {
				createdNS, changed = ns, true
			}
		}
		if updatedNS == 0 {
			if ns, ok := parseTimestampNano(updatedStr); ok {
				updatedNS, changed = ns, true
			}
		}
		if changed {
			updates = append(updates, pending{id: id, createdNS: createdNS, updatedNS: updatedNS})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	if len(updates) == 0 {
		return nil
	}

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("beginning %s backfill: %w", table, err)
	}
	defer tx.Rollback()
	updateSQL := fmt.Sprintf("UPDATE %s SET created_at_ns = ?, updated_at_ns = ? WHERE %s = ?", table, idColumn)
	for _, u := range updates {
		if _, err := tx.Exec(updateSQL, u.createdNS, u.updatedNS, u.id); err != nil {
			return fmt.Errorf("backfilling %s %s: %w", table, u.id, err)
		}
	}
	return tx.Commit()
}

// nowTimestamps produces the two representations of the same instant from a
// single clock read so the text and integer columns can never disagree.
func nowTimestamps() (string, int64) {
	now := time.Now().UTC()
	return now.Format(tsFormat), now.UnixNano()
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) CreateTurn(id string, messagesJSON json.RawMessage, userID, conversationID string) error {
	nowStr, nowNS := nowTimestamps()
	_, err := s.db.Exec(
		"INSERT INTO turns (id, created_at, updated_at, created_at_ns, updated_at_ns, status, messages_json, user_id, conversation_id) VALUES (?, ?, ?, ?, ?, 'running', ?, ?, ?)",
		id, nowStr, nowStr, nowNS, nowNS, string(messagesJSON), userID, conversationID,
	)
	return err
}

func (s *Store) CompleteTurn(id, finalResponse, errMsg string) error {
	status := "completed"
	if errMsg != "" {
		status = "error"
	}
	nowStr, nowNS := nowTimestamps()
	_, err := s.db.Exec(
		"UPDATE turns SET status = ?, final_response = ?, error = ?, updated_at = ?, updated_at_ns = ? WHERE id = ?",
		status, finalResponse, errMsg, nowStr, nowNS, id,
	)
	return err
}

func (s *Store) GetTurn(id string) (*Turn, error) {
	row := s.db.QueryRow("SELECT id, created_at, updated_at, created_at_ns, updated_at_ns, status, messages_json, final_response, error, user_id, conversation_id FROM turns WHERE id = ?", id)
	var t Turn
	var createdStr, updatedStr, messagesStr string
	if err := row.Scan(&t.ID, &createdStr, &updatedStr, &t.CreatedAtNS, &t.UpdatedAtNS, &t.Status, &messagesStr, &t.FinalResponse, &t.Error, &t.UserID, &t.ConversationID); err != nil {
		return nil, fmt.Errorf("turn not found: %w", err)
	}
	if t.CreatedAtNS > 0 {
		t.CreatedAt = time.Unix(0, t.CreatedAtNS).UTC()
	} else {
		t.CreatedAt, _ = time.Parse(tsFormat, createdStr)
	}
	if t.UpdatedAtNS > 0 {
		t.UpdatedAt = time.Unix(0, t.UpdatedAtNS).UTC()
	} else {
		t.UpdatedAt, _ = time.Parse(tsFormat, updatedStr)
	}
	t.MessagesJSON = json.RawMessage(messagesStr)
	return &t, nil
}

func (s *Store) CreateJob(jobID, turnID, tool string, argsJSON json.RawMessage) error {
	nowStr, nowNS := nowTimestamps()
	_, err := s.db.Exec(
		"INSERT INTO jobs (job_id, turn_id, tool, args_json, status, created_at, updated_at, created_at_ns, updated_at_ns) VALUES (?, ?, ?, ?, 'pending', ?, ?, ?, ?)",
		jobID, turnID, tool, string(argsJSON), nowStr, nowStr, nowNS, nowNS,
	)
	return err
}

func (s *Store) CompleteJob(jobID string, resultJSON json.RawMessage, errMsg string) error {
	status := "completed"
	if errMsg != "" {
		status = "error"
	}
	nowStr, nowNS := nowTimestamps()
	_, err := s.db.Exec(
		"UPDATE jobs SET status = ?, result_json = ?, error = ?, completed_at = ?, updated_at = ?, updated_at_ns = ? WHERE job_id = ?",
		status, string(resultJSON), errMsg, nowStr, nowStr, nowNS, jobID,
	)
	return err
}

func (s *Store) TimeoutJob(jobID string) error {
	nowStr, nowNS := nowTimestamps()
	_, err := s.db.Exec(
		"UPDATE jobs SET status = 'timed_out', completed_at = ?, updated_at = ?, updated_at_ns = ? WHERE job_id = ?",
		nowStr, nowStr, nowNS, jobID,
	)
	return err
}

func (s *Store) GetJob(jobID string) (*Job, error) {
	row := s.db.QueryRow("SELECT job_id, turn_id, tool, args_json, status, result_json, error, created_at, updated_at, created_at_ns, updated_at_ns, completed_at FROM jobs WHERE job_id = ?", jobID)
	var j Job
	var createdStr, updatedStr, argsStr, resultStr string
	var completedStr sql.NullString
	if err := row.Scan(&j.JobID, &j.TurnID, &j.Tool, &argsStr, &j.Status, &resultStr, &j.Error, &createdStr, &updatedStr, &j.CreatedAtNS, &j.UpdatedAtNS, &completedStr); err != nil {
		return nil, fmt.Errorf("job not found: %w", err)
	}
	if j.CreatedAtNS > 0 {
		j.CreatedAt = time.Unix(0, j.CreatedAtNS).UTC()
	} else {
		j.CreatedAt, _ = time.Parse(tsFormat, createdStr)
	}
	if j.UpdatedAtNS > 0 {
		j.UpdatedAt = time.Unix(0, j.UpdatedAtNS).UTC()
	} else {
		j.UpdatedAt, _ = time.Parse(tsFormat, updatedStr)
	}
	j.ArgsJSON = json.RawMessage(argsStr)
	j.ResultJSON = json.RawMessage(resultStr)
	if completedStr.Valid {
		t, _ := time.Parse(tsFormat, completedStr.String)
		j.CompletedAt = &t
	}
	return &j, nil
}

// ListTurns returns turns updated after the numeric nanosecond cursor,
// optionally filtered by status, in ascending (updated_at_ns, id) order. The
// id tie-breaker makes pagination deterministic when two rows share the exact
// same nanosecond: a cursor of (ns, id) never skips or repeats a tied row.
func (s *Store) ListTurns(sinceNS int64, sinceID, status string, limit int) ([]Turn, error) {
	query := "SELECT id, created_at, updated_at, created_at_ns, updated_at_ns, status, final_response, error, conversation_id FROM turns WHERE 1=1"
	var args []interface{}
	if sinceNS > 0 {
		if sinceID != "" {
			query += " AND (updated_at_ns > ? OR (updated_at_ns = ? AND id > ?))"
			args = append(args, sinceNS, sinceNS, sinceID)
		} else {
			query += " AND updated_at_ns > ?"
			args = append(args, sinceNS)
		}
	}
	if status != "" {
		query += " AND status = ?"
		args = append(args, status)
	}
	query += " ORDER BY updated_at_ns ASC, id ASC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing turns: %w", err)
	}
	defer rows.Close()

	var turns []Turn
	for rows.Next() {
		var t Turn
		var createdStr, updatedStr string
		if err := rows.Scan(&t.ID, &createdStr, &updatedStr, &t.CreatedAtNS, &t.UpdatedAtNS, &t.Status, &t.FinalResponse, &t.Error, &t.ConversationID); err != nil {
			return nil, fmt.Errorf("scanning turn: %w", err)
		}
		if t.CreatedAtNS > 0 {
			t.CreatedAt = time.Unix(0, t.CreatedAtNS).UTC()
		} else {
			t.CreatedAt, _ = time.Parse(tsFormat, createdStr)
		}
		if t.UpdatedAtNS > 0 {
			t.UpdatedAt = time.Unix(0, t.UpdatedAtNS).UTC()
		} else {
			t.UpdatedAt, _ = time.Parse(tsFormat, updatedStr)
		}
		turns = append(turns, t)
	}
	return turns, rows.Err()
}

// ListJobs mirrors ListTurns, using job_id as the deterministic tie-breaker.
func (s *Store) ListJobs(sinceNS int64, sinceID, status string, limit int) ([]Job, error) {
	query := "SELECT job_id, turn_id, tool, args_json, status, result_json, error, created_at, updated_at, created_at_ns, updated_at_ns, completed_at FROM jobs WHERE 1=1"
	var args []interface{}
	if sinceNS > 0 {
		if sinceID != "" {
			query += " AND (updated_at_ns > ? OR (updated_at_ns = ? AND job_id > ?))"
			args = append(args, sinceNS, sinceNS, sinceID)
		} else {
			query += " AND updated_at_ns > ?"
			args = append(args, sinceNS)
		}
	}
	if status != "" {
		query += " AND status = ?"
		args = append(args, status)
	}
	query += " ORDER BY updated_at_ns ASC, job_id ASC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing jobs: %w", err)
	}
	defer rows.Close()

	var jobs []Job
	for rows.Next() {
		var j Job
		var createdStr, updatedStr, argsStr, resultStr string
		var completedStr sql.NullString
		if err := rows.Scan(&j.JobID, &j.TurnID, &j.Tool, &argsStr, &j.Status, &resultStr, &j.Error, &createdStr, &updatedStr, &j.CreatedAtNS, &j.UpdatedAtNS, &completedStr); err != nil {
			return nil, fmt.Errorf("scanning job: %w", err)
		}
		if j.CreatedAtNS > 0 {
			j.CreatedAt = time.Unix(0, j.CreatedAtNS).UTC()
		} else {
			j.CreatedAt, _ = time.Parse(tsFormat, createdStr)
		}
		if j.UpdatedAtNS > 0 {
			j.UpdatedAt = time.Unix(0, j.UpdatedAtNS).UTC()
		} else {
			j.UpdatedAt, _ = time.Parse(tsFormat, updatedStr)
		}
		j.ArgsJSON = json.RawMessage(argsStr)
		j.ResultJSON = json.RawMessage(resultStr)
		if completedStr.Valid {
			t, _ := time.Parse(tsFormat, completedStr.String)
			j.CompletedAt = &t
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}
