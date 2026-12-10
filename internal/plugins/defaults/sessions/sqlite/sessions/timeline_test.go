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

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// timelineOf reads one page of the timeline of the session and fails the test on an error
func timelineOf(t *testing.T, st *store, id string, limit int, after int64) sessions.Timeline {
	t.Helper()
	page, err := st.Timeline(t.Context(), id, limit, after)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

// jumpTo reads the page that starts at the prompt and fails the test on an error
func jumpTo(t *testing.T, st *store, id string, message int64, limit int, previews *sessions.Previews) *sessions.PromptPage {
	t.Helper()
	page, err := st.Jump(t.Context(), id, message, limit, previews)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

// jumpTexts returns the texts of the messages of a jump page, none for no page
func jumpTexts(page *sessions.PromptPage) []string {
	if page == nil {
		return nil
	}
	return pageTexts(page.Messages)
}

// timelinePreviews returns the preview of each entry
func timelinePreviews(entries []sessions.TimelineEntry) []string {
	out := []string{}
	for _, e := range entries {
		out = append(out, e.Preview)
	}
	return out
}

// timelineIDs returns the row id of each entry
func timelineIDs(entries []sessions.TimelineEntry) []int64 {
	out := []int64{}
	for _, e := range entries {
		out = append(out, e.Message)
	}
	return out
}

// entryIs fails the test when the entry differs from want in any field, the times compared as instants
func entryIs(t *testing.T, got, want sessions.TimelineEntry) {
	t.Helper()
	if got.Message != want.Message || got.Session != want.Session || got.Role != want.Role || got.Preview != want.Preview ||
		!got.Time.Equal(want.Time) || got.Display != want.Display || got.Summary != want.Summary || got.Slot != want.Slot {
		t.Errorf("the entry is %+v, want %+v", got, want)
	}
}

// askAndReply returns a prompt with the text at the second at, and the reply to it a second later
func askAndReply(text string, at int64) []*sessionsv1.Message {
	return []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: text, Time: timestamppb.New(time.Unix(at, 0))},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "reply " + text, Time: timestamppb.New(time.Unix(at+1, 0))},
	}
}

// rotated continues the session the way compression does, with a summary and then copies of the last carry messages the model reads, and
// stores more in the continuation. It returns the continuation's id and its summary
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

// hookedReads is a querier that runs before ahead of each read of message bodies, the read a jump makes once it listed its page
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

// The timeline lists the prompts a person typed in a session, in display order and a page at a time. Each entry holds the id of the shown
// row, its session, its role, the preview on one line, its time, its display kind, its summary flag and its slot, and no tool call or
// result is an entry. A preview keeps at most 120 characters, the last an ellipsis, the next page starts after the slot the page before
// gave, and the last page gives none (upstream test_session_timeline.py test_timeline_pages_project_human_prompts_without_tool_payloads)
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
		t.Fatalf("the first page holds %d entries, want 1", len(page.Entries))
	}
	entryIs(t, page.Entries[0], sessions.TimelineEntry{Message: first.GetId(), Session: id, Role: sessionsv1.Role_ROLE_USER, Preview: "First prompt",
		Time: time.Unix(200, 0), Slot: first.GetId()})
	if page.Limit != 1 || page.After != 0 || page.Returned != 1 || page.Total != 2 || !page.More || page.Next != first.GetId() {
		t.Errorf("the first page is limit %d after %d, %d of %d, more %v, next %d; want limit 1 after 0, 1 of 2, more, next %d", page.Limit,
			page.After, page.Returned, page.Total, page.More, page.Next, first.GetId())
	}
	rest := timelineOf(t, st, id, 1, page.Next)
	if len(rest.Entries) != 1 {
		t.Fatalf("the second page holds %d entries, want 1", len(rest.Entries))
	}
	entryIs(t, rest.Entries[0], sessions.TimelineEntry{Message: second.GetId(), Session: id, Role: sessionsv1.Role_ROLE_USER,
		Preview: strings.Repeat("é", 119) + previewEllipsis, Time: time.Unix(100, 0), Slot: second.GetId()})
	if n := utf8.RuneCountInString(rest.Entries[0].Preview); n != sessions.PromptPreview {
		t.Errorf("the cut preview holds %d characters, want %d", n, sessions.PromptPreview)
	}
	if last, _ := utf8.DecodeLastRuneInString(rest.Entries[0].Preview); last != 0x2026 {
		t.Errorf("the cut preview ends with %U, want the horizontal ellipsis U+2026", last)
	}
	if rest.After != page.Next || rest.Returned != 1 || rest.Total != 2 || rest.More || rest.Next != 0 {
		t.Errorf("the second page is after %d, %d of %d, more %v, next %d; want after %d, 1 of 2, no more and no next", rest.After, rest.Returned,
			rest.Total, rest.More, rest.Next, page.Next)
	}
}

