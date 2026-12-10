package sessions

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// linesOf returns the lines that verify wrote under the key, errors or warnings
func linesOf(t *testing.T, checks map[string]any, key string) []string {
	t.Helper()
	lines, ok := checks[key].([]string)
	if !ok {
		t.Fatalf("the checks have no list of %s: %v", key, checks[key])
	}
	return lines
}

// A rescue that lost nothing is healthy and complete: it opens and works, its integrity check answers ok, no row names a missing row,
// its layout is the declared one, no marker of the damaged file stayed, each search index passes its check, and every table holds the
// rows of the damaged table less those the copy left out for the new database to make again. A table the damaged database lacks is no
// loss. Upstream: test_recovery_without_delivery_ledger_is_not_lossy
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
		t.Errorf("the rescue reads as healthy %v, complete %v and lossy %v, want healthy and complete without loss: %v", healthy,
			checks["complete"], checks["loss_detected"], checks)
	}
	if errs, warned := linesOf(t, checks, "errors"), linesOf(t, checks, "warnings"); len(errs)+len(warned) > 0 {
		t.Errorf("the rescue found the errors %v and the warnings %v", errs, warned)
	}
	if sessionCount != 1 || messageCount != 2 {
		t.Errorf("the rescue counts %d sessions and %d messages, want 1 and 2", sessionCount, messageCount)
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
			t.Errorf("the check %s reads %#v, want %#v", key, checks[key], want)
		}
	}
}

// Every copied table is held to the row count of the damaged table, less the rows finalize removed: a shortfall is an error of a full
// rescue and a loss that a partial rescue accepts. Upstream: test_recovery_flags_delivery_obligation_count_mismatch_as_loss
func TestVerifyHoldsEachTableToTheDamagedCount(t *testing.T) {
	t.Parallel()
	statements := []string{
		`INSERT INTO system_prompts (hash, prompt) VALUES ('p', 'a prompt'), ('unused', 'a prompt no session uses')`,
		`INSERT INTO sessions (id, profile, source, started_at, system_prompt_hash) VALUES ('s', 'work', 'cli', 1, 'p')`,
		`INSERT INTO delivery_obligations (obligation_id, session_key, platform, chat_id, content, state, created_at, updated_at) VALUES
			('ob-a', 'k', 'telegram', 'chat-1', 'owed reply', 'pending', 1, 1)`,
	}
	// The damaged database held two prompts, one of which no session used and finalize removed, and two owed replies
	copies := func() map[string]*copyReport {
		return map[string]*copyReport{
			"system_prompts":       {Status: "complete", SourceRows: 2},
			"sessions":             {Status: "complete", SourceRows: 1},
			"delivery_obligations": {Status: "complete", SourceRows: 2},
		}
	}
	short := "The table delivery_obligations has 1 row in the new database, and 2 were expected."
	full := rescuedDB(t, statements...)
	healthy, checks, _, _ := verify(t.Context(), full, copies(), finalized(t, full, false), false)
	if healthy || checks["complete"] != false || checks["loss_detected"] != false || !slices.Equal(linesOf(t, checks, "errors"), []string{short}) {
		t.Errorf("a full rescue that lost a row reads as healthy %v and lossy %v with the errors %v, want unhealthy with only %q", healthy,
			checks["loss_detected"], checks["errors"], short)
	}
	partial := rescuedDB(t, statements...)
	healthy, checks, _, _ = verify(t.Context(), partial, copies(), finalized(t, partial, true), true)
	if !healthy || checks["complete"] != false || checks["loss_detected"] != true || len(linesOf(t, checks, "errors")) > 0 ||
		!slices.Equal(linesOf(t, checks, "warnings"), []string{short}) {
		t.Errorf("a partial rescue that lost a row reads as healthy %v and lossy %v with the errors %v and the warnings %v, want healthy and "+
			"lossy with only %q", healthy, checks["loss_detected"], checks["errors"], checks["warnings"], short)
	}
}

// Messages kept under stand-in sessions are a loss that a partial rescue accepts, also when no session row could be copied, and it
// says so. Messages that could not be copied at all are an error even in a partial rescue. Upstream:
// test_partial_recovery_keeps_messages_when_sessions_are_unsalvageable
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
	want := []string{"The copy of sessions failed.", "2 sessions could not be rescued and were reconstructed as stand-in sessions to keep 3 " +
		"messages. Their titles, models, times and costs are lost."}
	if !healthy || checks["loss_detected"] != true || checks["complete"] != false || sessionCount != 2 || messageCount != 3 ||
		!slices.Equal(linesOf(t, checks, "warnings"), want) {
		t.Errorf("the rescue of messages without sessions reads as healthy %v and lossy %v with %d sessions, %d messages and the warnings %v, "+
			"want healthy and lossy with 2 sessions, 3 messages and %v", healthy, checks["loss_detected"], sessionCount, messageCount,
			checks["warnings"], want)
	}
	if !reflect.DeepEqual(checks["foreign_key_check"], [][]any{}) {
		t.Errorf("the stand-ins left rows that name a missing row: %v", checks["foreign_key_check"])
	}
	healthy, checks, _, _ = verify(t.Context(), path, map[string]*copyReport{
		"sessions": {Status: "failed"},
		"messages": {Status: "failed"},
	}, cleanup, true)
	if healthy || !slices.Contains(linesOf(t, checks, "errors"), "The copy of messages failed.") {
		t.Errorf("a partial rescue that copied no message reads as healthy %v with the errors %v", healthy, checks["errors"])
	}
}

