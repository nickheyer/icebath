package server

import (
	"context"
	"encoding/base64"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// storedStore is one session s1 of the profile default whose shown messages sit at their own ids as slots, with the handoffs the test
// stores on them and the counts a cursor checks, read in one state that always holds
type storedStore struct {
	sessions.Store
	rows     []*sessionsv1.Message
	handoffs map[int64][]*sessionsv1.Message
	state    sessions.CursorState
	// Every read sees a write land while it runs, so no read holds one state
	unsettled bool
	// The views it answers are pinned: each read ran in one read transaction
	pinned bool
	// How many times OneRead ran
	reads int
}

func (f *storedStore) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{"sqlite": f}
}

func (f *storedStore) Get(_ context.Context, id string) (*sessionsv1.Session, error) {
	if id != "s1" {
		return nil, sessions.ErrNotFound
	}
	return &sessionsv1.Session{Id: id, Profile: "default"}, nil
}

func (f *storedStore) Bindings() authority.Bindings { return storedBindings{} }

func (f *storedStore) Segments(_ context.Context, ids []string) (map[string]string, error) {
	return map[string]string{ids[0]: ids[0]}, nil
}

func (f *storedStore) ResumeLineage(_ context.Context, id string) ([]string, error) {
	return []string{id}, nil
}

func (f *storedStore) ResumeTarget(_ context.Context, id string) (string, error) { return id, nil }

func (f *storedStore) OneRead(ctx context.Context, read func(ctx context.Context) error) (bool, bool, error) {
	f.reads++
	return !f.unsettled, f.pinned, read(ctx)
}

func (f *storedStore) CursorState(context.Context, string, int64, []string) (sessions.CursorState, error) {
	return f.state, nil
}

// Generations returns every row as a shown message of the lineage, keyed by its id
func (f *storedStore) Generations(context.Context, string, []string) ([]sessions.Paged, error) {
	out := make([]sessions.Paged, len(f.rows))
	for i, m := range f.rows {
		out[i] = sessions.Paged{Message: proto.Clone(m).(*sessionsv1.Message), Key: sessions.PageKey{Position: m.GetId(), Durable: m.GetId()}}
	}
	return out, nil
}

// ResumeSize counts every row and refuses a count past a limit that is set
func (f *storedStore) ResumeSize(_ context.Context, _ string, limit int64, _ bool) (int64, error) {
	if count := int64(len(f.rows)); limit > 0 && count > limit {
		return 0, sessions.TooLong(count, limit)
	}
	return int64(len(f.rows)), nil
}

// SegmentPage pages the rows by slot the way the store does for messages no compaction moved
func (f *storedStore) SegmentPage(_ context.Context, _ string, latest bool, after *sessions.PageKey, count int, inclusive bool) (sessions.SegmentPage, error) {
	var picked []*sessionsv1.Message
	ordered := slices.Clone(f.rows)
	if latest {
		slices.Reverse(ordered)
	}
	for _, m := range ordered {
		if after != nil {
			place := after.Position
			if inclusive && latest {
				place++
			} else if inclusive {
				place--
			}
			if (latest && m.GetId() >= place) || (!latest && m.GetId() <= place) {
				continue
			}
		}
		if len(picked) < count {
			picked = append(picked, m)
		}
	}
	if latest {
		slices.Reverse(picked)
	}
	page := sessions.SegmentPage{Full: len(picked) == count}
	for _, m := range picked {
		page.Messages = append(page.Messages, sessions.Paged{Message: proto.Clone(m).(*sessionsv1.Message),
			Key: sessions.PageKey{Position: m.GetId(), Durable: m.GetId()}})
	}
	if len(page.Messages) > 0 {
		edge := page.Messages[len(page.Messages)-1].Key
		if latest {
			edge = page.Messages[0].Key
		}
		page.Edge, page.Start = &edge, page.Messages[0].Key.Position
	}
	return page, nil
}

func (f *storedStore) HandoffRows(_ context.Context, shown []int64, _ []string) (map[int64][]*sessionsv1.Message, error) {
	out := map[int64][]*sessionsv1.Message{}
	for _, id := range shown {
		if held := f.handoffs[id]; len(held) > 0 {
			out[id] = held
		}
	}
	return out, nil
}