// Only the turns a person sent are prompts, each shown as the person sees it. A row with a display kind other than steer, a row only the
// model reads, a rewound row, a summary handoff alone, a nudge, and every notice icebath sends as the user in any case is left out. A
// carrier shows the turn it carries past the handoff, a steer row shows its words, from inside its marks when it shows them, and a steer
// row whose marks hold no words is left out. A skill turn shows the skill's command with what was asked of it, and a long prompt is cut
// with the spaces before the cut trimmed. A jump starts only at a prompt (upstream test_session_timeline.py
// test_compacted_timeline_and_jump_share_display_order_and_visibility)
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
	sent := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "keep going", Sent: contexts.SteerOpen + "\nkeep going\n" + contexts.SteerClose,
		Display: "steer"}
	marked := steer(contexts.SteerOpen + "\n  look   there \n" + contexts.SteerClose)
	reworded := steer("[OUT-OF-BAND USER MESSAGE from the person]\nreworded words\n" + contexts.SteerClose)
	skill := user(sessions.SkillPrefix + `"deploy" skill, asking you to follow its instructions. The full skill content is loaded below.]` +
		"\n\nSteps of the skill.\n\nThe user has provided the following instruction alongside the skill invocation: ship the build")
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
	want := []string{"old ask", "live ask", "merged ask", "keep going", "look there", "reworded words", "/deploy ship the build",
		strings.Repeat("a", 118) + previewEllipsis, strings.Repeat("c", 120)}
	if got := timelinePreviews(page.Entries); !slices.Equal(got, want) {
		t.Fatalf("the timeline lists %q, want %q", got, want)
	}
	if want := []int64{shown.GetId(), carrier.GetId(), merged.GetId(), sent.GetId(), marked.GetId(), reworded.GetId(), skill.GetId(), long.GetId(),
		exact.GetId()}; !slices.Equal(timelineIDs(page.Entries), want) {
		t.Errorf("the timeline lists the rows %v, want %v", timelineIDs(page.Entries), want)
	}
	if e := page.Entries[1]; e.Display != "hidden" || !e.Summary {
		t.Errorf("the carrier's entry has the display kind %q and summary %v, want hidden and a summary", e.Display, e.Summary)
	}
	if e := page.Entries[3]; e.Display != "steer" || e.Summary {
		t.Errorf("the steer's entry has the display kind %q and summary %v, want steer and no summary", e.Display, e.Summary)
	}
	if page.Total != len(want) || page.More || page.Next != 0 {
		t.Errorf("the timeline counts %d prompts, more %v, next %d; want %d, no more and no next", page.Total, page.More, page.Next, len(want))
	}
	for _, m := range append([]*sessionsv1.Message{answer, rewound}, left...) {
		if jump := jumpTo(t, st, id, m.GetId(), 10, nil); jump != nil {
			t.Errorf("a jump to %q, which is no prompt, gives a page from %d", m.GetText(), jump.Message)
		}
	}
	jump := jumpTo(t, st, id, carrier.GetId(), 2, nil)
	if jump == nil || len(jump.Messages) != 2 || jump.Messages[0].GetId() != carrier.GetId() || jump.Messages[1].GetId() != merged.GetId() {
		t.Fatalf("a jump to the carrier gives %+v, want the carrier and the merged ask", jump)
	}
}

