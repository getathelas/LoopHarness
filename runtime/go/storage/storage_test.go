package storage

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := New(filepath.Join(t.TempDir(), "storage_test.db"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// insertTurnAt writes a turn with exact text + integer timestamps. Using raw
// SQL lets the tests pin nanosecond values that time.Now() cannot reliably
// produce (e.g. .123Z vs .123456789Z).
func insertTurnAt(t *testing.T, s *Store, id string, ns int64) {
	t.Helper()
	ts := time.Unix(0, ns).UTC().Format(tsFormat)
	_, err := s.db.Exec(
		"INSERT INTO turns (id, created_at, updated_at, created_at_ns, updated_at_ns, status, messages_json, final_response, error, user_id, conversation_id) VALUES (?, ?, ?, ?, ?, 'completed', '[]', 'done', '', '', '')",
		id, ts, ts, ns, ns,
	)
	if err != nil {
		t.Fatalf("insert turn %s: %v", id, err)
	}
}

func insertJobAt(t *testing.T, s *Store, id, turnID string, ns int64) {
	t.Helper()
	ts := time.Unix(0, ns).UTC().Format(tsFormat)
	_, err := s.db.Exec(
		"INSERT INTO jobs (job_id, turn_id, tool, args_json, status, result_json, error, created_at, updated_at, created_at_ns, updated_at_ns, completed_at) VALUES (?, ?, 'echo', '{}', 'completed', '{}', '', ?, ?, ?, ?, ?)",
		id, turnID, ts, ts, ns, ns, ts,
	)
	if err != nil {
		t.Fatalf("insert job %s: %v", id, err)
	}
}

func idsOfTurns(turns []Turn) []string {
	ids := make([]string, len(turns))
	for i, turn := range turns {
		ids[i] = turn.ID
	}
	return ids
}

func idsOfJobs(jobs []Job) []string {
	ids := make([]string, len(jobs))
	for i, job := range jobs {
		ids[i] = job.JobID
	}
	return ids
}

func assertIDs(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("ids = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ids = %v, want %v", got, want)
		}
	}
}

// The original implementation compared RFC3339Nano TEXT lexically, so
// "...00.123Z" > "...00.123456789Z" ('Z' > '4') and the newer row was lost.
func TestSubMillisecondAdjacency(t *testing.T) {
	s := newTestStore(t)
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	coarse := base.Add(123 * time.Millisecond).UnixNano()    // ...00.123Z
	fine := base.Add(123456789 * time.Nanosecond).UnixNano() // ...00.123456789Z
	insertTurnAt(t, s, "coarse", coarse)
	insertTurnAt(t, s, "fine", fine)

	// Strictly greater than the millisecond cursor must still return the
	// sub-millisecond row, even though its text form sorts before the cursor.
	turns, err := s.ListTurns(coarse, "", "", 10)
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	assertIDs(t, idsOfTurns(turns), []string{"fine"})

	turns, err = s.ListTurns(coarse-1, "", "", 10)
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	assertIDs(t, idsOfTurns(turns), []string{"coarse", "fine"})

	// A cursor equal to the newest row excludes it but nothing newer exists.
	turns, err = s.ListTurns(fine, "", "", 10)
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	assertIDs(t, idsOfTurns(turns), nil)
}

// A whole-second RFC3339Nano string ("...05Z") sorts AFTER a fractional one
// ("...05.05Z") lexically, but numerically it is earlier.
func TestWholeSecondVsFractionalBoundary(t *testing.T) {
	s := newTestStore(t)
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).UnixNano()
	half := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Add(50 * time.Millisecond).UnixNano()
	insertTurnAt(t, s, "whole", base)
	insertTurnAt(t, s, "half", half)

	turns, err := s.ListTurns(base, "", "", 10)
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	assertIDs(t, idsOfTurns(turns), []string{"half"})

	turns, err = s.ListTurns(half, "", "", 10)
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	assertIDs(t, idsOfTurns(turns), nil)
}