// HandoffsBefore returns the handoffs the test stored on rows below the slot
func (f *storedStore) HandoffsBefore(_ context.Context, _ string, before int64, _ []sessions.Handoff) ([]*sessionsv1.Message, error) {
	var out []*sessionsv1.Message
	for id, held := range f.handoffs {
		if id < before {
			out = append(out, held...)
		}
	}
	return out, nil
}

// CallsBefore returns the calls of the agent rows below the row, nearest first
func (f *storedStore) CallsBefore(_ context.Context, _ []string, before int64, _ int) ([][]*sessionsv1.ToolCall, error) {
	var out [][]*sessionsv1.ToolCall
	for _, m := range slices.Backward(f.rows) {
		if m.GetId() < before && len(m.GetToolCalls()) > 0 {
			out = append(out, m.GetToolCalls())
		}
	}
	return out, nil
}

// storedBindings holds no creation receipt
type storedBindings struct{ authority.Bindings }

func (storedBindings) Marks(context.Context, string, string) (authority.Marks, error) {
	return authority.Marks{}, nil
}

// storedService returns the sessions service over the store on the profile default
func storedService(t *testing.T, store *storedStore) *service {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	host.Register(store)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return &service{config: cfg, sessions: host}
}

// said returns a message of the role with the id as its slot
func said(id int64, role sessionsv1.Role, text string) *sessionsv1.Message {
	return &sessionsv1.Message{Id: id, Role: role, Text: text, Uid: "u" + strings.Repeat("x", int(id))}
}

func storedIDs(messages []*sessionsv1.Message) []int64 {
	out := make([]int64, len(messages))
	for i, m := range messages {
		out[i] = m.GetId()
	}
	return out
}

