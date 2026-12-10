package sessions

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// linesOf returns the string slice stored in checks under key ("errors" or "warnings").
func linesOf(t *testing.T, checks map[string]any, key string) []string {
	t.Helper()
	lines, ok := checks[key].([]string)
	if !ok {
		t.Fatalf("checks[%q] missing []string: %v", key, checks[key])
	}
	return lines
}

// A clean rescue is healthy and complete: it opens, passes integrity_check, foreign keys, schema check, marker cleanup,
// search index checks, and row count checks (accounting for excluded rows). Missing source tables do not count as loss.
// Upstream: test_recovery_without_delivery_ledger_is_not_lossy.
func TestVerifyPassesARescueThatLostNothing(t *testing.T) {
	t.Parallel()
	path := rescuedDB(t,
		`INSERT INTO sessions (id, profile, source, started_at) VALUES ('s', 'work', 'cli', 1)`,
		`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('s', 'user', 'hello', 1, 'u1'),
			('s', 'assistant', 'hi', 2, 'u2')`,
	)
	copies := map[string]*copyReport{
		"sessions":             {Status: "complete", SourceRows: 1},
		"messages":             {Status: "complete", SourceRows: 2},
		"state_meta":           {Status: "complete", SourceRows: 4, Excluded: 4},
		"delivery_obligations": {Status: "missing"},
	}
	healthy, checks, sessionCount, messageCount := verify(t.Context(), path, copies, finalized(t, path, false), false)
	if !healthy || checks["healthy"] != true || checks["complete"] != true || checks["loss_detected"] != false {
		t.Errorf("checks = (healthy=%v, complete=%v, loss_detected=%v), want healthy and complete without loss: %v", healthy,
			checks["complete"], checks["loss_detected"], checks)
	}
	if errs, warned := linesOf(t, checks, "errors"), linesOf(t, checks, "warnings"); len(errs)+len(warned) > 0 {
		t.Errorf("unexpected errors=%v warnings=%v", errs, warned)
	}
	if sessionCount != 1 || messageCount != 2 {
		t.Errorf("counts = (%d sessions, %d messages), want (1, 2)", sessionCount, messageCount)
	}
	for key, want := range map[string]any{
		"opens_cleanly":     true,
		"integrity_check":   []string{"ok"},
		"foreign_key_check": [][]any{},
		"layout":            []string{},
		"pending_keys":      []string{},
		"fts_checks":        map[string]string{"messages_fts": "ok", "messages_fts_trigram": "ok", "messages_fts_cjk": "ok"},
	} {
		if !reflect.DeepEqual(checks[key], want) {
			t.Errorf("checks[%s] = %#v, want %#v", key, checks[key], want)
		}
	}
}

// Each copied table is checked against its source row count minus finalized deletions; shortfalls fail full rescues and warn in partial
// mode. Upstream: test_recovery_flags_delivery_obligation_count_mismatch_as_loss.
func TestVerifyHoldsEachTableToTheDamagedCount(t *testing.T) {
	t.Parallel()
	statements := []string{
		`INSERT INTO system_prompts (hash, prompt) VALUES ('p', 'a prompt'), ('unused', 'a prompt no session uses')`,
		`INSERT INTO sessions (id, profile, source, started_at, system_prompt_hash) VALUES ('s', 'work', 'cli', 1, 'p')`,
		`INSERT INTO delivery_obligations (obligation_id, session_key, platform, chat_id, content, state, created_at, updated_at) VALUES
			('ob-a', 'k', 'telegram', 'chat-1', 'owed reply', 'pending', 1, 1)`,
	}
	// Source DB had 2 prompts (1 unused, pruned during finalize) and 2 delivery obligations.
	copies := func() map[string]*copyReport {
		return map[string]*copyReport{
			"system_prompts":       {Status: "complete", SourceRows: 2},
			"sessions":             {Status: "complete", SourceRows: 1},
			"delivery_obligations": {Status: "complete", SourceRows: 2},
		}
	}
	short := "Table delivery_obligations has 1 row in the new database (2 expected)."
	full := rescuedDB(t, statements...)
	healthy, checks, _, _ := verify(t.Context(), full, copies(), finalized(t, full, false), false)
	if healthy || checks["complete"] != false || checks["loss_detected"] != false || !slices.Equal(linesOf(t, checks, "errors"), []string{short}) {
		t.Errorf("full rescue with missing row: healthy=%v loss_detected=%v errors=%v, want unhealthy with %q", healthy,
			checks["loss_detected"], checks["errors"], short)
	}
	partial := rescuedDB(t, statements...)
	healthy, checks, _, _ = verify(t.Context(), partial, copies(), finalized(t, partial, true), true)
	if !healthy || checks["complete"] != false || checks["loss_detected"] != true || len(linesOf(t, checks, "errors")) > 0 ||
		!slices.Equal(linesOf(t, checks, "warnings"), []string{short}) {
		t.Errorf("partial rescue with missing row: healthy=%v loss_detected=%v errors=%v warnings=%v, want healthy+lossy with warning %q",
			healthy, checks["loss_detected"], checks["errors"], checks["warnings"], short)
	}
}