// Two rows sharing a nanosecond must be returned in a stable id order, and a
// (ns, id) cursor must be able to continue between them without drops.
func TestSameNanosecondTieBreak(t *testing.T) {
	s := newTestStore(t)
	ns := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Add(123 * time.Millisecond).UnixNano()
	for _, id := range []string{"c", "a", "b"} {
		insertTurnAt(t, s, id, ns)
	}

	turns, err := s.ListTurns(ns-1, "", "", 10)
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	assertIDs(t, idsOfTurns(turns), []string{"a", "b", "c"})

	page2, err := s.ListTurns(ns, "a", "", 10)
	if err != nil {
		t.Fatalf("ListTurns (page 2): %v", err)
	}
	assertIDs(t, idsOfTurns(page2), []string{"b", "c"})

	page3, err := s.ListTurns(ns, "b", "", 10)
	if err != nil {
		t.Fatalf("ListTurns (page 3): %v", err)
	}
	assertIDs(t, idsOfTurns(page3), []string{"c"})
}

func TestJobsSameNanosecondTieBreak(t *testing.T) {
	s := newTestStore(t)
	ns := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Add(123 * time.Millisecond).UnixNano()
	insertTurnAt(t, s, "parent", ns)
	for _, id := range []string{"jb", "ja", "jc"} {
		insertJobAt(t, s, id, "parent", ns)
	}

	jobs, err := s.ListJobs(ns-1, "", "", 10)
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	assertIDs(t, idsOfJobs(jobs), []string{"ja", "jb", "jc"})

	page2, err := s.ListJobs(ns, "ja", "", 10)
	if err != nil {
		t.Fatalf("ListJobs (page 2): %v", err)
	}
	assertIDs(t, idsOfJobs(page2), []string{"jb", "jc"})
}

// Deployed databases predate the *_ns columns. Verify both RFC3339Nano and
// plain RFC3339 strings are converted, and that reopening is idempotent.
func TestLegacyRowMigration(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	legacySchema := `
	CREATE TABLE turns (
		id TEXT PRIMARY KEY,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'running',
		messages_json TEXT NOT NULL,
		final_response TEXT NOT NULL DEFAULT '',
		error TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE jobs (
		job_id TEXT PRIMARY KEY,
		turn_id TEXT NOT NULL,
		tool TEXT NOT NULL,
		args_json TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'pending',
		result_json TEXT NOT NULL DEFAULT '',
		error TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		completed_at TEXT
	);
	`
	if _, err := db.Exec(legacySchema); err != nil {
		t.Fatalf("legacy schema: %v", err)
	}
	// RFC3339Nano with a 9-digit fraction and plain RFC3339 without a fraction.
	fracNano := "2026-01-02T03:04:05.123456789Z"
	whole := "2026-01-02T03:04:05Z"
	if _, err := db.Exec(
		"INSERT INTO turns (id, created_at, updated_at, status, messages_json) VALUES ('frac', ?, ?, 'completed', '[]')", fracNano, fracNano); err != nil {
		t.Fatalf("insert legacy frac: %v", err)
	}
	if _, err := db.Exec(
		"INSERT INTO turns (id, created_at, updated_at, status, messages_json) VALUES ('whole', ?, ?, 'completed', '[]')", whole, whole); err != nil {
		t.Fatalf("insert legacy whole: %v", err)
	}
	if _, err := db.Exec(
		"INSERT INTO jobs (job_id, turn_id, tool, args_json, status, created_at, updated_at) VALUES ('j1', 'frac', 'echo', '{}', 'completed', ?, ?)", fracNano, fracNano); err != nil {
		t.Fatalf("insert legacy job: %v", err)
	}
	db.Close()

	s, err := New(dbPath)
	if err != nil {
		t.Fatalf("New (migration): %v", err)
	}

	wantFrac := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC).UnixNano()
	wantWhole := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).UnixNano()
	var gotFrac, gotWhole int64
	if err := s.db.QueryRow("SELECT updated_at_ns FROM turns WHERE id = 'frac'").Scan(&gotFrac); err != nil {
		t.Fatalf("read frac ns: %v", err)
	}
	if err := s.db.QueryRow("SELECT updated_at_ns FROM turns WHERE id = 'whole'").Scan(&gotWhole); err != nil {
		t.Fatalf("read whole ns: %v", err)
	}
	if gotFrac != wantFrac || gotWhole != wantWhole {
		t.Fatalf("backfilled ns = (%d, %d), want (%d, %d)", gotFrac, gotWhole, wantFrac, wantWhole)
	}
	var jobNS int64
	if err := s.db.QueryRow("SELECT updated_at_ns FROM jobs WHERE job_id = 'j1'").Scan(&jobNS); err != nil {
		t.Fatalf("read job ns: %v", err)
	}
	if jobNS != wantFrac {
		t.Fatalf("job ns = %d, want %d", jobNS, wantFrac)
	}

	// Numeric filtering now works on the migrated rows.
	turns, err := s.ListTurns(wantWhole, "", "", 10)
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	assertIDs(t, idsOfTurns(turns), []string{"frac"})

	s.Close()

	// Reopening must not alter already-populated values or fail on duplicate
	// ALTER TABLE statements.
	again, err := New(dbPath)
	if err != nil {
		t.Fatalf("New (second open): %v", err)
	}
	defer again.Close()
	var againFrac int64
	if err := again.db.QueryRow("SELECT updated_at_ns FROM turns WHERE id = 'frac'").Scan(&againFrac); err != nil {
		t.Fatalf("read frac ns again: %v", err)
	}
	if againFrac != wantFrac {
		t.Fatalf("second open changed ns to %d, want %d", againFrac, wantFrac)
	}
}

