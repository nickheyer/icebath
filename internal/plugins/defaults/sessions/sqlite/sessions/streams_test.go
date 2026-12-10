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

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// streamBase is the time the rows of the scan tests are stored at, give or take a few seconds
var streamBase = time.Unix(1_700_000_000, 0)

// streamAt returns the time the seconds after streamBase
func streamAt(seconds int) time.Time {
	return streamBase.Add(time.Duration(seconds) * time.Second)
}

// stamped returns the message, stored at the seconds after streamBase
func stamped(m *sessionsv1.Message, seconds int) *sessionsv1.Message {
	m.Time = timestamppb.New(streamAt(seconds))
	return m
}

// Each assistant reply since the time whose calls name the word in any ASCII case comes with its session, so a caller pairs a call with a
// result of its own session. Replies before the time, replies without calls and tool results are left out, and a zero time reads every
// reply (upstream test_terminal_tool_call_payloads_streams_terminal_calls_since_a_time)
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
		t.Fatalf("the calls since the time are %v, want %v", got, want)
	}
	want = append(want, s+"/old")
	slices.Sort(want)
	if got := scan(time.Time{}); !slices.Equal(got, want) {
		t.Fatalf("every call is %v, want %v", got, want)
	}
}

// Each tool result with a call id since the time whose text holds one of the words in any ASCII case comes with its session, call id, tool
// and text, in no set order. A word matches as it is written, so a mark of a LIKE pattern in it matches only itself, and no words read
// nothing (upstream test_blocked_tool_result_payloads_stream_marked_tool_rows_since_a_time)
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
		t.Fatalf("the marked results since the time are\n%v\nwant\n%v", got, want)
	}
	if got := scan(time.Time{}, "approval_required"); !slices.Equal(got, []string{other + "|pending||approval_required"}) {
		t.Fatalf("a word with an underscore reads %v", got)
	}
	if got := scan(time.Time{}); got != nil {
		t.Fatalf("no words read %v", got)
	}
}

// The first error of each ends the read and comes back as each gave it, and a word no call holds reads nothing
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
		t.Fatalf("a scan whose function failed answered %v after %d calls", err, calls)
	}
	if err := st.CallsNaming(ctx, time.Time{}, "nothing_like_it", func(string, string) error {
		t.Fatal("a call that names no such word was read")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Under a write-ahead log every read made through the context of OneRead sees the state the read began with: a write made inside lands
// without waiting, the reads after it do not see it, the display read, a read made while a scan walks its rows and a nested OneRead all see
// that one state, and the view holds. The view is pinned, and so is the nested one and a view with no read. A read after OneRead sees the
// write (upstream test_reads_inside_a_snapshot_see_one_generation, the pinned of both snapshots in the contract's version of it)
func TestOneReadHoldsOneStateAcrossAWrite(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	id := ownedTestSession(t, st)
	probeAppend(t, st, id, plainMessage(sessionsv1.Role_ROLE_USER, "q1"), callMessage("c1", "{}"))
	if mode := modeOf(st); mode != sqliteconfig.WAL {
		t.Fatalf("the store opened its file in journal mode %q, want %q", mode, sqliteconfig.WAL)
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
		t.Fatalf("a read with a write inside answered held %v, pinned %v, %v", held, pinned, err)
	}
	if before != 2 || after != 2 || len(listed) != 2 || scanned != 2 || nested != 2 || !nestedHeld || !nestedPinned {
		t.Fatalf("the reads of one view counted %d, %d, %d, %d and %d messages, nested held %v and pinned %v, want 2 each, held and pinned",
			before, after, len(listed), scanned, nested, nestedHeld, nestedPinned)
	}
	if n, err := st.Shown(ctx, id); err != nil || n != 3 {
		t.Fatalf("a read after the view counted %d messages, %v, want 3", n, err)
	}
	if held, pinned, err := st.OneRead(ctx, nil); err != nil || !held || !pinned {
		t.Fatalf("a view with no read answered held %v, pinned %v, %v", held, pinned, err)
	}
}

// Under a rollback journal nothing is pinned: a view holds while no write lands, a write inside makes it and a nested OneRead not hold,
// and each read is its own, so the write never waits for the view. A write of another connection to the file makes the view not hold
// too. Neither the view nor a nested one is pinned (upstream test_a_delete_journal_store_is_not_pinned_and_any_write_makes_it_inconsistent)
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
		t.Fatalf("a view without a write answered held %v, pinned %v, %v", held, pinned, err)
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
		t.Fatalf("a view with a write inside answered held %v, nested %v, pinned %v, nested pinned %v, %v", held, inner, pinned, innerPinned, err)
	}
	if seen != 2 {
		t.Fatalf("a read after the write inside counted %d messages, want 2", seen)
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
		t.Fatalf("a view with a write of another connection inside answered held %v, pinned %v, %v", held, pinned, err)
	}
}

// A view stops holding once the store opened its file again, since its reads read the file of the readers it began with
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
		t.Fatal("a view of the open readers does not hold")
	}
	moved := &readView{s: st, path: path, reader: new(sql.DB), counter: counter, known: known}
	if moved.holds(ctx) {
		t.Fatal("a view of readers the store no longer has holds")
	}
}

// The reader of each view goes back to the pool without the read transaction, so a read on it later sees the writes made since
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
			t.Fatalf("a view answered held %v, pinned %v, %v", held, pinned, err)
		}
	}
	probeAppend(t, st, id, plainMessage(sessionsv1.Role_ROLE_USER, "q2"))
	for range readPool + 1 {
		if n, err := st.Shown(ctx, id); err != nil || n != 2 {
			t.Fatalf("a read after the views counted %d messages, %v, want 2", n, err)
		}
	}
}

// Rows a read inside OneRead left open are closed when OneRead returns: a step on them fails with errViewEnded and never touches the
// reader, which serves the next read as usual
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
		t.Fatalf("a view that left rows open answered held %v, %v", held, err)
	}
	defer leaked.Close()
	if leaked.Next() {
		t.Fatal("the rows of an ended view went on")
	}
	if !errors.Is(leaked.Err(), errViewEnded) {
		t.Fatalf("a step on the rows of an ended view answered %v", leaked.Err())
	}
	if n, err := st.Shown(ctx, id); err != nil || n != 2 {
		t.Fatalf("a read after the view counted %d messages, %v, want 2", n, err)
	}
}
