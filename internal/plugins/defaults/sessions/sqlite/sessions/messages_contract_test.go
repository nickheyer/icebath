package sessions

import (
	"errors"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The reads of a session the store does not have are empty answers, never errors: every view of its rows, its watermark and its count of
// shown messages, while its record is the typed not found (upstream test_unknown_session_reads_are_typed_empties_not_errors)
func TestReadsOfAnUnknownSessionAreEmpty(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := pruneOwned(t)
	for _, view := range []sessions.View{sessions.Model, sessions.All, sessions.Display} {
		if list, err := st.Messages(ctx, "never-created", view); err != nil || len(list) != 0 {
			t.Errorf("the %s view of an unknown session reads %v (%v)", view.Word(), list, err)
		}
	}
	if last, err := st.Watermark(ctx, "never-created"); err != nil || last != 0 {
		t.Errorf("an unknown session has the watermark %d (%v)", last, err)
	}
	if shown, err := st.Shown(ctx, "never-created"); err != nil || shown != 0 {
		t.Errorf("an unknown session shows %d messages (%v)", shown, err)
	}
	if _, err := st.Get(ctx, "never-created"); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("the record of an unknown session answered %v", err)
	}
}

// The window around a message keeps the roles asked for and the message itself, counts every shown row on each side, and its bookends are
// the first and last rows with text of those roles outside the window. Around reads what the user is shown (ruling 3.31a, the row of
// `Messages(Display)`, `Shown`, `Around`), so a rewound row is in no window and no bookend, where upstream's bookends read rows of every
// state. No roles keep every role, no bookends read none, and a message of another session reads an empty window (upstream
// test_read_anchored_view_role_filter_and_bookends)
func TestAroundKeepsTheRolesAndReadsTheBookends(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id := pruneOwned(t)
	other := ownedTestSession(t, st)
	var rows []*sessionsv1.Message
	for i := range 10 {
		text := "m" + string(rune('0'+i))
		var m *sessionsv1.Message
		switch i % 3 {
		case 0:
			m = plainMessage(sessionsv1.Role_ROLE_USER, text)
		case 1:
			m = plainMessage(sessionsv1.Role_ROLE_ASSISTANT, text)
		default:
			m = resultMessage("c"+string(rune('0'+i)), text)
		}
		switch i {
		case 1:
			m.Text, m.Media = "", []*sessionsv1.Media{{MimeType: "image/png", Data: []byte{1}}}
		case 8:
			m.Text = ""
		}
		rows = append(rows, m)
	}
	if err := st.Append(ctx, id, rows...); err != nil {
		t.Fatal(err)
	}
	withdrawRow(t, st, rows[9].GetId())
	dialogue := []sessionsv1.Role{sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT}
	around := func(session string, anchor, window, bookend int, keep []sessionsv1.Role) sessions.Window {
		t.Helper()
		got, err := st.Around(ctx, session, rows[anchor].GetId(), window, bookend, keep)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	ids := func(list ...int) []int64 {
		out := make([]int64, len(list))
		for i, n := range list {
			out[i] = rows[n].GetId()
		}
		return out
	}
	view := around(id, 5, 1, 2, dialogue)
	if got := rowIDList(view.Messages); !slices.Equal(got, ids(4, 5, 6)) || view.Before != 1 || view.After != 1 {
		t.Errorf("the window around m5 reads %v with %d before and %d after", got, view.Before, view.After)
	}
	if got := rowIDList(view.Start); !slices.Equal(got, ids(0, 3)) {
		t.Errorf("the bookends before the window are %v, want m0 and m3 without the media row", got)
	}
	if got := rowIDList(view.End); !slices.Equal(got, ids(7)) {
		t.Errorf("the bookends after the window are %v, want m7 alone, the empty and the rewound rows left out", got)
	}
	if got := rowIDList(around(id, 4, 1, 2, dialogue).Messages); !slices.Equal(got, ids(3, 4)) {
		t.Errorf("the window around m4 reads %v, want the tool row left out", got)
	}
	if got := rowIDList(around(id, 5, 1, 2, nil).End); !slices.Equal(got, ids(7)) {
		t.Errorf("without roles the bookends after the window are %v", got)
	}
	if got := around(id, 5, 1, 0, dialogue); len(got.Start) != 0 || len(got.End) != 0 {
		t.Errorf("no bookends read %v and %v", rowIDList(got.Start), rowIDList(got.End))
	}
	if got := around(other, 5, 5, 3, dialogue); len(got.Messages) != 0 || got.Before != 0 || got.After != 0 || len(got.Start) != 0 {
		t.Errorf("a message of another session reads the window %v", got)
	}
}

// A read hands out the caller's own copy: changing the text or a tool call of a row a read returned leaves the next read as stored, for
// the transcript read and for the replay read (upstream test_changing_a_read_row_changes_nothing_stored)
func TestReadsHandOutTheirOwnCopies(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id := pruneOwned(t, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "as stored", ToolCalls: messagesContractCalls(1, "n")})
	reads := map[string]func() ([]*sessionsv1.Message, error){
		"the transcript read": func() ([]*sessionsv1.Message, error) { return st.Messages(ctx, id, sessions.Model) },
		"the replay read":     func() ([]*sessionsv1.Message, error) { return st.Conversation(ctx, id, sessions.Model, false) },
	}
	for name, read := range reads {
		first, err := read()
		if err != nil || len(first) != 1 {
			t.Fatalf("%s answered %v, %v", name, first, err)
		}
		first[0].Text, first[0].ToolCalls[0].Name = "changed", "changed"
		again, err := read()
		if err != nil || len(again) != 1 || again[0].GetText() != "as stored" || again[0].GetToolCalls()[0].GetName() != "terminal" {
			t.Errorf("after a change to its answer %s reads %v (%v)", name, again, err)
		}
	}
}
