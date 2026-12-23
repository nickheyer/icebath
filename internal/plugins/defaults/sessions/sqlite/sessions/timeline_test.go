package sessions

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// timelineOf reads one timeline page for a session.
func timelineOf(t *testing.T, st *store, id string, limit int, after int64) sessions.Timeline {
	t.Helper()
	page, err := st.Timeline(t.Context(), id, limit, after)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

// jumpTo reads a prompt-jump page starting at message.
func jumpTo(t *testing.T, st *store, id string, message int64, limit int, previews *sessions.Previews) *sessions.PromptPage {
	t.Helper()
	page, err := st.Jump(t.Context(), id, message, limit, previews)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

// jumpTexts extracts message texts from page, or nil if page is nil.
func jumpTexts(page *sessions.PromptPage) []string {
	if page == nil {
		return nil
	}
	return pageTexts(page.Messages)
}

// timelinePreviews extracts Preview from each entry.
func timelinePreviews(entries []sessions.TimelineEntry) []string {
	out := []string{}
	for _, e := range entries {
		out = append(out, e.Preview)
	}
	return out
}

// timelineIDs extracts Message row IDs from each entry.
func timelineIDs(entries []sessions.TimelineEntry) []int64 {
	out := []int64{}
	for _, e := range entries {
		out = append(out, e.Message)
	}
	return out
}

// entryIs asserts that got matches want across all fields, comparing Time as instants.
func entryIs(t *testing.T, got, want sessions.TimelineEntry) {
	t.Helper()
	if got.Message != want.Message || got.Session != want.Session || got.Role != want.Role || got.Preview != want.Preview ||
		!got.Time.Equal(want.Time) || got.Display != want.Display || got.Summary != want.Summary || got.Slot != want.Slot {
		t.Errorf("entry = %+v, want %+v", got, want)
	}
}

// askAndReply creates a user prompt at at and an assistant reply one second later.
func askAndReply(text string, at int64) []*sessionsv1.Message {
	return []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: text, Time: timestamppb.New(time.Unix(at, 0))},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "reply " + text, Time: timestamppb.New(time.Unix(at+1, 0))},
	}
}

// rotated continues parent with a compression summary, the last carry model messages, and optional appended messages.
func rotated(t *testing.T, st *store, parent string, carry int, more ...*sessionsv1.Message) (string, *sessionsv1.Message) {
	t.Helper()
	ctx := t.Context()
	model, err := st.Messages(ctx, parent, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	summary := compressionSummary("the summary of " + parent)
	list := []*sessionsv1.Message{summary}
	for _, m := range model[max(0, len(model)-carry):] {
		copied := proto.Clone(m).(*sessionsv1.Message)
		copied.Id, copied.Time = 0, nil
		list = append(list, copied)
	}
	child, err := st.Continue(ctx, parent, revisionOf(t, st, parent), &sessionsv1.Session{}, list)
	if err != nil {
		t.Fatal(err)
	}
	if len(more) > 0 {
		if err := st.Append(ctx, child.GetId(), more...); err != nil {
			t.Fatal(err)
		}
	}
	return child.GetId(), summary
}

// hookedReads runs before ahead of each message body query during jump tests.
type hookedReads struct {
	querier
	before func()
}

func (h hookedReads) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.HasPrefix(query, "SELECT "+messageColumns) {
		h.before()
	}
	return h.querier.QueryContext(ctx, query, args...)
}

// Timeline paginates user prompts in display order, truncating previews at 120 runes with an ellipsis and excluding tool payloads.
func TestTimelinePagesThePromptsAPersonTyped(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	first := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: " First\n  prompt ", Time: timestamppb.New(time.Unix(200, 0))}
	call := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "answer",
		ToolCalls: []*sessionsv1.ToolCall{{Id: "tool-1", Name: "terminal", Arguments: strings.Repeat("x", 10000)}}}
	result := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: strings.Repeat("secret tool payload", 1000), ToolCallId: "tool-1",
		ToolName: "terminal"}
	second := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: strings.Repeat("é", 150), Time: timestamppb.New(time.Unix(100, 0))}
	if err := st.Append(ctx, id, first, call, result, second); err != nil {
		t.Fatal(err)
	}
	page := timelineOf(t, st, id, 1, 0)
	if len(page.Entries) != 1 {
		t.Fatalf("first page len = %d, want 1", len(page.Entries))
	}
	entryIs(t, page.Entries[0], sessions.TimelineEntry{Message: first.GetId(), Session: id, Role: sessionsv1.Role_ROLE_USER, Preview: "First prompt",
		Time: time.Unix(200, 0), Slot: first.GetId()})
	if page.Limit != 1 || page.After != 0 || page.Returned != 1 || page.Total != 2 || !page.More || page.Next != first.GetId() {
		t.Errorf("first page = (limit=%d after=%d returned=%d total=%d more=%v next=%d), want (1, 0, 1, 2, true, %d)", page.Limit,
			page.After, page.Returned, page.Total, page.More, page.Next, first.GetId())
	}
	rest := timelineOf(t, st, id, 1, page.Next)
	if len(rest.Entries) != 1 {
		t.Fatalf("second page len = %d, want 1", len(rest.Entries))
	}
	entryIs(t, rest.Entries[0], sessions.TimelineEntry{Message: second.GetId(), Session: id, Role: sessionsv1.Role_ROLE_USER,
		Preview: strings.Repeat("é", 119) + previewEllipsis, Time: time.Unix(100, 0), Slot: second.GetId()})
	if n := utf8.RuneCountInString(rest.Entries[0].Preview); n != sessions.PromptPreview {
		t.Errorf("truncated preview runes = %d, want %d", n, sessions.PromptPreview)
	}
	if last, _ := utf8.DecodeLastRuneInString(rest.Entries[0].Preview); last != 0x2026 {
		t.Errorf("truncated preview ends with %U, want U+2026", last)
	}
	if rest.After != page.Next || rest.Returned != 1 || rest.Total != 2 || rest.More || rest.Next != 0 {
		t.Errorf("second page = (after=%d returned=%d total=%d more=%v next=%d), want (%d, 1, 2, false, 0)", rest.After, rest.Returned,
			rest.Total, rest.More, rest.Next, page.Next)
	}
}

