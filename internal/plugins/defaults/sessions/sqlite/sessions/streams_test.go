package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// streamBase is the reference timestamp for scan test messages.
var streamBase = time.Unix(1_700_000_000, 0)

// streamAt returns streamBase offset by seconds.
func streamAt(seconds int) time.Time {
	return streamBase.Add(time.Duration(seconds) * time.Second)
}

// stamped returns a message stamped at seconds after streamBase.
func stamped(m *sessionsv1.Message, seconds int) *sessionsv1.Message {
	m.Time = timestamppb.New(streamAt(seconds))
	return m
}

// CallsNaming returns assistant replies since the threshold with tool calls matching the target name (ASCII case-insensitive), ignoring
// replies without calls, tool results, and replies before the threshold. Zero threshold scans all records (upstream
// test_terminal_tool_call_payloads_streams_terminal_calls_since_a_time).
func TestCallsNamingStreamsTheCallsSinceATime(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	s, other := ownedTestSession(t, st), ownedTestSession(t, st)
	web := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "web", Name: "web_search", Arguments: "{}"}}}
	upper := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "upper", Name: "Terminal", Arguments: "{}"}}}
	probeAppend(t, st, s, stamped(callMessage("old", "{}"), 0), stamped(callMessage("call-1", "{}"), 5), stamped(web, 5))
	probeAppend(t, st, other, stamped(callMessage("other", "{}"), 6), stamped(upper, 6))
	probeAppend(t, st, s, stamped(resultMessage("call-1", "terminal out"), 7), stamped(plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "plain terminal"), 8))
	scan := func(since time.Time) []string {
		t.Helper()
		var out []string
		err := st.CallsNaming(ctx, since, "terminal", func(session, calls string) error {
			var stored []storedCall
			if err := json.Unmarshal([]byte(calls), &stored); err != nil {
				return err
			}
			for _, call := range stored {
				out = append(out, session+"/"+call.ID)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(out)
		return out
	}
	want := []string{s + "/call-1", other + "/other", other + "/upper"}
	slices.Sort(want)
	if got := scan(streamAt(5)); !slices.Equal(got, want) {
		t.Fatalf("CallsNaming since threshold = %v, want %v", got, want)
	}
	want = append(want, s+"/old")
	slices.Sort(want)
	if got := scan(time.Time{}); !slices.Equal(got, want) {
		t.Fatalf("CallsNaming all = %v, want %v", got, want)
	}
}

// ResultsHolding returns tool result messages with call IDs since the threshold with text matching any term (ASCII case-insensitive),
// escaping SQL LIKE wildcards literally and returning nothing when terms are empty (upstream
// test_blocked_tool_result_payloads_stream_marked_tool_rows_since_a_time).
func TestResultsHoldingStreamsTheMarkedResultsSinceATime(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	s, other := ownedTestSession(t, st), ownedTestSession(t, st)
	result := func(call, tool, text string, seconds int) *sessionsv1.Message {
		return stamped(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: text, ToolCallId: call, ToolName: tool}, seconds)
	}
	probeAppend(t, st, s, result("old", "", "BLOCKED: User denied", 0), result("denied", "terminal", "BLOCKED: User denied", 5))
	probeAppend(t, st, other, result("pending", "", "approval_required", 6), result("wildcard", "", "approvalXrequired", 6))
	probeAppend(t, st, s, result("lower", "", "blocked, in lower case", 7), result("ran", "", "ok: done", 8), result("", "", "BLOCKED without a call id", 9),
		stamped(plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "BLOCKED in an assistant reply"), 10))
	scan := func(since time.Time, words ...string) []string {
		t.Helper()
		var out []string
		if err := st.ResultsHolding(ctx, since, words, func(session, call, tool, text string) error {
			out = append(out, session+"|"+call+"|"+tool+"|"+text)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		slices.Sort(out)
		return out
	}
	want := []string{s + "|denied|terminal|BLOCKED: User denied", other + "|pending||approval_required", other + "|wildcard||approvalXrequired",
		s + "|lower||blocked, in lower case"}
	slices.Sort(want)
	if got := scan(streamAt(5), "BLOCKED", "approval"); !slices.Equal(got, want) {
		t.Fatalf("ResultsHolding since threshold =\n%v\nwant\n%v", got, want)
	}
	if got := scan(time.Time{}, "approval_required"); !slices.Equal(got, []string{other + "|pending||approval_required"}) {
		t.Fatalf("literal underscore query returned %v", got)
	}
	if got := scan(time.Time{}); got != nil {
		t.Fatalf("empty terms query returned %v", got)
	}
}

// The first callback error stops scanning immediately and propagates unchanged, and unmatched call names return zero results.
func TestCallsNamingStopsAtTheFirstErrorOfEach(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	id := ownedTestSession(t, st)
	probeAppend(t, st, id, callMessage("a", "{}"), callMessage("b", "{}"), callMessage("c", "{}"))
	enough := errors.New("enough")
	calls := 0
	if err := st.CallsNaming(ctx, time.Time{}, "terminal", func(string, string) error {
		calls++
		return enough
	}); !errors.Is(err, enough) || calls != 1 {
		t.Fatalf("aborted scan returned %v after %d calls", err, calls)
	}
	if err := st.CallsNaming(ctx, time.Time{}, "nothing_like_it", func(string, string) error {
		t.Fatal("unmatched call name returned a match")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Under WAL, every read on OneRead's context observes the snapshot state at read start across writes, display queries, scan callbacks,
// and nested OneRead calls; both outer and nested views are pinned, and subsequent reads see the write. Nil callbacks return a valid pinned
// view (upstream test_reads_inside_a_snapshot_see_one_generation).
func TestOneReadHoldsOneStateAcrossAWrite(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	id := ownedTestSession(t, st)
	probeAppend(t, st, id, plainMessage(sessionsv1.Role_ROLE_USER, "q1"), callMessage("c1", "{}"))
	if mode := modeOf(st); mode != sqliteconfig.WAL {
		t.Fatalf("store journal mode = %q, want %q", mode, sqliteconfig.WAL)
	}
	var before, after, scanned, nested int
	var listed []*sessionsv1.Message
	var nestedHeld, nestedPinned bool
	held, pinned, err := st.OneRead(ctx, func(ctx context.Context) error {
		var err error
		if before, err = st.Shown(ctx, id); err != nil {
			return err
		}
		if err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "q2")); err != nil {
			return err
		}
		if after, err = st.Shown(ctx, id); err != nil {
			return err
		}
		if listed, err = st.Messages(ctx, id, sessions.Display); err != nil {
			return err
		}
		if err := st.CallsNaming(ctx, time.Time{}, "terminal", func(string, string) error {
			var err error
			scanned, err = st.Shown(ctx, id)
			return err
		}); err != nil {
			return err
		}
		nestedHeld, nestedPinned, err = st.OneRead(ctx, func(ctx context.Context) error {
			var err error
			nested, err = st.Shown(ctx, id)
			return err
		})
		return err
	})
	if err != nil || !held || !pinned {
		t.Fatalf("OneRead with concurrent write returned consistent=%v, pinned=%v, err=%v", held, pinned, err)
	}
	if before != 2 || after != 2 || len(listed) != 2 || scanned != 2 || nested != 2 || !nestedHeld || !nestedPinned {
		t.Fatalf("snapshot message counts = (%d, %d, %d, %d, %d), nested consistent=%v pinned=%v; want 2 each, true, true",
			before, after, len(listed), scanned, nested, nestedHeld, nestedPinned)
	}
	if n, err := st.Shown(ctx, id); err != nil || n != 3 {
		t.Fatalf("post-OneRead message count = %d, err=%v; want 3", n, err)
	}
	if held, pinned, err := st.OneRead(ctx, nil); err != nil || !held || !pinned {
		t.Fatalf("nil OneRead returned consistent=%v, pinned=%v, err=%v", held, pinned, err)
	}
}

// Under a rollback journal, OneRead is unpinned: reads run independently without blocking writes, and any write inside the callback (same
// connection or external) marks outer and nested views inconsistent (upstream
// test_a_delete_journal_store_is_not_pinned_and_any_write_makes_it_inconsistent).
func TestOneReadUnderARollbackJournalTellsAWriteLanded(t *testing.T) {
	t.Parallel()
	st := rollbackStore(t)
	ctx := t.Context()
	id := ownedTestSession(t, st)
	probeAppend(t, st, id, plainMessage(sessionsv1.Role_ROLE_USER, "q1"))
	held, pinned, err := st.OneRead(ctx, func(ctx context.Context) error {
		_, err := st.Shown(ctx, id)
		return err
	})
	if err != nil || !held || pinned {
		t.Fatalf("unpinned OneRead without write returned consistent=%v, pinned=%v, err=%v", held, pinned, err)
	}
	var inner, innerPinned bool
	var seen int
	held, pinned, err = st.OneRead(ctx, func(ctx context.Context) error {
		if err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "q2")); err != nil {
			return err
		}
		var err error
		if seen, err = st.Shown(ctx, id); err != nil {
			return err
		}
		inner, innerPinned, err = st.OneRead(ctx, func(context.Context) error { return nil })
		return err
	})
	if err != nil || held || inner || pinned || innerPinned {
		t.Fatalf("unpinned OneRead with write returned consistent=%v, nested=%v, pinned=%v, nestedPinned=%v, err=%v", held, inner, pinned, innerPinned, err)
	}
	if seen != 2 {
		t.Fatalf("read after in-callback write counted %d messages, want 2", seen)
	}
	address, err := sqlitex.URI(st.path, "_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite", address)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	held, pinned, err = st.OneRead(ctx, func(ctx context.Context) error {
		if _, err := st.Shown(ctx, id); err != nil {
			return err
		}
		_, err := other.ExecContext(ctx, `INSERT INTO state_meta (key, value) VALUES ('g7h-other-connection', '1')`)
		return err
	})
	if err != nil || held || pinned {
		t.Fatalf("unpinned OneRead with external write returned consistent=%v, pinned=%v, err=%v", held, pinned, err)
	}
}

// A OneRead view becomes inconsistent if the store reopens its database before the view completes.
func TestOneReadDoesNotHoldAcrossAnotherOpen(t *testing.T) {
	t.Parallel()
	st := rollbackStore(t)
	ctx := t.Context()
	st.mu.Lock()
	path, reader := st.path, st.reader
	st.mu.Unlock()
	counter, known := changeCounter(path)
	same := &readView{s: st, path: path, reader: reader, counter: counter, known: known}
	if !same.holds(ctx) {
		t.Fatal("active OneRead view reported inconsistent unexpectedly")
	}
	moved := &readView{s: st, path: path, reader: new(sql.DB), counter: counter, known: known}
	if moved.holds(ctx) {
		t.Fatal("stale OneRead view after reopen still reported consistent")
	}
}

// Each OneRead reader returns to the pool without an active read transaction so subsequent reads see newer commits.
func TestOneReadPutsItsReaderBackWithoutItsTransaction(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	id := ownedTestSession(t, st)
	probeAppend(t, st, id, plainMessage(sessionsv1.Role_ROLE_USER, "q1"))
	for range readPool + 1 {
		held, pinned, err := st.OneRead(ctx, func(ctx context.Context) error {
			_, err := st.Shown(ctx, id)
			return err
		})
		if err != nil || !held || !pinned {
			t.Fatalf("OneRead returned consistent=%v, pinned=%v, err=%v", held, pinned, err)
		}
	}
	probeAppend(t, st, id, plainMessage(sessionsv1.Role_ROLE_USER, "q2"))
	for range readPool + 1 {
		if n, err := st.Shown(ctx, id); err != nil || n != 2 {
			t.Fatalf("post-OneRead message count = %d, err=%v; want 2", n, err)
		}
	}
}

// Rows left open inside OneRead are closed cleanly when OneRead returns, failing subsequent Next calls with errViewEnded without touching
// the underlying reader.
func TestOneReadEndsWhatItLeftOpen(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	id := ownedTestSession(t, st)
	probeAppend(t, st, id, plainMessage(sessionsv1.Role_ROLE_USER, "q1"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "a1"))
	var leaked *sql.Rows
	held, _, err := st.OneRead(ctx, func(ctx context.Context) error {
		db, done, err := st.read(ctx)
		if err != nil {
			return err
		}
		defer done()
		leaked, err = db.QueryContext(ctx, `SELECT id FROM messages WHERE session_id = ?`, id)
		return err
	})
	if err != nil || !held || leaked == nil {
		t.Fatalf("OneRead with leaked rows returned consistent=%v, err=%v", held, err)
	}
	defer leaked.Close()
	if leaked.Next() {
		t.Fatal("leaked rows remained iterable after OneRead returned")
	}
	if !errors.Is(leaked.Err(), errViewEnded) {
		t.Fatalf("ended-view row error = %v", leaked.Err())
	}
	if n, err := st.Shown(ctx, id); err != nil || n != 2 {
		t.Fatalf("post-OneRead message count = %d, err=%v; want 2", n, err)
	}
}