// Partial rescues accept reconstructed stand-in sessions when message copy succeeds, but fail when messages cannot be copied.
// Upstream: test_partial_recovery_keeps_messages_when_sessions_are_unsalvageable.
func TestVerifyTellsTheLossesAPartialRescueAccepts(t *testing.T) {
	t.Parallel()
	path := rescuedDB(t,
		`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('doomed-a', 'user', 'irreplaceable', 1, 'a1'),
			('doomed-a', 'user', 'irreplaceable too', 2, 'a2'), ('doomed-b', 'user', 'kept as well', 3, 'b1')`,
	)
	cleanup := finalized(t, path, true)
	healthy, checks, sessionCount, messageCount := verify(t.Context(), path, map[string]*copyReport{
		"sessions": {Status: "failed"},
		"messages": {Status: "complete", SourceRows: 3},
	}, cleanup, true)
	want := []string{"Copy of sessions failed.", "Reconstructed 2 sessions as stand-in sessions to preserve 3 messages. Titles, models, timestamps, and costs for those sessions are lost."}
	if !healthy || checks["loss_detected"] != true || checks["complete"] != false || sessionCount != 2 || messageCount != 3 ||
		!slices.Equal(linesOf(t, checks, "warnings"), want) {
		t.Errorf("stand-in rescue: healthy=%v loss_detected=%v counts=(%d,%d) warnings=%v, want healthy+lossy (2,3) %v",
			healthy, checks["loss_detected"], sessionCount, messageCount, checks["warnings"], want)
	}
	if !reflect.DeepEqual(checks["foreign_key_check"], [][]any{}) {
		t.Errorf("foreign key violations remained after stand-in creation: %v", checks["foreign_key_check"])
	}
	healthy, checks, _, _ = verify(t.Context(), path, map[string]*copyReport{
		"sessions": {Status: "failed"},
		"messages": {Status: "failed"},
	}, cleanup, true)
	if healthy || !slices.Contains(linesOf(t, checks, "errors"), "Copy of messages failed.") {
		t.Errorf("partial rescue without messages: healthy=%v errors=%v, want unhealthy", healthy, checks["errors"])
	}
}

// Broken foreign keys and leftover recovery markers report explicit verification errors.
func TestVerifyFindsBrokenLinksAndLeftMarkers(t *testing.T) {
	t.Parallel()
	path := rescuedDB(t,
		`INSERT INTO sessions (id, profile, source, started_at) VALUES ('s', 'work', 'cli', 1)`,
		`INSERT INTO messages (id, session_id, role, content, timestamp, message_uid) VALUES (1, 'gone', 'user', 'no session', 1, 'u1')`,
		`INSERT INTO state_meta (key, value) VALUES ('fts_stale', '1')`,
	)
	healthy, checks, _, _ := verify(t.Context(), path, nil, map[string]int64{}, false)
	if healthy || checks["loss_detected"] != false {
		t.Errorf("broken rescue: healthy=%v loss_detected=%v, want unhealthy without accepted loss", healthy, checks["loss_detected"])
	}
	if want := [][]any{{"messages", int64(1), "sessions", int64(0)}}; !reflect.DeepEqual(checks["foreign_key_check"], want) {
		t.Errorf("foreign_key_check = %#v, want %#v", checks["foreign_key_check"], want)
	}
	if want := []string{"fts_stale"}; !reflect.DeepEqual(checks["pending_keys"], want) {
		t.Errorf("pending_keys = %#v, want %#v", checks["pending_keys"], want)
	}
	want := []string{"Foreign key check found 1 row referencing missing rows.",
		"Damaged file markers and stale search index flags remained in the new database: fts_stale."}
	if errs := linesOf(t, checks, "errors"); !slices.Equal(errs, want) {
		t.Errorf("errors = %v, want %v", errs, want)
	}
}