// Timeline and Jump include only user-typed prompts (normal, steer, carrier, and skill invocations) and exclude hidden/model-only/rewound
// rows, standalone handoffs, and synthetic notices.
func TestTimelineListsOnlyWhatAPersonTyped(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	user := func(text string) *sessionsv1.Message { return plainMessage(sessionsv1.Role_ROLE_USER, text) }
	steer := func(text string) *sessionsv1.Message {
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: text, Display: "steer"}
	}
	shown := user("old ask")
	carrier := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: contexts.Handoff + "\n\n" + contexts.TaskHeading + "\nwork\n\n" +
		contexts.EndMarker + "\n\nlive ask", Summary: true, Display: "hidden"}
	merged := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "merged ask", Sent: contexts.PriorHeader + "\nmerged ask\n\n" +
		contexts.Delimiter + "\n\n" + contexts.Handoff + " summary\n\n" + contexts.EndMarker, Summary: true}
	sent := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "continue on", Sent: contexts.SteerOpen + "\ncontinue on\n" + contexts.SteerClose,
		Display: "steer"}
	marked := steer(contexts.SteerOpen + "\n  look   there \n" + contexts.SteerClose)
	reworded := steer("[OUT-OF-BAND USER MESSAGE from the user]\nreworded text\n" + contexts.SteerClose)
	skill := user(sessions.SkillPrefix + `"deploy" skill, asking you to follow its instructions. The full skill content is loaded below.]` +
		"\n\nSkill steps.\n\nThe user has provided the following instruction alongside the skill invocation: ship the build")
	long, exact := user(strings.Repeat("a", 118)+" bbbb"), user(strings.Repeat("c", 120))
	rewound := user("rewound ask")
	left := []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: "hidden ask", Display: "hidden"},
		user(contexts.Continuation),
		user("[IMPORTANT: Background process 12 completed]"),
		user("[important: background process 13 completed]"),
		user("[ASYNC DELEGATION BATCH COMPLETE] completed"),
		user("A background subagent you dispatched earlier has finished."),
		user("A background fan-out of 3 subagent(s) you dispatched earlier has finished."),
		user("[Background process proc_1 heartbeat #2: still running after 5m]"),
		user("[ASYNC DELEGATION TASK FAILED: unit-1, task 1/2]"),
		user("[IMPORTANT: 2 background processes completed. Treat these results as one batch.]"),
		user("[IMPORTANT: Watch-pattern overflow: >20 notifications in 10s across all processes.]"),
		{Role: sessionsv1.Role_ROLE_USER, Text: contexts.Handoff + " the summary alone", Summary: true},
		steer(contexts.SteerOpen + "\n \n" + contexts.SteerClose),
		steer(contexts.SteerOpen + "\nnever closed"),
		{Role: sessionsv1.Role_ROLE_USER, Text: "model copy", ModelOnly: true},
		{Role: sessionsv1.Role_ROLE_USER, Text: "refused ask", Display: "content_refused"},
	}
	answer := plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "old answer")
	list := append([]*sessionsv1.Message{shown, answer}, left...)
	list = append(list, carrier, merged, sent, marked, reworded, skill, long, exact, rewound)
	if err := st.Append(ctx, id, list...); err != nil {
		t.Fatal(err)
	}
	withdrawRow(t, st, rewound.GetId())
	page := timelineOf(t, st, id, sessions.TimelineLimit, 0)
	want := []string{"old ask", "live ask", "merged ask", "continue on", "look there", "reworded text", "/deploy ship the build",
		strings.Repeat("a", 118) + previewEllipsis, strings.Repeat("c", 120)}
	if got := timelinePreviews(page.Entries); !slices.Equal(got, want) {
		t.Fatalf("timeline previews = %q, want %q", got, want)
	}
	if want := []int64{shown.GetId(), carrier.GetId(), merged.GetId(), sent.GetId(), marked.GetId(), reworded.GetId(), skill.GetId(), long.GetId(),
		exact.GetId()}; !slices.Equal(timelineIDs(page.Entries), want) {
		t.Errorf("timeline row ids = %v, want %v", timelineIDs(page.Entries), want)
	}
	if e := page.Entries[1]; e.Display != "hidden" || !e.Summary {
		t.Errorf("carrier entry display=%q summary=%v, want hidden and true", e.Display, e.Summary)
	}
	if e := page.Entries[3]; e.Display != "steer" || e.Summary {
		t.Errorf("steer entry display=%q summary=%v, want steer and false", e.Display, e.Summary)
	}
	if page.Total != len(want) || page.More || page.Next != 0 {
		t.Errorf("timeline = (total=%d more=%v next=%d), want (%d, false, 0)", page.Total, page.More, page.Next, len(want))
	}
	for _, m := range append([]*sessionsv1.Message{answer, rewound}, left...) {
		if jump := jumpTo(t, st, id, m.GetId(), 10, nil); jump != nil {
			t.Errorf("jump to non-prompt %q returned page at %d", m.GetText(), jump.Message)
		}
	}
	jump := jumpTo(t, st, id, carrier.GetId(), 2, nil)
	if jump == nil || len(jump.Messages) != 2 || jump.Messages[0].GetId() != carrier.GetId() || jump.Messages[1].GetId() != merged.GetId() {
		t.Fatalf("jump to carrier = %+v, want carrier and merged ask", jump)
	}
}