// After a compaction in place the timeline, a jump and a display page read one list: a carried copy shows in place of its folded original
// at the original's slot, and a page of the timeline goes on after the cursor the page before gave. A cursor past every prompt reads an
// empty page with the count of every prompt. A jump starts at the shown row of a prompt with the count of the messages before it and of
// all of them, and a folded original that its copy outshows, a summary and a reply are no place to start (upstream
// test_session_timeline.py test_compacted_timeline_and_jump_share_display_order_and_visibility and
// test_cursor_survives_compaction_between_pages)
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
		t.Fatalf("before the compaction the timeline lists %q (more %v) with the cursor %d, want old ask (more true) with %d", got,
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
		t.Fatalf("after the compaction the timeline lists %q", got)
	}
	if e := whole.Entries[0]; e.Message != old[0].GetId() || e.Slot != old[0].GetId() {
		t.Errorf("the folded prompt is listed as the row %d at %d, want its own row %d", e.Message, e.Slot, old[0].GetId())
	}
	if e := whole.Entries[1]; e.Message != copies[1].GetId() || e.Slot != retained[0].GetId() {
		t.Errorf("the carried prompt is listed as the row %d at %d, want its copy %d at its original's slot %d", e.Message, e.Slot, copies[1].GetId(),
			retained[0].GetId())
	}
	rest := timelineOf(t, st, id, 2, before.Next)
	if got := timelinePreviews(rest.Entries); !slices.Equal(got, []string{"retained ask", "live ask"}) || rest.Total != 3 || rest.More {
		t.Errorf("the page after the old cursor lists %q of %d, more %v; want retained ask, live ask of 3 and no more", got, rest.Total,
			rest.More)
	}
	past := timelineOf(t, st, id, 2, 99999)
	if len(past.Entries) != 0 || past.Total != 3 || past.More || past.Next != 0 || past.After != 99999 {
		t.Errorf("a page past every prompt is %+v, want no entries of 3", past)
	}
	display := rowIDList(readPage(t, st, id, sessions.Read{View: sessions.Display}).Messages)
	for _, e := range whole.Entries {
		at := slices.Index(display, e.Message)
		jump := jumpTo(t, st, id, e.Message, 2, nil)
		if at < 0 || jump == nil {
			t.Fatalf("the prompt %q is at %d of the display %v, and a jump to it gives %+v", e.Preview, at, display, jump)
		}
		end := min(len(display), at+2)
		if got := rowIDList(jump.Messages); !slices.Equal(got, display[at:end]) || jump.Offset != at || jump.Total != len(display) ||
			jump.Returned != end-at || jump.Older != (at > 0) || jump.Newer != (end < len(display)) || jump.Message != e.Message || jump.Limit != 2 {
			t.Errorf("a jump to %q gives %v at %d of %d (returned %d, older %v, newer %v); want %v at %d of %d", e.Preview, got, jump.Offset,
				jump.Total, jump.Returned, jump.Older, jump.Newer, display[at:end], at, len(display))
		}
	}
	jump := jumpTo(t, st, id, copies[1].GetId(), 2, nil)
	if jump == nil || jump.Next == nil {
		t.Fatal("a jump with messages before it gives no cursor")
	}
	earlier := readPage(t, st, id, sessions.Read{View: sessions.Display, Latest: true, Limit: limitOf(100), Before: jump.Next})
	if at := slices.Index(display, copies[1].GetId()); !slices.Equal(rowIDList(earlier.Messages), display[:at]) {
		t.Errorf("the page before the jump page holds %v, want %v", rowIDList(earlier.Messages), display[:at])
	}
	if got := jumpTexts(jumpTo(t, st, id, copies[1].GetId(), 2, nil)); !slices.Equal(got, []string{"retained ask", "reply retained ask"}) {
		t.Errorf("a jump to the carried prompt reads %q", got)
	}
	for _, row := range []int64{retained[0].GetId(), summary.GetId(), old[1].GetId(), live[1].GetId()} {
		if jump := jumpTo(t, st, id, row, 2, nil); jump != nil {
			t.Errorf("a jump to the row %d, which is no shown prompt, gives a page", row)
		}
	}
}