// A row that names a missing row and a marker of the damaged file are errors, each with what was found
func TestVerifyFindsBrokenLinksAndLeftMarkers(t *testing.T) {
	t.Parallel()
	path := rescuedDB(t,
		`INSERT INTO sessions (id, profile, source, started_at) VALUES ('s', 'work', 'cli', 1)`,
		`INSERT INTO messages (id, session_id, role, content, timestamp, message_uid) VALUES (1, 'gone', 'user', 'no session', 1, 'u1')`,
		`INSERT INTO state_meta (key, value) VALUES ('fts_stale', '1')`,
	)
	healthy, checks, _, _ := verify(t.Context(), path, nil, map[string]int64{}, false)
	if healthy || checks["loss_detected"] != false {
		t.Errorf("the rescue reads as healthy %v and lossy %v, want unhealthy without an accepted loss", healthy, checks["loss_detected"])
	}
	if want := [][]any{{"messages", int64(1), "sessions", int64(0)}}; !reflect.DeepEqual(checks["foreign_key_check"], want) {
		t.Errorf("the foreign key check reads %#v, want %#v", checks["foreign_key_check"], want)
	}
	if want := []string{"fts_stale"}; !reflect.DeepEqual(checks["pending_keys"], want) {
		t.Errorf("the markers left read %#v, want %#v", checks["pending_keys"], want)
	}
	want := []string{"The foreign key check found 1 row naming a row that is not there.",
		"Markers of the damaged file and its search indexes stayed in the new database: fts_stale."}
	if errs := linesOf(t, checks, "errors"); !slices.Equal(errs, want) {
		t.Errorf("the errors are %v, want %v", errs, want)
	}
}

// Session starts or message times that are empty or before September 2001 in every row of a rebuild from the raw pages mean its cells went
// into the wrong columns, and each such column is an error. Stand-in sessions are left out of the sessions counted, a few wrong times are
// no error, and a database without rows has nothing to judge. Upstream: the four plausibility gate tests of
// tests/hermes_cli/test_session_recovery_lost_and_found.py (:786, :812, :828, :1140)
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
		{"stand-ins alone", []string{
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
			t.Errorf("%s: the check flags %v with %v, want %v", c.what, flagged, found, c.flagged)
		}
	}
}

// A rescue rebuilt from the raw pages is never complete: it reports a loss, warns that its rows were placed by guess and, when the rebuild
// cleared the header of its copy, says so. Rows that went in by position and times implausible in every row are errors that make it
// unhealthy. Upstream: test_lost_and_found_lane_recovers_schema_unreadable_source,
// test_lost_and_found_lane_recovers_page1_header_damaged_source, test_recovery_lane_refuses_to_verify_when_rows_matched_no_layout,
// test_lost_and_found_lane_refuses_to_verify_a_physically_shifted_source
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
		t.Fatalf("the rebuilt database fails its checks before the best effort verdict: %v", checks["errors"])
	}
	if !verifyBestEffort(ctx, good, map[string]any{"best_effort": true, "header_zeroed": true}, checks) || checks["healthy"] != true ||
		checks["complete"] != false || checks["loss_detected"] != true || len(linesOf(t, checks, "errors")) > 0 ||
		!slices.Equal(linesOf(t, checks, "warnings"), []string{rebuiltWarning, headerWarning}) {
		t.Errorf("a sound rebuild reads as healthy %v, complete %v and lossy %v with the errors %v and the warnings %v, want healthy, lossy "+
			"and incomplete with the two warnings", checks["healthy"], checks["complete"], checks["loss_detected"], checks["errors"], checks["warnings"])
	}
	_, checks, _, _ = verify(ctx, good, map[string]*copyReport{}, cleanup, true)
	guessed := map[string]any{"unrecognized_layout_rows": int64(3), "unrecognized_layout_widths": map[string][]int{"sessions": {12, 9},
		"messages": {7}}}
	want := "3 rows rebuilt from the raw pages matched no column order of the schema history and went in by position (messages rows with 7 " +
		"fields, sessions rows with 9/12 fields), so their fields may be shifted. Check those sessions before you use them."
	if verifyBestEffort(ctx, good, guessed, checks) || checks["healthy"] != false || !slices.Equal(linesOf(t, checks, "errors"), []string{want}) ||
		!slices.Equal(linesOf(t, checks, "warnings"), []string{rebuiltWarning}) {
		t.Errorf("a rebuild with rows placed by position reads as healthy %v with the errors %v and the warnings %v, want unhealthy with %q",
			checks["healthy"], checks["errors"], checks["warnings"], want)
	}
	shifted := rescuedDB(t,
		`INSERT INTO sessions (id, profile, source, started_at) VALUES ('s', 'work', 'cli', 0)`,
		`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('s', 'user', 'payload', 12, 'u1')`,
	)
	_, checks, _, _ = verify(ctx, shifted, map[string]*copyReport{}, finalized(t, shifted, true), true)
	if verifyBestEffort(ctx, shifted, map[string]any{}, checks) || checks["healthy"] != false {
		t.Fatalf("a rebuild with every time implausible reads as healthy with the errors %v", checks["errors"])
	}
	errs := linesOf(t, checks, "errors")
	if len(errs) != 2 || !strings.HasPrefix(errs[0], "sessions.started_at is implausible in all 1 row") ||
		!strings.HasPrefix(errs[1], "messages.timestamp is implausible in all 1 row") {
		t.Errorf("the errors are %v, want one for the session starts and one for the message times", errs)
	}
}