// After compaction, Timeline and Jump share display order: retained copies preserve their original slots and cursors survive compaction.
func TestTimelineAndJumpReadTheDisplayOrderOfACompaction(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	old, retained := askAndReply("old ask", 10), askAndReply("retained ask", 12)
	if err := st.Append(ctx, id, append(slices.Clone(old), retained...)...); err != nil {
		t.Fatal(err)
	}
	before := timelineOf(t, st, id, 1, 0)
	if got := timelinePreviews(before.Entries); !slices.Equal(got, []string{"old ask"}) || !before.More || before.Next != old[0].GetId() {
		t.Fatalf("pre-compaction timeline = %q (more=%v, next=%d), want [old ask] (more=true, next=%d)", got,
			before.More, before.Next, old[0].GetId())
	}
	summary := compressionSummary("the summary")
	copies := []*sessionsv1.Message{summary}
	for _, m := range retained {
		copied := proto.Clone(m).(*sessionsv1.Message)
		copied.Id = 0
		copies = append(copies, copied)
	}
	if err := st.Compact(ctx, id, retained[1].GetId(), revisionOf(t, st, id), copies, nil, nil); err != nil {
		t.Fatal(err)
	}
	live := askAndReply("live ask", 20)
	if err := st.Append(ctx, id, live...); err != nil {
		t.Fatal(err)
	}
	whole := timelineOf(t, st, id, sessions.TimelineLimit, 0)
	if got := timelinePreviews(whole.Entries); !slices.Equal(got, []string{"old ask", "retained ask", "live ask"}) {
		t.Fatalf("post-compaction timeline = %q", got)
	}
	if e := whole.Entries[0]; e.Message != old[0].GetId() || e.Slot != old[0].GetId() {
		t.Errorf("compacted prompt = (msg=%d slot=%d), want (%d, %d)", e.Message, e.Slot, old[0].GetId(), old[0].GetId())
	}
	if e := whole.Entries[1]; e.Message != copies[1].GetId() || e.Slot != retained[0].GetId() {
		t.Errorf("retained prompt = (msg=%d slot=%d), want copy %d at original slot %d", e.Message, e.Slot, copies[1].GetId(),
			retained[0].GetId())
	}
	rest := timelineOf(t, st, id, 2, before.Next)
	if got := timelinePreviews(rest.Entries); !slices.Equal(got, []string{"retained ask", "live ask"}) || rest.Total != 3 || rest.More {
		t.Errorf("page after old cursor = %q (total=%d more=%v), want [retained ask, live ask] (3, false)", got, rest.Total,
			rest.More)
	}
	past := timelineOf(t, st, id, 2, 99999)
	if len(past.Entries) != 0 || past.Total != 3 || past.More || past.Next != 0 || past.After != 99999 {
		t.Errorf("page past end = %+v, want empty with total=3", past)
	}
	display := rowIDList(readPage(t, st, id, sessions.Read{View: sessions.Display}).Messages)
	for _, e := range whole.Entries {
		at := slices.Index(display, e.Message)
		jump := jumpTo(t, st, id, e.Message, 2, nil)
		if at < 0 || jump == nil {
			t.Fatalf("prompt %q at display index %d: jump = %+v", e.Preview, at, jump)
		}
		end := min(len(display), at+2)
		if got := rowIDList(jump.Messages); !slices.Equal(got, display[at:end]) || jump.Offset != at || jump.Total != len(display) ||
			jump.Returned != end-at || jump.Older != (at > 0) || jump.Newer != (end < len(display)) || jump.Message != e.Message || jump.Limit != 2 {
			t.Errorf("jump to %q = %v (offset=%d total=%d returned=%d older=%v newer=%v), want %v (offset=%d total=%d)", e.Preview, got,
				jump.Offset, jump.Total, jump.Returned, jump.Older, jump.Newer, display[at:end], at, len(display))
		}
	}
	jump := jumpTo(t, st, id, copies[1].GetId(), 2, nil)
	if jump == nil || jump.Next == nil {
		t.Fatal("jump with preceding messages returned nil Next cursor")
	}
	earlier := readPage(t, st, id, sessions.Read{View: sessions.Display, Latest: true, Limit: limitOf(100), Before: jump.Next})
	if at := slices.Index(display, copies[1].GetId()); !slices.Equal(rowIDList(earlier.Messages), display[:at]) {
		t.Errorf("page before jump = %v, want %v", rowIDList(earlier.Messages), display[:at])
	}
	if got := jumpTexts(jumpTo(t, st, id, copies[1].GetId(), 2, nil)); !slices.Equal(got, []string{"retained ask", "reply retained ask"}) {
		t.Errorf("jump to retained prompt = %q", got)
	}
	for _, row := range []int64{retained[0].GetId(), summary.GetId(), old[1].GetId(), live[1].GetId()} {
		if jump := jumpTo(t, st, id, row, 2, nil); jump != nil {
			t.Errorf("jump to non-prompt row %d returned non-nil page", row)
		}
	}
}

