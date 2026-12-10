package sessions

import (
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A page after a message reads the active rows stored after it, oldest first and up to the limit: the newest message reads an empty page,
// a rewound message still anchors a page, and an unknown session reads an empty page (upstream
// test_read_transcript_after_id_pages_active_rows_forward and test_read_transcript_unknown_session_and_request_validation, whose record
// checks TestReadCheck pins)
func TestPageAfterAMessageReadsTheLaterActiveRows(t *testing.T) {
	t.Parallel()
	st, id, list := messagesContractDialogue(t)
	after := func(anchor int64, limit *int) []string {
		t.Helper()
		return pageTexts(readPage(t, st, id, sessions.Read{View: sessions.Model, After: anchor, Limit: limit}).Messages)
	}
	if got := after(list[1].GetId(), nil); !slices.Equal(got, []string{"u2", "a2", "u3", "a3"}) {
		t.Errorf("the page after a1 reads %q", got)
	}
	if got := after(list[1].GetId(), limitOf(2)); !slices.Equal(got, []string{"u2", "a2"}) {
		t.Errorf("the page of two after a1 reads %q", got)
	}
	if got := after(list[5].GetId(), nil); len(got) != 0 {
		t.Errorf("the page after the newest message reads %q", got)
	}
	messagesContractRewindFrom(t, st, id, list[4].GetId())
	if got := after(list[1].GetId(), nil); !slices.Equal(got, []string{"u2", "a2"}) {
		t.Errorf("after the rewind the page after a1 reads %q", got)
	}
	if got := after(list[4].GetId(), nil); len(got) != 0 {
		t.Errorf("the page after the rewound u3 reads %q", got)
	}
	if page := readPage(t, st, "no-such", sessions.Read{}); len(page.Messages) != 0 || page.More || page.Next != nil {
		t.Errorf("an unknown session reads %v", page)
	}
}

// A cursor of a session whose id runs to hundreds of characters stays a short token, pages that session on, and is refused by another
// session with a long id (upstream test_long_session_id_cursor_round_trips_within_token_limit)
func TestPageCursorOfALongSessionID(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := pruneOwned(t)
	long := func(fill string) string {
		t.Helper()
		created, err := st.Create(ctx, &sessionsv1.Session{Id: "long-session-" + strings.Repeat(fill, 440), Profile: "default", Source: "app"})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Own(ctx, created.GetId()); err != nil {
			t.Fatal(err)
		}
		return created.GetId()
	}
	a, b := long("a"), long("b")
	if err := st.Append(ctx, a, numbered("la", 0, 10)...); err != nil {
		t.Fatal(err)
	}
	if err := st.Append(ctx, b, plainMessage(sessionsv1.Role_ROLE_USER, "lb-0")); err != nil {
		t.Fatal(err)
	}
	read := sessions.Read{View: sessions.Display, Limit: limitOf(4), Latest: true, Lineage: true}
	first := readPage(t, st, a, read)
	if !first.More || first.Next == nil {
		t.Fatalf("the newest page has more %v and the cursor %v", first.More, first.Next)
	}
	token := first.Next.Encode()
	if len(token) > 512 {
		t.Fatalf("the cursor token has %d characters", len(token))
	}
	decoded, err := sessions.DecodeCursor(token)
	if err != nil {
		t.Fatal(err)
	}
	read.Before = &decoded
	if got := pageTexts(readPage(t, st, a, read).Messages); !slices.Equal(got, numberedTexts("la", 2, 6)) {
		t.Errorf("the page before the cursor reads %q", got)
	}
	_, err = st.Page(ctx, b, read)
	refusedAt(t, err, "before")
}

// A walk back over the model view with previews cuts a long terminal result on the page before the cursor and keeps a patch whole, and
// the last page gives no cursor (upstream test_active_view_cursor_walk_and_tool_preview_parity)
func TestPageModelViewWalkCutsLongResults(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id := pruneOwned(t)
	turn := toolTurn("old-prompt",
		turnCall{id: "c-t", tool: "terminal", arguments: `{"command":"ls"}`, result: `{"output":"` + strings.Repeat("Q", 6000) + `TAIL_END","exit_code":0}`},
		turnCall{id: "c-p", tool: "patch", arguments: `{"path":"f.py"}`, result: `{"path":"f.py","inline_diff":"+` + strings.Repeat("P", 4000) + `PATCH_END"}`})
	turn = append(turn, plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "old-done"))
	for i := range 5 {
		turn = append(turn, plainMessage(sessionsv1.Role_ROLE_USER, "new-"+string(rune('0'+i))))
	}
	if _, err := st.AppendBatch(ctx, id, 0, turn); err != nil {
		t.Fatal(err)
	}
	read := sessions.Read{View: sessions.Model, Limit: limitOf(5), Latest: true, Previews: toolPreviews()}
	first := readPage(t, st, id, read)
	if got := pageTexts(first.Messages); !slices.Equal(got, []string{"new-0", "new-1", "new-2", "new-3", "new-4"}) || !first.More || first.Next == nil {
		t.Fatalf("the newest page reads %q with more %v and the cursor %v", got, first.More, first.Next)
	}
	read.Before = first.Next
	second := readPage(t, st, id, read)
	if second.More || second.Next != nil {
		t.Errorf("the oldest page has more %v and the cursor %v", second.More, second.Next)
	}
	results := resultsByCall(second.Messages)
	if m := results["c-t"]; m == nil || !m.GetTruncated() || strings.Contains(m.GetText(), "TAIL_END") {
		t.Errorf("the terminal result reads truncated %v: %.80q", m.GetTruncated(), m.GetText())
	}
	if m := results["c-p"]; m == nil || m.GetTruncated() || !strings.Contains(m.GetText(), "PATCH_END") {
		t.Errorf("the patch result reads truncated %v without its end", m.GetTruncated())
	}
}
