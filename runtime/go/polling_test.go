package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/getathelas/LoopHarness/runtime/go/storage"
)

func setupPollingTest(t *testing.T) (*storage.Store, *httptest.Server, func()) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "loop_poll_test.db")

	store, err := storage.New(dbPath)
	if err != nil {
		t.Fatalf("storage: %v", err)
	}

	secret := "test-secret"
	mux := http.NewServeMux()
	mux.HandleFunc("GET /turns", authMiddleware(secret, handleListTurns(store)))
	mux.HandleFunc("GET /jobs", authMiddleware(secret, handleListJobs(store)))
	srv := httptest.NewServer(mux)

	cleanup := func() {
		srv.Close()
		store.Close()
	}
	return store, srv, cleanup
}

func doGet(t *testing.T, srv *httptest.Server, path string) map[string]json.RawMessage {
	t.Helper()
	req, _ := http.NewRequest("GET", srv.URL+path, nil)
	req.Header.Set("Authorization", "Bearer test-secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request %s: %v", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d for %s: %s", resp.StatusCode, path, body)
	}
	var result map[string]json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return result
}

func TestPollTurnsSinceFilter(t *testing.T) {
	store, srv, cleanup := setupPollingTest(t)
	defer cleanup()

	// Insert turns at staggered timestamps
	store.CreateTurn("t1", json.RawMessage(`[{"role":"user","content":"a"}]`), "", "")
	time.Sleep(10 * time.Millisecond)
	midpoint := time.Now().UTC()
	time.Sleep(10 * time.Millisecond)
	store.CreateTurn("t2", json.RawMessage(`[{"role":"user","content":"b"}]`), "", "")
	time.Sleep(10 * time.Millisecond)
	store.CreateTurn("t3", json.RawMessage(`[{"role":"user","content":"c"}]`), "", "")

	// Poll without since — should return all 3
	result := doGet(t, srv, "/turns")
	var allTurns []json.RawMessage
	json.Unmarshal(result["turns"], &allTurns)
	if len(allTurns) != 3 {
		t.Fatalf("expected 3 turns, got %d", len(allTurns))
	}

	// Poll with since=midpoint — should return only t2 and t3
	sinceStr := midpoint.Format(time.RFC3339Nano)
	result = doGet(t, srv, "/turns?since="+sinceStr)
	var newTurns []json.RawMessage
	json.Unmarshal(result["turns"], &newTurns)
	if len(newTurns) != 2 {
		t.Fatalf("expected 2 turns after since, got %d", len(newTurns))
	}

	// Verify server_time is present
	if _, ok := result["server_time"]; !ok {
		t.Fatal("missing server_time in response")
	}
}

func TestPollTurnsStatusFilter(t *testing.T) {
	store, srv, cleanup := setupPollingTest(t)
	defer cleanup()

	store.CreateTurn("t1", json.RawMessage(`[]`), "", "")
	store.CreateTurn("t2", json.RawMessage(`[]`), "", "")
	store.CreateTurn("t3", json.RawMessage(`[]`), "", "")

	store.CompleteTurn("t1", "done", "")
	store.CompleteTurn("t2", "", "oops")

	// Filter status=completed
	result := doGet(t, srv, "/turns?status=completed")
	var turns []json.RawMessage
	json.Unmarshal(result["turns"], &turns)
	if len(turns) != 1 {
		t.Fatalf("expected 1 completed turn, got %d", len(turns))
	}

	// Filter status=error
	result = doGet(t, srv, "/turns?status=error")
	json.Unmarshal(result["turns"], &turns)
	if len(turns) != 1 {
		t.Fatalf("expected 1 error turn, got %d", len(turns))
	}

	// Filter status=running
	result = doGet(t, srv, "/turns?status=running")
	json.Unmarshal(result["turns"], &turns)
	if len(turns) != 1 {
		t.Fatalf("expected 1 running turn, got %d", len(turns))
	}
}

func TestPollServerTimeMonotonic(t *testing.T) {
	_, srv, cleanup := setupPollingTest(t)
	defer cleanup()

	// First poll: get server_time
	result1 := doGet(t, srv, "/turns")
	var st1 string
	json.Unmarshal(result1["server_time"], &st1)
	t1, err := time.Parse(time.RFC3339Nano, st1)
	if err != nil {
		t.Fatalf("parse server_time: %v", err)
	}

	time.Sleep(10 * time.Millisecond)

	// Second poll: use previous server_time as since
	result2 := doGet(t, srv, "/turns?since="+st1)
	var st2 string
	json.Unmarshal(result2["server_time"], &st2)
	t2, err := time.Parse(time.RFC3339Nano, st2)
	if err != nil {
		t.Fatalf("parse server_time: %v", err)
	}

	if !t2.After(t1) {
		t.Fatalf("server_time not monotonic: %s >= %s", st1, st2)
	}
}