// Jump bounds results to JumpLimit, requires a visible prompt in the same lineage, and rejects out-of-range limits, cursors, or previews.
func TestJumpIsBoundedToItsConversation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	root := ownedTestSession(t, st)
	first := askAndReply("root ask", 10)
	if err := st.Append(ctx, root, first...); err != nil {
		t.Fatal(err)
	}
	steps := []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "tip ask")}
	for i := range 130 {
		steps = append(steps, plainMessage(sessionsv1.Role_ROLE_ASSISTANT, fmt.Sprintf("step %d", i)))
	}
	steps = append(steps, askAndReply("last ask", 400)...)
	tip, _ := rotated(t, st, root, 0, steps...)
	page := timelineOf(t, st, tip, 1, 0)
	if len(page.Entries) != 1 || page.Entries[0].Message != first[0].GetId() || page.Entries[0].Session != root || page.Total != 3 || !page.More {
		t.Fatalf("first lineage page = %+v, want root prompt with total=3", page)
	}
	display := rowIDList(readPage(t, st, tip, sessions.Read{View: sessions.Display, Lineage: true}).Messages)
	jump := jumpTo(t, st, tip, first[0].GetId(), sessions.JumpLimit, nil)
	if jump == nil || len(jump.Messages) != sessions.JumpLimit || jump.Returned != sessions.JumpLimit || jump.Offset != 0 || jump.Older || !jump.Newer ||
		jump.Total != len(display) || !slices.Equal(rowIDList(jump.Messages), display[:sessions.JumpLimit]) || jump.Next != nil {
		t.Fatalf("root jump = %+v, want first %d of %d displayed messages", jump, sessions.JumpLimit, len(display))
	}
	foreign := ownedTestSession(t, st)
	other := plainMessage(sessionsv1.Role_ROLE_USER, "foreign ask")
	if err := st.Append(ctx, foreign, other); err != nil {
		t.Fatal(err)
	}
	for _, row := range []int64{other.GetId(), steps[1].GetId(), first[1].GetId(), 999999, 0, -1} {
		if jump := jumpTo(t, st, tip, row, 10, nil); jump != nil {
			t.Errorf("jump to invalid row %d returned non-nil page", row)
		}
	}
	if jump := jumpTo(t, st, "absent", first[0].GetId(), 10, nil); jump != nil {
		t.Errorf("jump in unknown session returned non-nil page")
	}
	if absent := timelineOf(t, st, "absent", 10, 0); len(absent.Entries) != 0 || absent.Total != 0 || absent.More {
		t.Errorf("unknown session timeline = %+v", absent)
	}
	if alone := timelineOf(t, st, root, 10, 0); !slices.Equal(timelinePreviews(alone.Entries), []string{"root ask"}) {
		t.Errorf("root timeline = %q", timelinePreviews(alone.Entries))
	}
	for _, limit := range []int{0, -1, sessions.JumpLimit + 1} {
		_, err := st.Jump(ctx, tip, first[0].GetId(), limit, nil)
		refusedAt(t, err, "limit")
	}
	_, err := st.Jump(ctx, tip, first[0].GetId(), 10, &sessions.Previews{})
	refusedAt(t, err, "tool_preview_chars")
	for _, limit := range []int{0, -1, sessions.TimelineLimit + 1} {
		_, err := st.Timeline(ctx, tip, limit, 0)
		refusedAt(t, err, "limit")
	}
	_, err = st.Timeline(ctx, tip, 1, -1)
	refusedAt(t, err, "after")
}

// Lineage timelines include prompts across all segments once in display order, and Jump can start from ancestor segments.
func TestLineageTimelineListsEverySegment(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	root := ownedTestSession(t, st)
	var turns [][]*sessionsv1.Message
	for n := 1; n <= 4; n++ {
		turns = append(turns, askAndReply(fmt.Sprintf("Prompt %d", n), int64(10*n)))
	}
	if err := st.Append(ctx, root, append(slices.Clone(turns[0]), turns[1]...)...); err != nil {
		t.Fatal(err)
	}
	mid, _ := rotated(t, st, root, 2, turns[2]...)
	tip, _ := rotated(t, st, mid, 2, turns[3]...)
	shown := readPage(t, st, tip, sessions.Read{View: sessions.Display, Lineage: true}).Messages
	display := rowIDList(shown)
	var prompts []int64
	for _, m := range shown {
		if strings.HasPrefix(m.GetText(), "Prompt") {
			prompts = append(prompts, m.GetId())
		}
	}
	whole := timelineOf(t, st, tip, sessions.TimelineLimit, 0)
	if got := timelinePreviews(whole.Entries); !slices.Equal(got, []string{"Prompt 1", "Prompt 2", "Prompt 3", "Prompt 4"}) {
		t.Fatalf("lineage timeline = %q", got)
	}
	if got := timelineIDs(whole.Entries); !slices.Equal(got, prompts) {
		t.Errorf("lineage ids = %v, want %v", got, prompts)
	}
	// Prompt 2 uses the retained child copy while preserving the root's slot.
	if e := whole.Entries[1]; e.Session != mid || e.Slot != turns[1][0].GetId() {
		t.Errorf("Prompt 2 = (session=%s slot=%d), want (%s, %d)", e.Session, e.Slot, mid, turns[1][0].GetId())
	}
	first := timelineOf(t, st, tip, 2, 0)
	rest := timelineOf(t, st, tip, 2, first.Next)
	if got := timelineIDs(append(slices.Clone(first.Entries), rest.Entries...)); !slices.Equal(got, prompts) || rest.Total != 4 || rest.More ||
		!first.More || first.Next != whole.Entries[1].Slot {
		t.Errorf("paged lineage = %v (total=%d more=%v next=%d), want %v (total=4)", got, rest.Total, rest.More, first.Next, prompts)
	}
	for _, row := range prompts {
		at := slices.Index(display, row)
		end := min(len(display), at+3)
		jump := jumpTo(t, st, tip, row, 3, nil)
		if jump == nil || !slices.Equal(rowIDList(jump.Messages), display[at:end]) || jump.Offset != at || jump.Total != len(display) ||
			jump.Older != (at > 0) || jump.Newer != (end < len(display)) {
			t.Errorf("jump to %d = %+v, want %v at %d of %d", row, jump, display[at:end], at, len(display))
		}
	}
	jump := jumpTo(t, st, tip, prompts[2], 2, nil)
	if jump == nil || jump.Next == nil {
		t.Fatal("jump with preceding messages returned nil Next cursor")
	}
	earlier := readPage(t, st, tip, sessions.Read{View: sessions.Display, Lineage: true, Latest: true, Limit: limitOf(100), Before: jump.Next})
	if at := slices.Index(display, prompts[2]); !slices.Equal(rowIDList(earlier.Messages), display[:at]) {
		t.Errorf("page before jump = %v, want %v", rowIDList(earlier.Messages), display[:at])
	}
	if got := jumpTexts(jumpTo(t, st, tip, prompts[0], 3, nil)); !slices.Equal(got, []string{"Prompt 1", "reply Prompt 1", "Prompt 2"}) {
		t.Errorf("jump into root = %q", got)
	}
}