// Implausible timestamps in every non-stand-in row indicate shifted column order during raw-page reconstruction.
// Isolated bad timestamps and empty tables do not fail. Upstream: tests/hermes_cli/test_session_recovery_lost_and_found.py
// (:786, :812, :828, :1140).
func TestImplausibleTimesFindCellsInTheWrongColumns(t *testing.T) {
	t.Parallel()
	standIn := fmt.Sprintf(standInTitle, 1)
	for _, c := range []struct {
		what       string
		statements []string
		flagged    []string
	}{
		{"every session start at 0", []string{
			`INSERT INTO sessions (id, profile, source, started_at) VALUES ('a', 'work', 'cli', 0), ('b', 'work', 'cli', 0), ('c', 'work', 'cli', 0)`,
			`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('a', 'user', 'hi', 1750000000, 'u1')`,
		}, []string{"sessions.started_at"}},
		{"every message time before the floor", []string{
			`INSERT INTO sessions (id, profile, source, started_at) VALUES ('a', 'work', 'cli', 1750000000)`,
			`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('a', 'user', 'hi', 0, 'u1'), ('a', 'user', 'yo', 7, 'u2')`,
		}, []string{"messages.timestamp"}},
		{"one torn session start of three", []string{
			`INSERT INTO sessions (id, profile, source, started_at) VALUES ('a', 'work', 'cli', 0), ('b', 'work', 'cli', 1750000000),
				('c', 'work', 'cli', 1750000001)`,
			`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('b', 'user', 'hi', 1750000000, 'u1')`,
		}, nil},
		{"stand-ins only", []string{
			fmt.Sprintf(`INSERT INTO sessions (id, profile, source, started_at, title) VALUES ('a', 'work', 'recovered', 0, '%s')`, standIn),
			`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('a', 'user', 'hi', 1750000000, 'u1')`,
		}, nil},
		{"a stand-in and a session at 0 without a title", []string{
			fmt.Sprintf(`INSERT INTO sessions (id, profile, source, started_at, title) VALUES ('a', 'work', 'recovered', 0, '%s'),
				('b', 'work', 'cli', 0, NULL)`, standIn),
			`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('a', 'user', 'hi', 1750000000, 'u1')`,
		}, []string{"sessions.started_at"}},
		{"no rows", nil, nil},
	} {
		path := rescuedDB(t, c.statements...)
		found, err := implausibleTimes(t.Context(), openDB(t, "file:"+path+"?mode=ro"))
		if err != nil {
			t.Fatalf("%s: %v", c.what, err)
		}
		var flagged []string
		for _, line := range found {
			column, _, _ := strings.Cut(line, " ")
			flagged = append(flagged, column)
		}
		if !slices.Equal(flagged, c.flagged) {
			t.Errorf("%s: flagged = %v (%v), want %v", c.what, flagged, found, c.flagged)
		}
	}
}

// Raw-page rescues are never complete: they set loss_detected, emit rebuiltWarning (and headerWarning when zeroed),
// and fail health on unrecognized layouts or all-implausible timestamps. Upstream:
// test_lost_and_found_lane_recovers_schema_unreadable_source,
// test_lost_and_found_lane_recovers_page1_header_damaged_source,
// test_recovery_lane_refuses_to_verify_when_rows_matched_no_layout,
// test_lost_and_found_lane_refuses_to_verify_a_physically_shifted_source.
func TestVerifyBestEffortNeverCallsARebuildComplete(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	good := rescuedDB(t,
		`INSERT INTO sessions (id, profile, source, started_at) VALUES ('s', 'work', 'cli', 1750000000)`,
		`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('s', 'user', 'payload', 1750000001, 'u1')`,
	)
	cleanup := finalized(t, good, true)
	healthy, checks, _, _ := verify(ctx, good, map[string]*copyReport{}, cleanup, true)
	if !healthy {
		t.Fatalf("rebuilt DB failed pre-best-effort verification: %v", checks["errors"])
	}
	if !verifyBestEffort(ctx, good, map[string]any{"best_effort": true, "header_zeroed": true}, checks) || checks["healthy"] != true ||
		checks["complete"] != false || checks["loss_detected"] != true || len(linesOf(t, checks, "errors")) > 0 ||
		!slices.Equal(linesOf(t, checks, "warnings"), []string{rebuiltWarning, headerWarning}) {
		t.Errorf("sound rebuild: healthy=%v complete=%v loss_detected=%v errors=%v warnings=%v", checks["healthy"],
			checks["complete"], checks["loss_detected"], checks["errors"], checks["warnings"])
	}
	_, checks, _, _ = verify(ctx, good, map[string]*copyReport{}, cleanup, true)
	guessed := map[string]any{"unrecognized_layout_rows": int64(3), "unrecognized_layout_widths": map[string][]int{"sessions": {12, 9},
		"messages": {7}}}
	want := "3 rows reconstructed from raw pages matched no known schema layout and had to be mapped by position (messages rows with 7 " +
		"fields, sessions rows with 9/12 fields), so columns may be shifted. Inspect those sessions before using them."
	if verifyBestEffort(ctx, good, guessed, checks) || checks["healthy"] != false || !slices.Equal(linesOf(t, checks, "errors"), []string{want}) ||
		!slices.Equal(linesOf(t, checks, "warnings"), []string{rebuiltWarning}) {
		t.Errorf("positional rebuild: healthy=%v errors=%v warnings=%v, want unhealthy with %q",
			checks["healthy"], checks["errors"], checks["warnings"], want)
	}
	shifted := rescuedDB(t,
		`INSERT INTO sessions (id, profile, source, started_at) VALUES ('s', 'work', 'cli', 0)`,
		`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('s', 'user', 'payload', 12, 'u1')`,
	)
	_, checks, _, _ = verify(ctx, shifted, map[string]*copyReport{}, finalized(t, shifted, true), true)
	if verifyBestEffort(ctx, shifted, map[string]any{}, checks) || checks["healthy"] != false {
		t.Fatalf("rebuild with all implausible timestamps passed health check: %v", checks["errors"])
	}
	errs := linesOf(t, checks, "errors")
	if len(errs) != 2 || !strings.HasPrefix(errs[0], "sessions.started_at is implausible in all 1 row") ||
		!strings.HasPrefix(errs[1], "messages.timestamp is implausible in all 1 row") {
		t.Errorf("errors = %v, want started_at and timestamp implausibility errors", errs)
	}
}