// storedPoll reads one page of s1 in the direction and fails the test on an error
func storedPoll(t *testing.T, srv *service, cursor string, limit int32, latest bool) *sessionsv1.StoredResponse {
	t.Helper()
	response, err := srv.Stored(t.Context(), &sessionsv1.StoredRequest{Id: "s1", Cursor: cursor, Limit: limit, Latest: latest})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

// A read oldest first pages forward and always gives a cursor, so a reader that caught up polls from it and reads only what was appended
// since. Any change other than an append restarts the read from the first page, and so does a read without a cursor (upstream
// test_a_poller_gets_appends_as_new_rows_and_resets_on_every_other_change)
func TestStoredPollsAppendsAndStartsAgainOnAnyOtherChange(t *testing.T) {
	store := &storedStore{state: sessions.CursorState{Live: 5, Revision: 1}}
	for id := range int64(5) {
		store.rows = append(store.rows, said(id+1, sessionsv1.Role_ROLE_USER, "said"))
	}
	srv := storedService(t, store)
	var cursor string
	for _, want := range [][]int64{{1, 2}, {3, 4}, {5}, {}} {
		page := storedPoll(t, srv, cursor, 2, false)
		if got := storedIDs(page.GetMessages()); !slices.Equal(got, want) {
			t.Fatalf("the page holds %v, want %v", got, want)
		}
		if page.GetNextCursor() == "" || page.GetRevision() != 1 {
			t.Fatalf("a page read oldest first gave cursor %q and revision %d", page.GetNextCursor(), page.GetRevision())
		}
		if page.GetHasMore() != (len(want) == 2) {
			t.Errorf("the page of %v says more %v", want, page.GetHasMore())
		}
		if page.GetRestarted() != (cursor == "") {
			t.Errorf("the page of %v read from cursor %q says restarted %v", want, cursor, page.GetRestarted())
		}
		cursor = page.GetNextCursor()
	}
	store.rows = append(store.rows, said(6, sessionsv1.Role_ROLE_ASSISTANT, "appended"))
	page := storedPoll(t, srv, cursor, 2, false)
	if got := storedIDs(page.GetMessages()); !slices.Equal(got, []int64{6}) || page.GetRestarted() {
		t.Fatalf("the poll after an append holds %v and says restarted %v, want [6] read on", got, page.GetRestarted())
	}
	store.state.Inactive++
	page = storedPoll(t, srv, page.GetNextCursor(), 2, false)
	if got := storedIDs(page.GetMessages()); !slices.Equal(got, []int64{1, 2}) || !page.GetRestarted() {
		t.Fatalf("the poll after a compaction holds %v and says restarted %v, want the first page [1 2] restarted", got, page.GetRestarted())
	}
	// A cursor is bound to its direction
	if _, err := srv.Stored(t.Context(), &sessionsv1.StoredRequest{Id: "s1", Cursor: page.GetNextCursor(), Latest: true}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument {
		t.Errorf("a forward cursor read back gives %v, want an invalid_params refusal", err)
	}
	held, err := decodeStored(page.GetNextCursor(), "s1", storedOldest)
	if err != nil {
		t.Fatal(err)
	}
	r := &storedRead{store: store, target: "s1", lineage: []string{"s1"}, limit: 2}
	result, err := r.poll(t.Context(), &held)
	if err != nil || result.reset || !slices.Equal(storedIDs(result.messages), []int64{3, 4}) {
		t.Errorf("a poll from a cursor that holds read %v, reset %v, %v", storedIDs(result.messages), result.reset, err)
	}
	if result, err = r.poll(t.Context(), nil); err != nil || !result.reset {
		t.Errorf("a read without a cursor does not start again: reset %v, %v", result.reset, err)
	}
}

// Newest first a read pages back from the newest end, each page in display order, and the page past the oldest gives no cursor. Only the
// first page restarts the read, and a cursor of a segment that a rotation has replaced since restarts it again (upstream
// test_a_newest_first_walk_of_a_tip_restarts_when_a_compaction_rotates_it)
func TestStoredPagesBackFromTheNewestEnd(t *testing.T) {
	store := &storedStore{state: sessions.CursorState{Revision: 7}}
	for id := range int64(5) {
		store.rows = append(store.rows, said(id+1, sessionsv1.Role_ROLE_USER, "said"))
	}
	srv := storedService(t, store)
	var cursor string
	for _, want := range [][]int64{{4, 5}, {2, 3}, {1}} {
		page := storedPoll(t, srv, cursor, 2, true)
		if got := storedIDs(page.GetMessages()); !slices.Equal(got, want) || page.GetRevision() != 7 {
			t.Fatalf("the page holds %v with revision %d, want %v", got, page.GetRevision(), want)
		}
		if page.GetRestarted() != (cursor == "") || page.GetHasMore() != (want[0] > 1) {
			t.Errorf("the page of %v says restarted %v and more %v", want, page.GetRestarted(), page.GetHasMore())
		}
		cursor = page.GetNextCursor()
	}
	if cursor != "" {
		t.Errorf("the page past the oldest gave the cursor %q", cursor)
	}
	rotated := storedCursor{key: &storedKey{position: 4, durable: 4}, segment: "s0"}
	r := &storedRead{store: store, target: "s1", lineage: []string{"s1"}, latest: true, limit: 2}
	result, err := r.poll(t.Context(), &rotated)
	if err != nil || !result.reset || !slices.Equal(storedIDs(result.messages), []int64{4, 5}) {
		t.Errorf("a cursor of a replaced segment reads %v and restarted %v, %v, want the newest page restarted", storedIDs(result.messages),
			result.reset, err)
	}
	whole := storedCursor{key: &storedKey{position: 4, durable: 4}, whole: true}
	if result, err = r.poll(t.Context(), &whole); err != nil || !result.reset {
		t.Errorf("a cursor of the other scope does not restart the read: %v, %v", result.reset, err)
	}
}

// A lineage within the resume limit is read whole, each page next to the message its cursor names, and past the limit only the current
// segment is paged, so a cursor of the whole lineage restarts the read (upstream test_newest_first_paging_across_a_compaction_skips_and_repeats_nothing,
// test_a_newest_first_walk_restarts_when_the_lineage_crosses_the_resume_guard)
func TestStoredReadsALineageWholeWithinTheResumeLimit(t *testing.T) {
	store := &storedStore{}
	for id := range int64(5) {
		store.rows = append(store.rows, said(id+1, sessionsv1.Role_ROLE_USER, "said"))
	}
	r := &storedRead{store: store, target: "s1", lineage: []string{"s0", "s1"}, latest: true, limit: 2}
	var held *storedCursor
	for _, want := range [][]int64{{4, 5}, {2, 3}, {1}} {
		result, err := r.poll(t.Context(), held)
		if err != nil {
			t.Fatal(err)
		}
		if got := storedIDs(result.messages); !slices.Equal(got, want) || !result.next.whole || result.next.segment != "" {
			t.Fatalf("the lineage page holds %v with cursor %+v, want %v read whole", got, result.next, want)
		}
		held = &result.next
	}
	if held.key != nil {
		t.Errorf("the page past the oldest of the lineage gave the key %v", held.key)
	}
	whole, err := r.poll(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	r.guard = 3
	crossed, err := r.poll(t.Context(), &whole.next)
	if err != nil || !crossed.reset || crossed.next.whole || crossed.next.segment != "s1" || !slices.Equal(storedIDs(crossed.messages), []int64{4, 5}) {
		t.Errorf("a whole-lineage cursor past the resume limit reads %v, restarted %v, cursor %+v, %v", storedIDs(crossed.messages), crossed.reset,
			crossed.next, err)
	}
}

// When both tries of a forward read saw a write land, the reply is the first page restarted with a cursor whose counts no transcript has,
// so the next poll restarts too, while a read back keeps its last page (upstream
// test_a_fallback_read_that_never_settles_resets_from_the_first_page_until_one_does)
func TestStoredRestartsAReadThatNeverSettles(t *testing.T) {
	store := &storedStore{unsettled: true, state: sessions.CursorState{Live: 3}}
	for id := range int64(3) {
		store.rows = append(store.rows, said(id+1, sessionsv1.Role_ROLE_USER, "said"))
	}
	srv := storedService(t, store)
	store.reads = 0
	first := storedPoll(t, srv, "", 2, false)
	if store.reads != 2 {
		t.Fatalf("a read without a read transaction that never settled ran %d times, want 2", store.reads)
	}
	second := storedPoll(t, srv, first.GetNextCursor(), 2, false)
	held, err := decodeStored(second.GetNextCursor(), "s1", storedOldest)
	if err != nil {
		t.Fatal(err)
	}
	if got := storedIDs(second.GetMessages()); !slices.Equal(got, []int64{1, 2}) || !second.GetRestarted() || held.state.Live != math.MaxInt64 {
		t.Fatalf("an unsettled poll holds %v, restarted %v, counts %+v", got, second.GetRestarted(), held.state)
	}
	store.unsettled = false
	settled := storedPoll(t, srv, second.GetNextCursor(), 2, false)
	if got := storedIDs(settled.GetMessages()); !slices.Equal(got, []int64{1, 2}) || !settled.GetRestarted() {
		t.Errorf("the poll after an unsettled one holds %v, restarted %v, want the first page restarted", got, settled.GetRestarted())
	}
	store.unsettled = true
	back := storedPoll(t, srv, "", 2, true)
	if got := storedIDs(back.GetMessages()); !slices.Equal(got, []int64{2, 3}) || back.GetNextCursor() == "" {
		t.Errorf("an unsettled read back holds %v with cursor %q, want its last page [2 3]", got, back.GetNextCursor())
	}
}

// A page shows each image by its type alone and drops its bytes, which Expand reads, unless the request asks for the images inline, and
// either way the stored message keeps its bytes (upstream test_a_page_stays_under_its_byte_cap_and_shows_images_as_their_type,
// session.transcript inline_images)
func TestStoredKeepsImageBytesOnlyWhenAskedInline(t *testing.T) {
	pictured := said(1, sessionsv1.Role_ROLE_USER, "look")
	pictured.Media = []*sessionsv1.Media{{MimeType: "image/png", Data: []byte("png bytes")}}
	store := &storedStore{rows: []*sessionsv1.Message{pictured}}
	srv := storedService(t, store)
	for _, inline := range []bool{false, true} {
		page, err := srv.Stored(t.Context(), &sessionsv1.StoredRequest{Id: "s1", InlineImages: inline})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.GetMessages()) != 1 || len(page.GetMessages()[0].GetMedia()) != 1 {
			t.Fatalf("the page read with inline %v holds %v", inline, page.GetMessages())
		}
		media := page.GetMessages()[0].GetMedia()[0]
		if media.GetMimeType() != "image/png" || (string(media.GetData()) == "png bytes") != inline {
			t.Errorf("with inline %v the image reads as %q with %d bytes", inline, media.GetMimeType(), len(media.GetData()))
		}
	}
	if string(store.rows[0].GetMedia()[0].GetData()) != "png bytes" {
		t.Error("a page that dropped the bytes of an image dropped them from the stored message")
	}
}

// A store that holds one read transaction and saw it end early on every try fails the poll with a storage_unavailable refusal after four
// tries, never with a page, while one that ended early once answers the page of the next try (upstream _poll, AuthorityRefusal
// 'storage_unavailable' after _STABLE_READS)
func TestStoredRefusesAPinnedReadThatKeepsEnding(t *testing.T) {
	store := &storedStore{unsettled: true, pinned: true, state: sessions.CursorState{Live: 3}}
	for id := range int64(3) {
		store.rows = append(store.rows, said(id+1, sessionsv1.Role_ROLE_USER, "said"))
	}
	srv := storedService(t, store)
	_, err := srv.Stored(t.Context(), &sessionsv1.StoredRequest{Id: "s1", Limit: 2})
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonStorageUnavailable || store.reads != 4 {
		t.Fatalf("a pinned read that kept ending answered %v after %d reads, want a storage_unavailable refusal after 4", err, store.reads)
	}
	store.unsettled, store.reads = false, 0
	if got := storedIDs(storedPoll(t, srv, "", 2, false).GetMessages()); !slices.Equal(got, []int64{1, 2}) || store.reads != 1 {
		t.Fatalf("a settled pinned read holds %v after %d reads, want [1 2] after 1", got, store.reads)
	}
}

// A page keeps the tool results of the call at its far edge beyond its limit, in either order, and a page that starts with results whose
// call is on an earlier page carries that call on a hidden agent row first (upstream test_tool_results_keep_their_calls_label_when_a_page_is_cut)
func TestStoredKeepsToolResultsWithTheirCall(t *testing.T) {
	calls := []*sessionsv1.ToolCall{{Id: "c1", Name: "read", Uid: "k1"}, {Id: "c2", Name: "read", Uid: "k2"}}
	result := func(id int64, call string) *sessionsv1.Message {
		m := said(id, sessionsv1.Role_ROLE_TOOL, "result")
		m.ToolCallId, m.ToolCallUid = call, "k"+call[1:]
		return m
	}
	store := &storedStore{rows: []*sessionsv1.Message{said(1, sessionsv1.Role_ROLE_USER, "ask"),
		{Id: 2, Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: calls}, result(3, "c1"), result(4, "c2"), said(5, sessionsv1.Role_ROLE_ASSISTANT, "done")}}
	for _, tc := range []struct {
		latest bool
		want   []int64
	}{{false, []int64{1, 2, 3, 4}}, {true, []int64{2, 3, 4, 5}}} {
		r := &storedRead{store: store, target: "s1", lineage: []string{"s1"}, latest: tc.latest, limit: 2}
		page, err := r.page(t.Context(), nil, false)
		if err != nil {
			t.Fatal(err)
		}
		if got := storedIDs(page.messages); !slices.Equal(got, tc.want) {
			t.Errorf("newest first %v: the page holds %v, want %v", tc.latest, got, tc.want)
		}
	}
	r := &storedRead{store: store, target: "s1", lineage: []string{"s1"}, limit: 1}
	page, err := r.page(t.Context(), &storedKey{position: 2, durable: 2}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.messages) != 3 || page.messages[0].GetDisplay() != contextDisplay || page.messages[0].GetRole() != sessionsv1.Role_ROLE_ASSISTANT {
		t.Fatalf("a page of results without their call holds %v", page.messages)
	}
	if got := page.messages[0].GetToolCalls(); len(got) != 2 || got[0].GetId() != "c1" || got[1].GetId() != "c2" {
		t.Errorf("the hidden row carries the calls %v", got)
	}
	if got := storedIDs(page.messages[1:]); !slices.Equal(got, []int64{3, 4}) {
		t.Errorf("the page after the call holds %v, want [3 4]", got)
	}
}

// Each result is paired with its own occurrence of a provider id that one row repeats, by the uid it carries, and a result without a uid
// with the last call of that id (upstream test_a_result_is_labelled_by_its_occurrence_of_a_provider_id_repeated_in_one_row)
func TestStoredPairsAResultWithItsOwnOccurrenceOfACallID(t *testing.T) {
	calls := []*sessionsv1.ToolCall{{Id: "same", Name: "first", Uid: "a"}, {Id: "same|item", Name: "second", Uid: "b"}, {Id: "other", Uid: "c"}}
	for _, tc := range []struct {
		id, uid, want string
	}{{"same", "a", "first"}, {"same", "b", "second"}, {"item", "b", "second"}, {"same", "", "second"}, {"same", "z", ""}, {"none", "", ""}} {
		if got := pairedCall(calls, tc.id, tc.uid).GetName(); got != tc.want {
			t.Errorf("the result of %q with uid %q pairs with %q, want %q", tc.id, tc.uid, got, tc.want)
		}
	}
}

// A compaction handoff shows as a row of its own just before the message that holds it, and a limit counts it. A page that ends between
// the handoff and its message gives a cursor that sends the message next without the handoff again
// (upstream test_limit_counts_handoff_rows_and_a_split_carrier_sends_each_handoff_once)
func TestStoredSendsEachHandoffOnceBeforeItsMessage(t *testing.T) {
	carrier := said(3, sessionsv1.Role_ROLE_USER, "go on")
	carrier.Sent = contexts.Handoff + "\n" + contexts.TaskHeading + "\nThe work so far.\n\n" + contexts.HistoricalOnly + "\n\n" +
		contexts.RecoveryHeading + "\nThe 12 compacted messages remain fully preserved in session history.\n\n" + contexts.EndMarker
	carrier.Summary, carrier.Absorbed = true, []string{"a", "b"}
	store := &storedStore{rows: []*sessionsv1.Message{said(1, sessionsv1.Role_ROLE_USER, "ask"), said(2, sessionsv1.Role_ROLE_ASSISTANT, "reply"), carrier},
		handoffs: map[int64][]*sessionsv1.Message{3: {carrier}}}
	r := &storedRead{store: store, target: "s1", lineage: []string{"s1"}, limit: 3}
	first, err := r.poll(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.messages) != 3 || first.messages[2].GetDisplay() != handoffDisplay || first.messages[2].GetId() != 3 {
		t.Fatalf("the first page holds %v", first.messages)
	}
	if got := first.messages[2].GetText(); got != contexts.TaskHeading+"\nThe work so far." {
		t.Errorf("the handoff row reads %q", got)
	}
	if got := first.messages[2].GetCompactedMessages(); got != 12 {
		t.Errorf("the handoff row names %d compacted messages, want 12", got)
	}
	if first.next.key == nil || first.next.key.sent != 1 {
		t.Fatalf("the page that ends inside the group gives the key %v", first.next.key)
	}
	second, err := r.poll(t.Context(), &first.next)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.messages) != 1 || second.messages[0].GetDisplay() == handoffDisplay || second.messages[0].GetId() != 3 {
		t.Errorf("the next page holds %v, want the message alone", second.messages)
	}
	handoffs, _, err := r.handoffs(t.Context(), storedWindow{rows: []*sessionsv1.Message{carrier}, segments: []string{"s1"},
		earlier: func(context.Context, []*sessionsv1.Message) (map[sessions.Handoff]bool, error) {
			return occurrences(store.handoffs[3]), nil
		}}, nil)
	if err != nil || len(handoffs[0]) != 0 {
		t.Errorf("a handoff a row before the window holds shows again: %v, %v", handoffs, err)
	}
}

// The count a handoff names is the one of its recovery footer, never one a quoted user message spells out, and the reader's summary keeps
// neither those sections nor the ranking line (upstream test_a_quoted_user_message_naming_a_count_does_not_override_the_footers)
func TestCompactionSummaryReadsTheFootersCount(t *testing.T) {
	text := contexts.Handoff + "\n" + contexts.TaskHeading + "\nShipped it.\n" + contexts.HistoricalOnly + "\n\n\n\n## Goal\nShip.\n\n" +
		contexts.QuotedUsersHeading + "\nThe 99 compacted messages remain fully preserved, said the user.\n\n" + contexts.RecoveryHeading +
		"\nThe 1,204 compacted messages remain fully preserved in session history.\n\n" + contexts.EndMarker
	summary, count, ok := compactionSummary(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: text})
	if !ok || count != 1204 {
		t.Fatalf("the handoff names %d compacted messages (%v), want 1204", count, ok)
	}
	if want := contexts.TaskHeading + "\nShipped it.\n\n## Goal\nShip."; summary != want {
		t.Errorf("the reader's summary is %q, want %q", summary, want)
	}
	if _, _, ok := compactionSummary(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "plain"}); ok {
		t.Error("a plain message reads as a handoff")
	}
}