// Lineage timelines restart from the beginning when a cursor prompt disappears, while single-session timelines advance past missing slots.
func TestTimelineCursorOfAPromptThatIsGone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	root := ownedTestSession(t, st)
	if err := st.Append(ctx, root, askAndReply("A", 10)...); err != nil {
		t.Fatal(err)
	}
	b, c, d := askAndReply("B", 20), askAndReply("C", 30), askAndReply("D", 40)
	tip, _ := rotated(t, st, root, 2, append(append(slices.Clone(b), c...), d...)...)
	before := timelineOf(t, st, tip, 2, 0)
	if got := timelinePreviews(before.Entries); !slices.Equal(got, []string{"A", "B"}) {
		t.Fatalf("first page = %q", got)
	}
	withdrawRow(t, st, b[0].GetId())
	whole := timelineOf(t, st, tip, sessions.TimelineLimit, 0)
	if got := timelinePreviews(whole.Entries); !slices.Equal(got, []string{"A", "C", "D"}) {
		t.Fatalf("after withdrawal, timeline = %q", got)
	}
	stale := timelineOf(t, st, tip, 2, before.Next)
	if !slices.Equal(timelineIDs(stale.Entries), timelineIDs(whole.Entries[:2])) || !stale.More || stale.Total != 3 {
		t.Errorf("stale cursor page = %q (more=%v total=%d), want first page again", timelinePreviews(stale.Entries), stale.More,
			stale.Total)
	}
	var walked []int64
	for after, pages := int64(0), 0; ; pages++ {
		if pages > len(whole.Entries) {
			t.Fatal("timeline pagination did not terminate")
		}
		page := timelineOf(t, st, tip, 1, after)
		walked = append(walked, timelineIDs(page.Entries)...)
		if page.Total != 3 || page.More != (page.Next != 0) {
			t.Fatalf("single-item page = %+v", page)
		}
		if !page.More {
			break
		}
		after = page.Next
	}
	if !slices.Equal(walked, timelineIDs(whole.Entries)) {
		t.Errorf("single-item walk = %v, want %v", walked, timelineIDs(whole.Entries))
	}

	single := ownedTestSession(t, st)
	e, f, g := askAndReply("E", 10), askAndReply("F", 20), askAndReply("G", 30)
	if err := st.Append(ctx, single, append(append(slices.Clone(e), f...), g...)...); err != nil {
		t.Fatal(err)
	}
	opening := timelineOf(t, st, single, 2, 0)
	withdrawRow(t, st, f[0].GetId())
	next := timelineOf(t, st, single, 2, opening.Next)
	if got := timelinePreviews(next.Entries); !slices.Equal(got, []string{"G"}) || next.More || next.Total != 2 {
		t.Errorf("single-session page after withdrawn prompt = %q (total=%d more=%v), want [G] (total=2)", got, next.Total, next.More)
	}
}

// Single-session timeline cursors remain valid across continuation rotation, and summaries are excluded from Jump.
func TestTimelineCursorSurvivesARotation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	root := ownedTestSession(t, st)
	a, b, c := askAndReply("A", 10), askAndReply("B", 20), askAndReply("C", 30)
	if err := st.Append(ctx, root, append(append(slices.Clone(a), b...), c...)...); err != nil {
		t.Fatal(err)
	}
	first := timelineOf(t, st, root, 2, 0)
	if got := timelinePreviews(first.Entries); !slices.Equal(got, []string{"A", "B"}) || first.Next != b[0].GetId() {
		t.Fatalf("first page = %q, next=%d", got, first.Next)
	}
	tip, summary := rotated(t, st, root, 4, askAndReply("D", 40)...)
	rest := timelineOf(t, st, tip, 2, first.Next)
	if got := timelinePreviews(rest.Entries); !slices.Equal(got, []string{"C", "D"}) || rest.More || rest.Total != 4 {
		t.Errorf("page after cursor = %q (total=%d more=%v), want [C, D] (4, false)", got, rest.Total, rest.More)
	}
	whole := timelineOf(t, st, tip, sessions.TimelineLimit, 0)
	if len(whole.Entries) != 4 || whole.Entries[1].Session != tip || whole.Entries[1].Slot != b[0].GetId() || whole.Entries[1].Message == b[0].GetId() {
		t.Errorf("B entry = %+v, want retained copy in %s at slot %d", whole.Entries, tip, b[0].GetId())
	}
	if jump := jumpTo(t, st, tip, summary.GetId(), 10, nil); jump != nil {
		t.Errorf("jump to summary returned non-nil page")
	}
}