// A jump holds at most its limit of the shown messages of the lineage, and starts only at a shown prompt of the session or its lineage: a
// prompt of another conversation, a reply, an unknown row and an unknown session give no page. A limit outside the bounds, a cursor below
// 0 and a preview length of 0 are refused, and an unknown session has an empty timeline (upstream test_session_timeline.py
// test_exact_owner_lineage_validation_and_bounded_jump)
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
		t.Fatalf("the first page of the lineage is %+v, want the root's prompt of 3", page)
	}
	display := rowIDList(readPage(t, st, tip, sessions.Read{View: sessions.Display, Lineage: true}).Messages)
	jump := jumpTo(t, st, tip, first[0].GetId(), sessions.JumpLimit, nil)
	if jump == nil || len(jump.Messages) != sessions.JumpLimit || jump.Returned != sessions.JumpLimit || jump.Offset != 0 || jump.Older || !jump.Newer ||
		jump.Total != len(display) || !slices.Equal(rowIDList(jump.Messages), display[:sessions.JumpLimit]) || jump.Next != nil {
		t.Fatalf("a jump to the root's prompt gives %+v, want the first %d of the %d shown messages", jump, sessions.JumpLimit, len(display))
	}
	foreign := ownedTestSession(t, st)
	other := plainMessage(sessionsv1.Role_ROLE_USER, "foreign ask")
	if err := st.Append(ctx, foreign, other); err != nil {
		t.Fatal(err)
	}
	for _, row := range []int64{other.GetId(), steps[1].GetId(), first[1].GetId(), 999999, 0, -1} {
		if jump := jumpTo(t, st, tip, row, 10, nil); jump != nil {
			t.Errorf("a jump to the row %d gives a page", row)
		}
	}
	if jump := jumpTo(t, st, "absent", first[0].GetId(), 10, nil); jump != nil {
		t.Errorf("a jump in an unknown session gives a page")
	}
	if absent := timelineOf(t, st, "absent", 10, 0); len(absent.Entries) != 0 || absent.Total != 0 || absent.More {
		t.Errorf("an unknown session has the timeline %+v", absent)
	}
	if alone := timelineOf(t, st, root, 10, 0); !slices.Equal(timelinePreviews(alone.Entries), []string{"root ask"}) {
		t.Errorf("the root alone lists %q", timelinePreviews(alone.Entries))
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

// The timeline of a lineage lists the prompts of every segment once, at the place of each message, with the rows a display page of the
// lineage shows, and pages through them by place. A jump into an ancestor reads the display page's list from that prompt on (upstream
// test_session_timeline.py test_rotated_lineage_timeline_lists_every_segment_and_jumps_into_ancestors)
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
		t.Fatalf("the lineage lists %q", got)
	}
	if got := timelineIDs(whole.Entries); !slices.Equal(got, prompts) {
		t.Errorf("the lineage lists the rows %v, the display page shows %v", got, prompts)
	}
	// Prompt 2 shows as the copy its child carried, at the place of the root's row
	if e := whole.Entries[1]; e.Session != mid || e.Slot != turns[1][0].GetId() {
		t.Errorf("Prompt 2 is listed in %s at %d, want %s at %d", e.Session, e.Slot, mid, turns[1][0].GetId())
	}
	first := timelineOf(t, st, tip, 2, 0)
	rest := timelineOf(t, st, tip, 2, first.Next)
	if got := timelineIDs(append(slices.Clone(first.Entries), rest.Entries...)); !slices.Equal(got, prompts) || rest.Total != 4 || rest.More ||
		!first.More || first.Next != whole.Entries[1].Slot {
		t.Errorf("two pages list %v of %d (more %v, cursor %d), want %v of 4", got, rest.Total, rest.More, first.Next, prompts)
	}
	for _, row := range prompts {
		at := slices.Index(display, row)
		end := min(len(display), at+3)
		jump := jumpTo(t, st, tip, row, 3, nil)
		if jump == nil || !slices.Equal(rowIDList(jump.Messages), display[at:end]) || jump.Offset != at || jump.Total != len(display) ||
			jump.Older != (at > 0) || jump.Newer != (end < len(display)) {
			t.Errorf("a jump to the row %d gives %+v, want %v at %d of %d", row, jump, display[at:end], at, len(display))
		}
	}
	jump := jumpTo(t, st, tip, prompts[2], 2, nil)
	if jump == nil || jump.Next == nil {
		t.Fatal("a jump with messages before it gives no cursor")
	}
	earlier := readPage(t, st, tip, sessions.Read{View: sessions.Display, Lineage: true, Latest: true, Limit: limitOf(100), Before: jump.Next})
	if at := slices.Index(display, prompts[2]); !slices.Equal(rowIDList(earlier.Messages), display[:at]) {
		t.Errorf("the page before the jump page holds %v, want %v", rowIDList(earlier.Messages), display[:at])
	}
	if got := jumpTexts(jumpTo(t, st, tip, prompts[0], 3, nil)); !slices.Equal(got, []string{"Prompt 1", "reply Prompt 1", "Prompt 2"}) {
		t.Errorf("a jump into the root reads %q", got)
	}
}