// A row too large for a page on its own keeps its identity and as much of its text as fits, marked truncated with its whole size
// (upstream test_a_row_too_large_for_a_page_is_bounded_whole)
func TestStoredBoundsARowTooLargeForAPage(t *testing.T) {
	huge := said(1, sessionsv1.Role_ROLE_TOOL, strings.Repeat("é", storedBytes))
	huge.ToolName, huge.ToolCallId = "read", "c1"
	store := &storedStore{rows: []*sessionsv1.Message{huge}}
	r := &storedRead{store: store, target: "s1", lineage: []string{"s1"}, limit: 10}
	page, err := r.page(t.Context(), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.messages) != 1 {
		t.Fatalf("the page holds %d rows", len(page.messages))
	}
	got := page.messages[0]
	if !got.GetTruncated() || got.GetId() != 1 || got.GetToolName() != "read" || got.GetToolCallId() != "c1" || got.GetContentChars() != storedBytes ||
		got.GetContentBytes() != 2*storedBytes || !strings.HasPrefix(huge.GetText(), got.GetText()) || got.GetText() == "" {
		t.Errorf("the bounded row is %v", got)
	}
	if size := proto.Size(&sessionsv1.StoredResponse{Messages: page.messages}); size > storedBytes {
		t.Errorf("the page carries %d bytes, more than %d", size, storedBytes)
	}
}