// Jump retries up to stableReads times when concurrent rewrites remove rows mid-read, truncating before the first missing row without holes.
func TestJumpNeverReturnsAPageWithAHole(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	root := ownedTestSession(t, st)
	ask, answer := plainMessage(sessionsv1.Role_ROLE_USER, "A"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "a0")
	if err := st.Append(ctx, root, ask, answer); err != nil {
		t.Fatal(err)
	}
	tip, _ := rotated(t, st, root, 0, plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "r1"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "r2"))
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	tries := 0
	rewrite := hookedReads{querier: db, before: func() {
		tries++
		if err := st.Replace(ctx, tip, sessions.ReplaceLive, false,
			[]*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_ASSISTANT, fmt.Sprintf("c%d", tries))}); err != nil {
			t.Fatal(err)
		}
	}}
	page, err := jumpIn(ctx, rewrite, tip, ask.GetId(), 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if tries != stableReads {
		t.Errorf("body read attempts = %d, want %d", tries, stableReads)
	}
	if page == nil || !slices.Equal(rowIDList(page.Messages), []int64{ask.GetId(), answer.GetId()}) || page.Offset != 0 || page.Returned != 2 ||
		page.Total != 3 || page.Older || !page.Newer || page.Message != ask.GetId() || page.Limit != 10 {
		t.Fatalf("jump = %+v, want prompt and answer (2 of 3)", page)
	}
	if display := rowIDList(readPage(t, st, tip, sessions.Read{View: sessions.Display, Lineage: true}).Messages); len(display) < 2 ||
		!slices.Equal(display[:2], rowIDList(page.Messages)) {
		t.Errorf("page %v does not match display prefix %v", rowIDList(page.Messages), display)
	}

	single := ownedTestSession(t, st)
	gone := plainMessage(sessionsv1.Role_ROLE_USER, "gone ask")
	if err := st.Append(ctx, single, gone, plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "gone answer")); err != nil {
		t.Fatal(err)
	}
	dropped := 0
	drop := hookedReads{querier: db, before: func() {
		dropped++
		if err := st.Replace(ctx, single, sessions.ReplaceAll, false, []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "fresh")}); err != nil {
			t.Fatal(err)
		}
	}}
	page, err = jumpIn(ctx, drop, single, gone.GetId(), 10, nil)
	if err != nil || page != nil || dropped != 1 {
		t.Errorf("jump to deleted prompt = %+v, %v after %d reads, want nil after 1", page, err, dropped)
	}

	// Rewriting the continuation to drop the target prompt returns nil rather than an empty page.
	base := ownedTestSession(t, st)
	if err := st.Append(ctx, base, askAndReply("E", 10)...); err != nil {
		t.Fatal(err)
	}
	later := askAndReply("F", 20)
	top, _ := rotated(t, st, base, 0, later...)
	if got := timelinePreviews(timelineOf(t, st, top, 10, 0).Entries); !slices.Equal(got, []string{"E", "F"}) {
		t.Fatalf("lineage timeline = %q, want [E, F]", got)
	}
	vanished := 0
	vanish := hookedReads{querier: db, before: func() {
		vanished++
		if err := st.Replace(ctx, top, sessions.ReplaceLive, false, askAndReply("G", 30)); err != nil {
			t.Fatal(err)
		}
	}}
	page, err = jumpIn(ctx, vanish, top, later[0].GetId(), 10, nil)
	if err != nil || page != nil || vanished != 1 {
		t.Errorf("jump to rewritten continuation prompt = %+v, %v after %d reads, want nil after 1", page, err, vanished)
	}
}

// Rewriting a continuation preserves lineage timeline order intact and restarts from the beginning when a cursor target disappears.
func TestTimelineAfterARewriteOfTheLineage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	root := ownedTestSession(t, st)
	if err := st.Append(ctx, root, askAndReply("A", 10)...); err != nil {
		t.Fatal(err)
	}
	b, c, d := askAndReply("B", 20), askAndReply("C", 30), askAndReply("D", 40)
	tip, _ := rotated(t, st, root, 2, append(append(slices.Clone(b), c...), d...)...)
	before := timelineOf(t, st, tip, 2, 0)
	if got := timelinePreviews(before.Entries); !slices.Equal(got, []string{"A", "B"}) || !before.More {
		t.Fatalf("pre-rewrite page = %q (more=%v)", got, before.More)
	}
	model, err := st.Messages(ctx, tip, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	// Retaining all continuation messages except the summary, replacing prompt B with an edited prompt.
	var rewritten []*sessionsv1.Message
	for _, m := range model {
		switch {
		case m.GetSummary():
			continue
		case m.GetUid() == b[0].GetUid():
			rewritten = append(rewritten, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "edited", Time: m.GetTime()})
		default:
			kept := proto.Clone(m).(*sessionsv1.Message)
			kept.Id, kept.Version = 0, ""
			rewritten = append(rewritten, kept)
		}
	}
	if err := st.Replace(ctx, tip, sessions.ReplaceLive, false, rewritten); err != nil {
		t.Fatal(err)
	}
	whole := timelineOf(t, st, tip, sessions.TimelineLimit, 0)
	if got := timelinePreviews(whole.Entries); !slices.Equal(got, []string{"A", "edited", "C", "D"}) || whole.Total != 4 || whole.More {
		t.Fatalf("post-rewrite timeline = %q (total=%d more=%v), want [A, edited, C, D] (4, false)", got, whole.Total, whole.More)
	}
	for _, limit := range []int{1, 3} {
		var walked []int64
		for after, pages := int64(0), 0; ; pages++ {
			if pages > len(whole.Entries) {
				t.Fatalf("paging limit=%d did not terminate", limit)
			}
			page := timelineOf(t, st, tip, limit, after)
			walked = append(walked, timelineIDs(page.Entries)...)
			if page.Total != 4 || page.More != (page.Next != 0) {
				t.Fatalf("page(limit=%d) = %+v", limit, page)
			}
			if !page.More {
				break
			}
			after = page.Next
		}
		if !slices.Equal(walked, timelineIDs(whole.Entries)) {
			t.Errorf("walked(limit=%d) = %v, want %v", limit, walked, timelineIDs(whole.Entries))
		}
	}
	stale := timelineOf(t, st, tip, 2, before.Next)
	if !slices.Equal(timelineIDs(stale.Entries), timelineIDs(whole.Entries[:2])) || !stale.More || stale.Total != 4 {
		t.Errorf("stale cursor page = %q (more=%v total=%d), want first page again",
			timelinePreviews(stale.Entries), stale.More, stale.Total)
	}
}