// A page of the timeline of a lineage resumes after the prompt whose place the cursor names, and starts over when the lineage no longer
// shows that prompt, so it never skips one. One session pages by slot, which is its display order, so its pages go on past a slot that no
// longer shows (upstream test_session_timeline.py test_rotated_lineage_pages_in_display_order_after_a_transcript_rewrite and
// test_cursor_survives_compaction_between_pages)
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
		t.Fatalf("the first page lists %q", got)
	}
	withdrawRow(t, st, b[0].GetId())
	whole := timelineOf(t, st, tip, sessions.TimelineLimit, 0)
	if got := timelinePreviews(whole.Entries); !slices.Equal(got, []string{"A", "C", "D"}) {
		t.Fatalf("after B was taken back the lineage lists %q", got)
	}
	stale := timelineOf(t, st, tip, 2, before.Next)
	if !slices.Equal(timelineIDs(stale.Entries), timelineIDs(whole.Entries[:2])) || !stale.More || stale.Total != 3 {
		t.Errorf("a page after the gone prompt lists %q (more %v, of %d), want the first page again", timelinePreviews(stale.Entries), stale.More,
			stale.Total)
	}
	var walked []int64
	for after, pages := int64(0), 0; ; pages++ {
		if pages > len(whole.Entries) {
			t.Fatal("paging the lineage one prompt at a time never ended")
		}
		page := timelineOf(t, st, tip, 1, after)
		walked = append(walked, timelineIDs(page.Entries)...)
		if page.Total != 3 || page.More != (page.Next != 0) {
			t.Fatalf("a page of one is %+v", page)
		}
		if !page.More {
			break
		}
		after = page.Next
	}
	if !slices.Equal(walked, timelineIDs(whole.Entries)) {
		t.Errorf("paging one prompt at a time lists %v, want %v", walked, timelineIDs(whole.Entries))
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
		t.Errorf("one session's page after its gone prompt lists %q of %d (more %v), want G of 2", got, next.Total, next.More)
	}
}

