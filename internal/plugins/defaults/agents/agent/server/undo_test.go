package server

import "testing"

// TestUndoSaysWhyBeforeItAsks verifies the reasons /undo gives before it asks for its confirmation: nothing sent yet, and fewer
// messages sent than it was asked to undo, and that it gives none when there are enough.
func TestUndoSaysWhyBeforeItAsks(t *testing.T) {
	for _, c := range []struct {
		sent, count int
		want        string
	}{
		{0, 1, "You haven't sent a message in this session yet, so there is nothing to undo."},
		{1, 2, "This session only has 1 message to undo."},
		{3, 5, "This session only has 3 messages to undo."},
		{2, 2, ""},
		{3, 1, ""},
	} {
		got := ""
		if err := undoable(c.sent, c.count); err != nil {
			got = err.Error()
		}
		if got != c.want {
			t.Errorf("undoable(%d, %d) = %q, want %q", c.sent, c.count, got, c.want)
		}
	}
}