func TestPollTurnsLimit(t *testing.T) {
	store, srv, cleanup := setupPollingTest(t)
	defer cleanup()

	for i := 0; i < 5; i++ {
		store.CreateTurn(fmt.Sprintf("t%d", i), json.RawMessage(`[]`), "", "")
	}

	result := doGet(t, srv, "/turns?limit=2")
	var turns []json.RawMessage
	json.Unmarshal(result["turns"], &turns)
	if len(turns) != 2 {
		t.Fatalf("expected 2 turns with limit=2, got %d", len(turns))
	}
}

func TestPollJobsSinceFilter(t *testing.T) {
	store, srv, cleanup := setupPollingTest(t)
	defer cleanup()

	store.CreateTurn("t1", json.RawMessage(`[]`), "", "")

	store.CreateJob("j1", "t1", "echo", json.RawMessage(`{"text":"a"}`))
	time.Sleep(10 * time.Millisecond)
	midpoint := time.Now().UTC()
	time.Sleep(10 * time.Millisecond)
	store.CreateJob("j2", "t1", "echo", json.RawMessage(`{"text":"b"}`))

	// All jobs
	result := doGet(t, srv, "/jobs")
	var allJobs []json.RawMessage
	json.Unmarshal(result["jobs"], &allJobs)
	if len(allJobs) != 2 {
		t.Fatalf("expected 2 jobs, got %d", len(allJobs))
	}

	// Since filter
	sinceStr := midpoint.Format(time.RFC3339Nano)
	result = doGet(t, srv, "/jobs?since="+sinceStr)
	var newJobs []json.RawMessage
	json.Unmarshal(result["jobs"], &newJobs)
	if len(newJobs) != 1 {
		t.Fatalf("expected 1 job after since, got %d", len(newJobs))
	}
}

func TestPollJobsStatusFilter(t *testing.T) {
	store, srv, cleanup := setupPollingTest(t)
	defer cleanup()

	store.CreateTurn("t1", json.RawMessage(`[]`), "", "")
	store.CreateJob("j1", "t1", "echo", json.RawMessage(`{}`))
	store.CreateJob("j2", "t1", "echo", json.RawMessage(`{}`))
	store.CreateJob("j3", "t1", "echo", json.RawMessage(`{}`))

	store.CompleteJob("j1", json.RawMessage(`{"ok":true}`), "")
	store.CompleteJob("j2", nil, "fail")

	// Filter status=completed
	result := doGet(t, srv, "/jobs?status=completed")
	var jobs []json.RawMessage
	json.Unmarshal(result["jobs"], &jobs)
	if len(jobs) != 1 {
		t.Fatalf("expected 1 completed job, got %d", len(jobs))
	}

	// Filter status=pending
	result = doGet(t, srv, "/jobs?status=pending")
	json.Unmarshal(result["jobs"], &jobs)
	if len(jobs) != 1 {
		t.Fatalf("expected 1 pending job, got %d", len(jobs))
	}
}