// A cursor that the timeline of one session gave out keeps its place once a rotation carries the prompt into a continuation: the carried
// copy shows in place of its original at the original's place, and the page after the cursor goes on with the prompts after it. The summary
// of the continuation is no prompt (upstream test_session_timeline.py test_cursor_and_prompt_marks_survive_a_rotation_between_pages)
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
		t.Fatalf("the first page lists %q with the cursor %d", got, first.Next)
	}
	tip, summary := rotated(t, st, root, 4, askAndReply("D", 40)...)
	rest := timelineOf(t, st, tip, 2, first.Next)
	if got := timelinePreviews(rest.Entries); !slices.Equal(got, []string{"C", "D"}) || rest.More || rest.Total != 4 {
		t.Errorf("the page after the cursor lists %q of %d (more %v), want C and D of 4", got, rest.Total, rest.More)
	}
	whole := timelineOf(t, st, tip, sessions.TimelineLimit, 0)
	if len(whole.Entries) != 4 || whole.Entries[1].Session != tip || whole.Entries[1].Slot != b[0].GetId() || whole.Entries[1].Message == b[0].GetId() {
		t.Errorf("B is listed as %+v, want the carried copy in %s at %d", whole.Entries, tip, b[0].GetId())
	}
	if jump := jumpTo(t, st, tip, summary.GetId(), 10, nil); jump != nil {
		t.Errorf("a jump to the summary gives a page")
	}
}

// A jump lists its page and then reads the bodies. While a rewrite keeps removing listed rows between the two it lists again, three times
// at most, and then keeps the rows up to the first one gone, so the page never holds a row without its predecessor. A prompt that is gone
// gives no page, never an empty one (upstream test_session_timeline.py test_lineage_jump_never_returns_a_page_with_a_hole and
// test_lineage_jump_reads_one_snapshot_when_a_rewrite_lands_mid_read)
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
		t.Errorf("the jump read the bodies %d times, want %d", tries, stableReads)
	}
	if page == nil || !slices.Equal(rowIDList(page.Messages), []int64{ask.GetId(), answer.GetId()}) || page.Offset != 0 || page.Returned != 2 ||
		page.Total != 3 || page.Older || !page.Newer || page.Message != ask.GetId() || page.Limit != 10 {
		t.Fatalf("the jump gives %+v, want the prompt and its answer, 2 of 3", page)
	}
	if display := rowIDList(readPage(t, st, tip, sessions.Read{View: sessions.Display, Lineage: true}).Messages); len(display) < 2 ||
		!slices.Equal(display[:2], rowIDList(page.Messages)) {
		t.Errorf("the page %v is not the start of the display %v", rowIDList(page.Messages), display)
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
		t.Errorf("a jump whose prompt went gives %+v, %v after %d reads, want no page after 1", page, err, dropped)
	}

	// Across a lineage too: a rewrite that drops the prompt of the continuation between the list and the read of the bodies leaves no prompt
	// to list again, and the jump gives no page, never an empty one
	base := ownedTestSession(t, st)
	if err := st.Append(ctx, base, askAndReply("E", 10)...); err != nil {
		t.Fatal(err)
	}
	later := askAndReply("F", 20)
	top, _ := rotated(t, st, base, 0, later...)
	if got := timelinePreviews(timelineOf(t, st, top, 10, 0).Entries); !slices.Equal(got, []string{"E", "F"}) {
		t.Fatalf("the lineage lists %q, want E and F", got)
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
		t.Errorf("a jump whose prompt went from the continuation gives %+v, %v after %d reads, want no page after 1", page, err, vanished)
	}
}