// Every write path must maintain the integer column from the same clock read
// as the text column, so polling never depends on string formatting.
func TestWritesPopulateNanoseconds(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateTurn("t1", json.RawMessage(`[]`), "user", "conv"); err != nil {
		t.Fatalf("CreateTurn: %v", err)
	}
	if err := s.CompleteTurn("t1", "done", ""); err != nil {
		t.Fatalf("CompleteTurn: %v", err)
	}
	if err := s.CreateJob("j1", "t1", "echo", json.RawMessage(`{}`)); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	if err := s.CompleteJob("j1", json.RawMessage(`{}`), ""); err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}

	turn, err := s.GetTurn("t1")
	if err != nil {
		t.Fatalf("GetTurn: %v", err)
	}
	before := turn.UpdatedAtNS
	if before <= 0 {
		t.Fatalf("turn UpdatedAtNS = %d, want > 0", before)
	}
	if got := turn.UpdatedAt.UnixNano(); got != before {
		t.Fatalf("turn UpdatedAt = %d, ns column = %d", got, before)
	}
	if turn.UserID != "user" || turn.ConversationID != "conv" {
		t.Fatalf("legacy columns lost: user=%q conv=%q", turn.UserID, turn.ConversationID)
	}

	job, err := s.GetJob("j1")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if job.CreatedAtNS <= 0 || job.UpdatedAtNS <= 0 {
		t.Fatalf("job ns = (%d, %d), want > 0", job.CreatedAtNS, job.UpdatedAtNS)
	}
	if got := job.UpdatedAt.UnixNano(); got != job.UpdatedAtNS {
		t.Fatalf("job UpdatedAt = %d, ns column = %d", got, job.UpdatedAtNS)
	}
	if job.CompletedAt == nil {
		t.Fatal("CompletedAt should be set")
	}

	if err := s.TimeoutJob("j1"); err != nil {
		t.Fatalf("TimeoutJob: %v", err)
	}
	job, err = s.GetJob("j1")
	if err != nil {
		t.Fatalf("GetJob after timeout: %v", err)
	}
	if job.Status != "timed_out" || job.UpdatedAtNS <= before {
		t.Fatalf("timeout job status=%q ns=%d", job.Status, job.UpdatedAtNS)
	}
}
