package sessions

import (
	"errors"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Verify reads on an unknown session return empty results without error, while Get returns ErrNotFound.
func TestReadsOfAnUnknownSessionAreEmpty(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := pruneOwned(t)
	for _, view := range []sessions.View{sessions.Model, sessions.All, sessions.Display} {
		if list, err := st.Messages(ctx, "never-created", view); err != nil || len(list) != 0 {
			t.Errorf("%s view on unknown session = %v (%v)", view.Word(), list, err)
		}
	}
	if last, err := st.Watermark(ctx, "never-created"); err != nil || last != 0 {
		t.Errorf("unknown session watermark = %d (%v)", last, err)
	}
	if shown, err := st.Shown(ctx, "never-created"); err != nil || shown != 0 {
		t.Errorf("unknown session shown count = %d (%v)", shown, err)
	}
	if _, err := st.Get(ctx, "never-created"); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("unknown session Get error = %v, want ErrNotFound", err)
	}
}

// Verify Around filters messages by role while counting all displayable neighbors and populating non-empty bookends.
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
		t.Errorf("window around m5 = %v (before=%d, after=%d)", got, view.Before, view.After)
	}
	if got := rowIDList(view.Start); !slices.Equal(got, ids(0, 3)) {
		t.Errorf("Start bookends = %v, want m0 and m3 (excluding media row)", got)
	}
	if got := rowIDList(view.End); !slices.Equal(got, ids(7)) {
		t.Errorf("End bookends = %v, want m7 (excluding empty and rewound rows)", got)
	}
	if got := rowIDList(around(id, 4, 1, 2, dialogue).Messages); !slices.Equal(got, ids(3, 4)) {
		t.Errorf("window around m4 = %v, want tool row excluded", got)
	}
	if got := rowIDList(around(id, 5, 1, 2, nil).End); !slices.Equal(got, ids(7)) {
		t.Errorf("End bookends without role filter = %v", got)
	}
	if got := around(id, 5, 1, 0, dialogue); len(got.Start) != 0 || len(got.End) != 0 {
		t.Errorf("bookends with count=0 = %v, %v", rowIDList(got.Start), rowIDList(got.End))
	}
	if got := around(other, 5, 5, 3, dialogue); len(got.Messages) != 0 || got.Before != 0 || got.After != 0 || len(got.Start) != 0 {
		t.Errorf("cross-session Around = %v", got)
	}
}

// Verify mutating messages returned by Messages or Conversation does not affect stored rows.
func TestReadsHandOutTheirOwnCopies(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id := pruneOwned(t, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "as stored", ToolCalls: messagesContractCalls(1, "n")})
	reads := map[string]func() ([]*sessionsv1.Message, error){
		"Messages":     func() ([]*sessionsv1.Message, error) { return st.Messages(ctx, id, sessions.Model) },
		"Conversation": func() ([]*sessionsv1.Message, error) { return st.Conversation(ctx, id, sessions.Model, false) },
	}
	for name, read := range reads {
		first, err := read()
		if err != nil || len(first) != 1 {
			t.Fatalf("%s returned %v, %v", name, first, err)
		}
		first[0].Text, first[0].ToolCalls[0].Name = "changed", "changed"
		again, err := read()
		if err != nil || len(again) != 1 || again[0].GetText() != "as stored" || again[0].GetToolCalls()[0].GetName() != "terminal" {
			t.Errorf("%s after caller mutation = %v (%v)", name, again, err)
		}
	}
}