// A rewrite of the continuation that puts a new prompt in place of one listed keeps the timeline in the display order of the lineage, and
// paging it a prompt or three at a time lists that order once. A cursor the rewrite took away starts the next page over at the first
// prompt, so no prompt is skipped (upstream test_session_timeline.py
// test_rotated_lineage_pages_in_display_order_after_a_transcript_rewrite)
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
		t.Fatalf("before the rewrite the first page lists %q with more %v", got, before.More)
	}
	model, err := st.Messages(ctx, tip, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	// The rewrite keeps every message of the continuation but its summary, each with its uid, and puts a new prompt in place of B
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
		t.Fatalf("after the rewrite the lineage lists %q of %d, more %v; want A, edited, C and D of 4", got, whole.Total, whole.More)
	}
	for _, limit := range []int{1, 3} {
		var walked []int64
		for after, pages := int64(0), 0; ; pages++ {
			if pages > len(whole.Entries) {
				t.Fatalf("paging the lineage %d at a time never ended", limit)
			}
			page := timelineOf(t, st, tip, limit, after)
			walked = append(walked, timelineIDs(page.Entries)...)
			if page.Total != 4 || page.More != (page.Next != 0) {
				t.Fatalf("a page of %d is %+v", limit, page)
			}
			if !page.More {
				break
			}
			after = page.Next
		}
		if !slices.Equal(walked, timelineIDs(whole.Entries)) {
			t.Errorf("paging %d at a time lists %v, want %v", limit, walked, timelineIDs(whole.Entries))
		}
	}
	stale := timelineOf(t, st, tip, 2, before.Next)
	if !slices.Equal(timelineIDs(stale.Entries), timelineIDs(whole.Entries[:2])) || !stale.More || stale.Total != 4 {
		t.Errorf("a page after the cursor the rewrite took away lists %q (more %v, of %d), want the first page again",
			timelinePreviews(stale.Entries), stale.More, stale.Total)
	}
}

// A preview is the prompt on one line: each run of spaces of any script, and of the separators U+001C to U+001F, is one space. A notice
// opening ends where the text does or at a character that is no letter, digit or underscore of any script, so a prompt that only starts
// like a notice is listed with its text (upstream timeline.py _prompt_preview and _SYNTHETIC_PROMPT)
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
			t.Errorf("the prompt %q previews as %q, want %q", c.text, got, c.want)
		}
	}
}

// A jump reads over one view of the database: a rewrite that lands after the page was listed leaves the whole page that view had, read
// once, and the view holds. An append that lands while a jump reads on a view that is not pinned costs no second listing (upstream
// test_session_timeline.py test_lineage_jump_reads_one_snapshot_when_a_rewrite_lands_mid_read and
// test_lineage_jump_ignores_appends_landing_mid_read)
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
		t.Errorf("the view held %v after %d reads, want a view that held after 1", held, tries)
	}
	if page == nil || !slices.Equal(pageTexts(page.Messages), []string{"C", "reply C"}) || page.Offset+page.Returned != page.Total || page.Newer {
		t.Fatalf("the jump in the view gives %+v, want C and its reply at the end", page)
	}
	if jump := jumpTo(t, st, tip, c[0].GetId(), 2, nil); jump != nil {
		t.Errorf("a jump to the rewritten prompt gives a page")
	}
	if got := timelinePreviews(timelineOf(t, st, tip, 10, 0).Entries); !slices.Equal(got, []string{"A", "D"}) {
		t.Fatalf("after the rewrite the lineage lists %q", got)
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
		t.Errorf("a jump with an append landing gives %+v after %d reads, want D and its reply after 1", page, appended)
	}
}

// A jump with previews cuts a long tool result inside the store the way a display page cuts it, marks it truncated with the size of its whole
// text and gives it no version, and a jump without previews reads it whole (upstream test_session_timeline.py
// test_lineage_jump_honors_tool_preview_chars)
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
		t.Fatalf("the lineage lists %+v, want the root's prompt first", entries)
	}
	toolOf := func(page *sessions.PromptPage) *sessionsv1.Message {
		t.Helper()
		if page == nil {
			t.Fatal("the jump gives no page")
		}
		for _, m := range page.Messages {
			if m.GetRole() == sessionsv1.Role_ROLE_TOOL {
				return m
			}
		}
		t.Fatalf("the page %v holds no tool result", pageTexts(page.Messages))
		return nil
	}
	if whole := toolOf(jumpTo(t, st, tip, ask.GetId(), 10, nil)); whole.GetText() != big || whole.GetTruncated() {
		t.Errorf("without previews the result reads %d characters, truncated %v", utf8.RuneCountInString(whole.GetText()), whole.GetTruncated())
	}
	page := jumpTo(t, st, tip, ask.GetId(), 10, &sessions.Previews{Chars: 2048})
	cut := toolOf(page)
	if page.Messages[0].GetText() != "A" || !cut.GetTruncated() || cut.GetContentBytes() != int64(len(big)) ||
		cut.GetContentChars() != int64(utf8.RuneCountInString(big)) || strings.Contains(cut.GetText(), "LINEAGE_TAIL") ||
		utf8.RuneCountInString(cut.GetText()) != 2048 || cut.GetVersion() != "" {
		t.Errorf("with previews the result reads %d characters, truncated %v, %d bytes and %d characters whole, version %q",
			utf8.RuneCountInString(cut.GetText()), cut.GetTruncated(), cut.GetContentBytes(), cut.GetContentChars(), cut.GetVersion())
	}
}