// A cursor is taken only for the session and order it was given out for, with every part in range (upstream
// test_a_cursor_past_sqlites_integer_range_is_invalid_params)
func TestStoredRefusesACursorItDidNotGiveOut(t *testing.T) {
	state := sessions.CursorState{Live: 1, Inactive: 2, Revision: 3}
	oldest := storedCursor{key: &storedKey{position: 4, durable: 4, sent: 1}, segment: "s1", through: 9, state: &state}
	held, err := decodeStored(oldest.encode("s1", storedOldest), "s1", storedOldest)
	if err != nil || *held.key != *oldest.key || held.segment != "s1" || held.through != 9 || *held.state != state || held.whole {
		t.Fatalf("an oldest-first cursor reads back as %+v, %v", held, err)
	}
	latest := storedCursor{key: &storedKey{position: 4, durable: 2}, whole: true}
	if held, err := decodeStored(latest.encode("s1", storedLatest), "s1", storedLatest); err != nil || *held.key != *latest.key || !held.whole {
		t.Fatalf("a newest-first cursor reads back as %+v, %v", held, err)
	}
	raw := func(text string) string { return base64.RawURLEncoding.EncodeToString([]byte(text)) }
	for _, tc := range []struct {
		name, token, order string
	}{
		{"another session", oldest.encode("s2", storedOldest), storedOldest},
		{"another order", oldest.encode("s1", storedOldest), storedLatest},
		{"too long", strings.Repeat("a", storedChars+1), storedOldest},
		{"not base64", "!!", storedOldest},
		{"another version", raw(`["t4","s1","oldest",[],"s1",0,[0,0,0],false]`), storedOldest},
		{"past the integer range", raw(`["s1","s1","oldest",[9223372036854775808,1],"s1",0,[0,0,0],false]`), storedOldest},
		{"a negative part", raw(`["s1","s1","oldest",[-1,1],"s1",0,[0,0,0],false]`), storedOldest},
		{"a fraction", raw(`["s1","s1","oldest",[1.5,1],"s1",0,[0,0,0],false]`), storedOldest},
		{"a sent count of 0", raw(`["s1","s1","oldest",[1,1,0],"s1",0,[0,0,0],false]`), storedOldest},
		{"no state", raw(`["s1","s1","oldest",[1,1],"s1",0,null,false]`), storedOldest},
		{"no segment", raw(`["s1","s1","oldest",[1,1],null,0,[0,0,0],false]`), storedOldest},
		{"a null scope", raw(`["s1","s1","oldest",[1,1],"s1",0,[0,0,0],null]`), storedOldest},
		{"an empty newest-first key", raw(`["s1","s1","latest",[],null,null,null,true]`), storedLatest},
		{"newest first with counts", raw(`["s1","s1","latest",[1,1],null,0,[0,0,0],true]`), storedLatest},
		{"a segment of a whole read", raw(`["s1","s1","latest",[1,1],"s1",null,null,true]`), storedLatest},
	} {
		_, err := decodeStored(tc.token, "s1", tc.order)
		if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "cursor" {
			t.Errorf("%s: the cursor gives %v, want an invalid_params refusal of the cursor", tc.name, err)
		}
	}
	if _, err := storedService(t, &storedStore{}).Stored(t.Context(), &sessionsv1.StoredRequest{Id: "s1", Limit: storedRows + 1}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument {
		t.Errorf("a limit past %d gives %v", storedRows, err)
	}
}

// previewTools declares tools with previews
type previewTools []tools.Def

func (p previewTools) Tools() []tools.Def { return p }

// Previews take the declarations of the tools the profile gets: Whole wins over the rest, Long and the envelope keys go together, a tool
// that runs commands is listed in Commands, and a tool of another profile is left out
func TestPreviewsFollowTheToolDeclarations(t *testing.T) {
	registry := &tools.Registry{}
	registry.Register(previewTools{
		{Name: "card", Preview: tools.Preview{Whole: true, Long: true, Bodies: []string{"diff"}}},
		{Name: "run", Preview: tools.Preview{Long: true, Bodies: []string{"stdout", "stderr"}, Scalars: []string{"exit_code"}}},
		{Name: "page", Preview: tools.Preview{Long: true}},
		{Name: "plain"},
		{Name: "shell", Runs: tools.RunsCommands},
		{Name: "script", Runs: tools.RunsCode},
		{Name: "their shell", Profile: "other", Runs: tools.RunsCommands},
		{Name: "theirs", Profile: "other", Preview: tools.Preview{Whole: true}},
	})
	got := Previews(registry, "default", 40)
	want := &sessions.Previews{Chars: 40, Whole: []string{"card"}, Long: []string{"run", "page"}, Commands: []string{"shell"},
		Envelopes: []sessions.Envelope{{Tools: []string{"run"}, Bodies: []string{"stdout", "stderr"}, Scalars: []string{"exit_code"}}}}
	if got.Chars != want.Chars || !slices.Equal(got.Whole, want.Whole) || !slices.Equal(got.Long, want.Long) ||
		!slices.Equal(got.Commands, want.Commands) || len(got.Envelopes) != 1 ||
		!slices.Equal(got.Envelopes[0].Tools, want.Envelopes[0].Tools) || !slices.Equal(got.Envelopes[0].Bodies, want.Envelopes[0].Bodies) ||
		!slices.Equal(got.Envelopes[0].Scalars, want.Envelopes[0].Scalars) {
		t.Errorf("the previews are %+v, want %+v", got, want)
	}
	if got := Previews(nil, "default", 40); got.Chars != 40 || got.Whole != nil {
		t.Errorf("previews without a registry are %+v", got)
	}
}

// A read of a session of another profile, or one the store does not have, is not found
func TestReadTargetKeepsToTheProfile(t *testing.T) {
	store := &storedStore{}
	if target, err := ReadTarget(t.Context(), store, "default", "s1"); err != nil || target != "s1" {
		t.Fatalf("the read target of s1 is %q, %v", target, err)
	}
	for _, tc := range []struct{ profile, id string }{{"other", "s1"}, {"default", "s9"}} {
		if _, err := ReadTarget(t.Context(), store, tc.profile, tc.id); !errors.Is(err, sessions.ErrNotFound) {
			t.Errorf("a read of %s in %s gives %v", tc.id, tc.profile, err)
		}
	}
}