// promptPreview collapses Unicode whitespace and ASCII separators into single spaces and ignores synthetic notices only at word boundaries.
func TestTimelinePreviewReadsLikeThePrompt(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ text, want string }{
		{"a\x1fb\x1c\x1d c\x1e", "a b c"},
		{"split \t\n lines ", "split lines"},
		{"[ASYNC COMPLETE\xc3\xa9] typed", "[ASYNC COMPLETE\xc3\xa9] typed"},
		{"\xe3\x80\x80wide\xe3\x80\x80space", "wide space"},
		{"[ASYNC COMPLETE] finished", ""},
		{"[ASYNC COMPLETE", ""},
		{"[async delegation complete: unit-1]", ""},
		{"[ASYNC DELEGATION TASK FAILED: unit-1, task 1/2]", ""},
		{"[IMPORTANT: Watch-pattern overflow: 21 notices]", ""},
		{"[ASYNC COMPLETE2 of them", "[ASYNC COMPLETE2 of them"},
		{"[ASYNC COMPLETE_x", "[ASYNC COMPLETE_x"},
		{"[ASYNC DELEGATION TASK FAILEDx", "[ASYNC DELEGATION TASK FAILEDx"},
		{"[IMPORTANT: Watch-pattern overflowing", "[IMPORTANT: Watch-pattern overflowing"},
	} {
		if got := promptPreview(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: c.text}); got != c.want {
			t.Errorf("promptPreview(%q) = %q, want %q", c.text, got, c.want)
		}
	}
}