// A reaction written with React comes back from a jump on its message with its emoji, its author, its time and whether it was seen, with
// previews or without, and once the author was told of it the jump shows it seen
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
			t.Fatalf("the reaction %q by %q gives %v, %v", r.emoji, r.author, ok, err)
		}
	}
	after := time.Now().Add(time.Second)
	reactionIs := func(m *sessionsv1.Message, emoji, author string, seen bool) {
		t.Helper()
		list := m.GetReactions()
		if len(list) != 1 {
			t.Fatalf("the message %q has %d reactions, want 1", m.GetText(), len(list))
		}
		r := list[0]
		at := r.GetAt().AsTime()
		if r.GetEmoji() != emoji || r.GetAuthor() != author || r.GetSeen() != seen || r.GetAt() == nil || at.Before(before) || at.After(after) {
			t.Errorf("the message %q has the reaction %q by %q at %v, seen %v; want %q by %q between %v and %v, seen %v", m.GetText(), r.GetEmoji(),
				r.GetAuthor(), at, r.GetSeen(), emoji, author, before, after, seen)
		}
	}
	for _, previews := range []*sessions.Previews{nil, {Chars: 100}} {
		page := jumpTo(t, st, id, ask.GetId(), 10, previews)
		if page == nil || len(page.Messages) != 2 {
			t.Fatalf("the jump gives %+v, want the ask and the reply", page)
		}
		reactionIs(page.Messages[0], "🎉", "agent", false)
		reactionIs(page.Messages[1], "👍", "user", false)
	}
	if _, err := st.UnseenReactions(ctx, id, "user"); err != nil {
		t.Fatal(err)
	}
	page := jumpTo(t, st, id, ask.GetId(), 10, nil)
	if page == nil || len(page.Messages) != 2 {
		t.Fatalf("the jump gives %+v, want the ask and the reply", page)
	}
	reactionIs(page.Messages[0], "🎉", "agent", false)
	reactionIs(page.Messages[1], "👍", "user", true)
}

// A prompt that carries media shows its text, a turn of media alone is no prompt since it has no text to show, a tool result is never
// read as one, and reading the timeline and a jump changes nothing stored (upstream test_session_timeline.py
// test_timeline_sql_never_reads_tool_columns_or_writes)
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
		t.Errorf("the timeline lists %q of %d, want the multimodal ask alone", got, page.Total)
	}
	if jump := jumpTo(t, st, id, ask.GetId(), 10, nil); jump == nil || len(jump.Messages) != 3 || len(jump.Messages[0].GetMedia()) != 1 {
		t.Errorf("a jump to the multimodal ask gives %+v, want the three messages with the ask's media", jump)
	}
	if jump := jumpTo(t, st, id, picture.GetId(), 10, nil); jump != nil {
		t.Errorf("a jump to the turn of media alone gives a page")
	}
	if c, l, r, err := st.TranscriptMark(ctx, id); err != nil || c != count || l != last || r != revision {
		t.Errorf("the reads moved the transcript from %d, %d, %d to %d, %d, %d (%v)", count, last, revision, c, l, r, err)
	}
}