func TestPollTurnsAuth(t *testing.T) {
	_, srv, cleanup := setupPollingTest(t)
	defer cleanup()

	req, _ := http.NewRequest("GET", srv.URL+"/turns", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if resp.StatusCode != 401 {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}
}

// decodeCursorEnvelope extracts the opaque cursor token and the legacy
// server_time rendering from a poll response.
func decodeCursorEnvelope(t *testing.T, result map[string]json.RawMessage) (cursor, cursorID, serverTime string) {
	t.Helper()
	fields := map[string]*string{
		"cursor":      &cursor,
		"cursor_id":   &cursorID,
		"server_time": &serverTime,
	}
	for name, dst := range fields {
		if raw, ok := result[name]; ok {
			if err := json.Unmarshal(raw, dst); err != nil {
				t.Fatalf("decode %s: %v", name, err)
			}
		}
	}
	return
}

func countItems(t *testing.T, result map[string]json.RawMessage, key string) int {
	t.Helper()
	var items []json.RawMessage
	if err := json.Unmarshal(result[key], &items); err != nil {
		t.Fatalf("decode %s: %v", key, err)
	}
	return len(items)
}

// The numeric cursor must be echoed byte-for-byte by clients and must not
// skip a row written after the previous poll.
func TestPollCursorExactRoundTrip(t *testing.T) {
	store, srv, cleanup := setupPollingTest(t)
	defer cleanup()

	store.CreateTurn("t1", json.RawMessage(`[]`), "", "")
	t1, err := store.GetTurn("t1")
	if err != nil {
		t.Fatalf("GetTurn: %v", err)
	}

	first := doGet(t, srv, "/turns")
	cursor, cursorID, serverTime := decodeCursorEnvelope(t, first)
	if want := strconv.FormatInt(t1.UpdatedAtNS, 10); cursor != want {
		t.Fatalf("cursor = %q, want %q", cursor, want)
	}
	if cursorID != "t1" {
		t.Fatalf("cursor_id = %q, want t1", cursorID)
	}
	st, err := time.Parse(time.RFC3339Nano, serverTime)
	if err != nil {
		t.Fatalf("parse server_time: %v", err)
	}
	if st.UnixNano() != t1.UpdatedAtNS {
		t.Fatalf("server_time ns = %d, cursor ns = %d", st.UnixNano(), t1.UpdatedAtNS)
	}

	store.CreateTurn("t2", json.RawMessage(`[]`), "", "")
	for _, query := range []string{
		"/turns?cursor=" + cursor + "&cursor_id=" + url.QueryEscape(cursorID),
		"/turns?since_ns=" + cursor,
	} {
		result := doGet(t, srv, query)
		if got := countItems(t, result, "turns"); got != 1 {
			t.Fatalf("%s returned %d turns, want 1", query, got)
		}
		next, nextID, _ := decodeCursorEnvelope(t, result)
		t2, err := store.GetTurn("t2")
		if err != nil {
			t.Fatalf("GetTurn t2: %v", err)
		}
		if next != strconv.FormatInt(t2.UpdatedAtNS, 10) || nextID != "t2" {
			t.Fatalf("second cursor = (%q, %q), want (%d, t2)", next, nextID, t2.UpdatedAtNS)
		}
	}
}

// Legacy RFC3339 `since` strings are converted to the same nanosecond domain
// instead of being compared as text.
func TestPollLegacyRFC3339Since(t *testing.T) {
	store, srv, cleanup := setupPollingTest(t)
	defer cleanup()

	store.CreateTurn("t1", json.RawMessage(`[]`), "", "")
	t1, err := store.GetTurn("t1")
	if err != nil {
		t.Fatalf("GetTurn: %v", err)
	}
	ns := t1.UpdatedAtNS

	exact := time.Unix(0, ns).UTC().Format(time.RFC3339Nano)
	if got := countItems(t, doGet(t, srv, "/turns?since="+url.QueryEscape(exact)), "turns"); got != 0 {
		t.Fatalf("since == row timestamp returned %d turns, want 0", got)
	}
	before := time.Unix(0, ns-1).UTC().Format(time.RFC3339Nano)
	if got := countItems(t, doGet(t, srv, "/turns?since="+url.QueryEscape(before)), "turns"); got != 1 {
		t.Fatalf("since = row-1ns returned %d turns, want 1", got)
	}
	// Old clients round-trip a millisecond-truncated cursor; the row is
	// re-delivered, which the iOS dedup layer already handles.
	truncated := time.Unix(0, ns-1).UTC().Truncate(time.Millisecond).Format(time.RFC3339)
	if got := countItems(t, doGet(t, srv, "/turns?since="+url.QueryEscape(truncated)), "turns"); got != 1 {
		t.Fatalf("truncated since returned %d turns, want 1", got)
	}

	// A malformed cursor is ignored so the legacy `since` still applies.
	path := "/turns?cursor=not-a-number&since=" + url.QueryEscape(exact)
	if got := countItems(t, doGet(t, srv, path), "turns"); got != 0 {
		t.Fatalf("malformed cursor with legacy since returned %d turns, want 0", got)
	}
}

func TestPollJobsCursorExactRoundTrip(t *testing.T) {
	store, srv, cleanup := setupPollingTest(t)
	defer cleanup()

	store.CreateTurn("t1", json.RawMessage(`[]`), "", "")
	store.CreateJob("j1", "t1", "echo", json.RawMessage(`{}`))
	j1, err := store.GetJob("j1")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}

	result := doGet(t, srv, "/jobs")
	cursor, cursorID, serverTime := decodeCursorEnvelope(t, result)
	if want := strconv.FormatInt(j1.UpdatedAtNS, 10); cursor != want {
		t.Fatalf("cursor = %q, want %q", cursor, want)
	}
	if cursorID != "j1" {
		t.Fatalf("cursor_id = %q, want j1", cursorID)
	}
	st, err := time.Parse(time.RFC3339Nano, serverTime)
	if err != nil {
		t.Fatalf("parse server_time: %v", err)
	}
	if st.UnixNano() != j1.UpdatedAtNS {
		t.Fatalf("server_time ns = %d, cursor ns = %d", st.UnixNano(), j1.UpdatedAtNS)
	}

	store.CreateJob("j2", "t1", "echo", json.RawMessage(`{}`))
	result = doGet(t, srv, "/jobs?cursor="+cursor+"&cursor_id="+url.QueryEscape(cursorID))
	if got := countItems(t, result, "jobs"); got != 1 {
		t.Fatalf("jobs poll returned %d jobs, want 1", got)
	}
}

// A client clock ahead of the runner must never move the cursor backwards.
func TestPollCursorNeverRegresses(t *testing.T) {
	_, srv, cleanup := setupPollingTest(t)
	defer cleanup()

	future := time.Now().Add(time.Hour).UnixNano()
	result := doGet(t, srv, "/turns?cursor="+strconv.FormatInt(future, 10))
	cursor, _, _ := decodeCursorEnvelope(t, result)
	got, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil {
		t.Fatalf("parse cursor %q: %v", cursor, err)
	}
	if got < future {
		t.Fatalf("cursor regressed to %d from %d", got, future)
	}
}