// Jump executes within a single database snapshot, isolating mid-read rewrites and concurrent appends.
func TestJumpReadsOneView(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	root := ownedTestSession(t, st)
	if err := st.Append(ctx, root, askAndReply("A", 10)...); err != nil {
		t.Fatal(err)
	}
	b, c := askAndReply("B", 20), askAndReply("C", 30)
	tip, _ := rotated(t, st, root, 2, append(slices.Clone(b), c...)...)
	tries := 0
	var page *sessions.PromptPage
	held, err := st.snapshot(ctx, func(q querier) error {
		var err error
		page, err = jumpIn(ctx, hookedReads{querier: q, before: func() {
			tries++
			if err := st.Replace(ctx, tip, sessions.ReplaceLive, false, askAndReply("D", 40)); err != nil {
				t.Fatal(err)
			}
		}}, tip, c[0].GetId(), 2, nil)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !held || tries != 1 {
		t.Errorf("snapshot captured=%v after %d reads, want true after 1", held, tries)
	}
	if page == nil || !slices.Equal(pageTexts(page.Messages), []string{"C", "reply C"}) || page.Offset+page.Returned != page.Total || page.Newer {
		t.Fatalf("snapshot jump = %+v, want [C, reply C] at end", page)
	}
	if jump := jumpTo(t, st, tip, c[0].GetId(), 2, nil); jump != nil {
		t.Errorf("jump to rewritten prompt returned non-nil page")
	}
	if got := timelinePreviews(timelineOf(t, st, tip, 10, 0).Entries); !slices.Equal(got, []string{"A", "D"}) {
		t.Fatalf("post-rewrite timeline = %q", got)
	}

	appended := 0
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	d := timelineOf(t, st, tip, 10, 0).Entries[1].Message
	page, err = jumpIn(ctx, hookedReads{querier: db, before: func() {
		appended++
		if err := st.Append(ctx, tip, plainMessage(sessionsv1.Role_ROLE_ASSISTANT, fmt.Sprintf("live %d", appended))); err != nil {
			t.Fatal(err)
		}
	}}, tip, d, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if appended != 1 || page == nil || !slices.Equal(pageTexts(page.Messages), []string{"D", "reply D"}) ||
		page.Newer != (page.Offset+page.Returned < page.Total) {
		t.Errorf("jump during concurrent append = %+v after %d reads, want [D, reply D] after 1", page, appended)
	}
}

// Jump with previews truncates long tool results while recording full byte/rune counts and clearing Version, and nil previews returns full text.
func TestJumpCutsLongToolResults(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	root := ownedTestSession(t, st)
	big := `{"output": "` + strings.Repeat("Z", 9000) + `LINEAGE_TAIL", "exit_code": 0}`
	ask := plainMessage(sessionsv1.Role_ROLE_USER, "A")
	call := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT,
		ToolCalls: []*sessionsv1.ToolCall{{Id: "c-a", Name: "terminal", Arguments: `{"command":"run"}`}}}
	result := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: big, ToolCallId: "c-a", ToolName: "terminal"}
	if err := st.Append(ctx, root, ask, call, result); err != nil {
		t.Fatal(err)
	}
	tip, _ := rotated(t, st, root, 0, askAndReply("B", 20)...)
	if entries := timelineOf(t, st, tip, 10, 0).Entries; len(entries) == 0 || entries[0].Message != ask.GetId() {
		t.Fatalf("lineage timeline = %+v, want root prompt first", entries)
	}
	toolOf := func(page *sessions.PromptPage) *sessionsv1.Message {
		t.Helper()
		if page == nil {
			t.Fatal("jump returned nil page")
		}
		for _, m := range page.Messages {
			if m.GetRole() == sessionsv1.Role_ROLE_TOOL {
				return m
			}
		}
		t.Fatalf("page %v missing tool result", pageTexts(page.Messages))
		return nil
	}
	if whole := toolOf(jumpTo(t, st, tip, ask.GetId(), 10, nil)); whole.GetText() != big || whole.GetTruncated() {
		t.Errorf("full jump returned %d runes, truncated=%v", utf8.RuneCountInString(whole.GetText()), whole.GetTruncated())
	}
	page := jumpTo(t, st, tip, ask.GetId(), 10, &sessions.Previews{Chars: 2048})
	cut := toolOf(page)
	if page.Messages[0].GetText() != "A" || !cut.GetTruncated() || cut.GetContentBytes() != int64(len(big)) ||
		cut.GetContentChars() != int64(utf8.RuneCountInString(big)) || strings.Contains(cut.GetText(), "LINEAGE_TAIL") ||
		utf8.RuneCountInString(cut.GetText()) != 2048 || cut.GetVersion() != "" {
		t.Errorf("truncated tool result = (%d runes, truncated=%v, bytes=%d, chars=%d, version=%q)",
			utf8.RuneCountInString(cut.GetText()), cut.GetTruncated(), cut.GetContentBytes(), cut.GetContentChars(), cut.GetVersion())
	}
}

// Jump includes message reactions and reflects seen status updates.
func TestJumpShowsTheReactionsOnItsMessages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	ask, reply := plainMessage(sessionsv1.Role_ROLE_USER, "ask"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "reply")
	if err := st.Append(ctx, id, ask, reply); err != nil {
		t.Fatal(err)
	}
	before := time.Now().Add(-time.Second)
	for _, r := range []struct {
		message       int64
		emoji, author string
	}{{reply.GetId(), "👍", "user"}, {ask.GetId(), "🎉", "agent"}} {
		if _, ok, err := st.React(ctx, id, r.message, r.emoji, r.author); err != nil || !ok {
			t.Fatalf("React(%q, %q) = %v, %v", r.emoji, r.author, ok, err)
		}
	}
	after := time.Now().Add(time.Second)
	reactionIs := func(m *sessionsv1.Message, emoji, author string, seen bool) {
		t.Helper()
		list := m.GetReactions()
		if len(list) != 1 {
			t.Fatalf("message %q has %d reactions, want 1", m.GetText(), len(list))
		}
		r := list[0]
		at := r.GetAt().AsTime()
		if r.GetEmoji() != emoji || r.GetAuthor() != author || r.GetSeen() != seen || r.GetAt() == nil || at.Before(before) || at.After(after) {
			t.Errorf("message %q reaction = (%q, %q, %v, seen=%v), want (%q, %q, [%v..%v], seen=%v)", m.GetText(), r.GetEmoji(),
				r.GetAuthor(), at, r.GetSeen(), emoji, author, before, after, seen)
		}
	}
	for _, previews := range []*sessions.Previews{nil, {Chars: 100}} {
		page := jumpTo(t, st, id, ask.GetId(), 10, previews)
		if page == nil || len(page.Messages) != 2 {
			t.Fatalf("jump = %+v, want ask and reply", page)
		}
		reactionIs(page.Messages[0], "🎉", "agent", false)
		reactionIs(page.Messages[1], "👍", "user", false)
	}
	if _, err := st.UnseenReactions(ctx, id, "user"); err != nil {
		t.Fatal(err)
	}
	page := jumpTo(t, st, id, ask.GetId(), 10, nil)
	if page == nil || len(page.Messages) != 2 {
		t.Fatalf("jump = %+v, want ask and reply", page)
	}
	reactionIs(page.Messages[0], "🎉", "agent", false)
	reactionIs(page.Messages[1], "👍", "user", true)
}

// Timeline skips media-only user messages and tool results, and neither Timeline nor Jump mutates the transcript.
func TestTimelineReadsWithoutWriting(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	media := []*sessionsv1.Media{{MimeType: "image/png", Data: []byte("png")}}
	ask := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "multimodal ask", Media: media}
	picture := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Media: media}
	result := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "unread tool result", ToolCallId: "x", ToolName: "terminal"}
	if err := st.Append(ctx, id, ask, picture, result); err != nil {
		t.Fatal(err)
	}
	count, last, revision, err := st.TranscriptMark(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	page := timelineOf(t, st, id, 10, 0)
	if got := timelinePreviews(page.Entries); !slices.Equal(got, []string{"multimodal ask"}) || page.Total != 1 {
		t.Errorf("timeline = %q (total=%d), want [multimodal ask] (total=1)", got, page.Total)
	}
	if jump := jumpTo(t, st, id, ask.GetId(), 10, nil); jump == nil || len(jump.Messages) != 3 || len(jump.Messages[0].GetMedia()) != 1 {
		t.Errorf("jump to multimodal prompt = %+v, want 3 messages with media", jump)
	}
	if jump := jumpTo(t, st, id, picture.GetId(), 10, nil); jump != nil {
		t.Errorf("jump to media-only prompt returned non-nil page")
	}
	if c, l, r, err := st.TranscriptMark(ctx, id); err != nil || c != count || l != last || r != revision {
		t.Errorf("transcript mark changed from (%d, %d, %d) to (%d, %d, %d) (%v)", count, last, revision, c, l, r, err)
	}
}
