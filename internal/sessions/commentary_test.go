package sessions_test

import (
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Notes come out of the reasoning only as whole lines, the longest first, every occurrence of each, and what stood around a note is joined
// in its own line style: a text inside a line stays, and the reasoning between notes stays
func TestNotesLeaveTheReasoningByWholeLines(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		reasoning string
		notes     []string
		want      string
	}{
		{"a note inside a line", "Summary mentioning Same phrase as an incidental substring.", []string{"Same phrase"},
			"Summary mentioning Same phrase as an incidental substring."},
		{"a note between blank lines", "Before.\n\nSame phrase\n\nAfter.", []string{"Same phrase"}, "Before.\n\nAfter."},
		{"a note between line breaks", "Private before.\nPublic update.\nPrivate after.", []string{"Public update."},
			"Private before.\nPrivate after."},
		{"a note said twice", "Private before.\n\nPublic update.\n\nPrivate after.\n\nPublic update.", []string{"Public update."},
			"Private before.\n\nPrivate after."},
		{"notes that overlap, the longest first", "Private.\n\nStart\nTail public", []string{"Start", "Start\nTail public"}, "Private."},
		{"a note that starts the reasoning", "Checking.\n\nPrivate.", []string{"Checking."}, "Private."},
		{"a note that ends it", "Private.\nChecking.", []string{"Checking."}, "Private."},
		{"the reasoning all notes", "Checking.\n\nLooking.", []string{"Looking.", "Checking."}, ""},
		{"a note that runs into the next line", "Checking.more\nPrivate.", []string{"Checking."}, "Checking.more\nPrivate."},
		{"empty and repeated notes", "Private.\n\nChecking.", []string{"", "Checking.", "Checking.", ""}, "Private."},
		{"no notes", "Private.", nil, "Private."},
	}
	for _, c := range cases {
		given := slices.Clone(c.notes)
		if got := sessions.Without(c.reasoning, c.notes); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
		if !slices.Equal(given, c.notes) {
			t.Errorf("%s: the notes given were changed to %v", c.name, c.notes)
		}
	}
}

// A reader is shown a copy of an agent message: with the switch on, the notes apart as visible shows them and the reasoning without them,
// emptied when nothing else is left of it; with it off, no note apart and the notes left in the reasoning. A text that holds a note as a
// whole line beside more is shown as visible shows it, and a note it starts with shows in it alone; a note only inside a line of the text
// leaves the text as it is. The stored message is never changed, any other message comes back itself, and a copy projected again stays
func TestTheShownCopyOfAnAgentMessage(t *testing.T) {
	t.Parallel()
	visible := func(text string) string {
		if strings.Contains(text, "secret") {
			return ""
		}
		return strings.ReplaceAll(text, "<think>hidden</think>", "")
	}
	agent := func(text, reasoning string, notes ...string) *sessionsv1.Message {
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text, Reasoning: reasoning, Commentary: notes}
	}
	cases := []struct {
		name           string
		m              *sessionsv1.Message
		enabled        bool
		notes          []string
		shownReasoning string
		reasoning      string
		shown          string
	}{
		{"notes apart from the reasoning", agent("Final answer.", "Private.\n\nChecking.", "Checking."), true, []string{"Checking."},
			"Private.", "Private.\n\nChecking.", ""},
		{"reasoning that is only notes", agent("Final answer.", "Checking.", "Checking."), true, []string{"Checking."}, "", "", ""},
		{"a note visible shows nothing of", agent("Final answer.", "Private.\n\nA secret path.", "A secret path."), true, nil, "Private.",
			"Private.\n\nA secret path.", ""},
		{"the switch off", agent("Final answer.", "Private.\n\nChecking.", "Checking."), false, nil, "Private.", "Private.\n\nChecking.", ""},
		{"notes that are only blanks", agent("Final answer.", "Private.", "  ", ""), true, nil, "", "Private.", ""},
		{"a text that starts with a note", agent("Checking. <think>hidden</think>\n\nFinal answer.", "Private.",
			"Checking. <think>hidden</think>"), true, nil, "Private.", "Private.", "Checking. \n\nFinal answer."},
		{"a text that ends with a note", agent("Final answer.\n\nChecking.", "Private.", "Checking."), true, []string{"Checking."}, "Private.",
			"Private.", "Final answer.\n\nChecking."},
		{"a note only inside a line of the text", agent("Checking. The answer is 42.", "Private.", "Checking."), true,
			[]string{"Checking."}, "Private.", "Private.", ""},
		{"a text that starts with a note, the switch off", agent("Checking.\n\nFinal answer.", "Private.", "Checking."), false, nil,
			"Private.", "Private.", "Checking.\n\nFinal answer."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			stored := proto.Clone(c.m).(*sessionsv1.Message)
			got := sessions.Project(c.m, c.enabled, visible)
			if !proto.Equal(c.m, stored) {
				t.Fatalf("the stored message was changed to %v", c.m)
			}
			if got == c.m {
				t.Fatal("the message itself was handed out")
			}
			if !slices.Equal(got.GetCommentary(), c.notes) || got.GetShownReasoning() != c.shownReasoning || got.GetReasoning() != c.reasoning ||
				got.GetShown() != c.shown || got.GetText() != c.m.GetText() {
				t.Errorf("shown as notes %q, reasoning %q over %q, text %q", got.GetCommentary(), got.GetShownReasoning(), got.GetReasoning(),
					got.GetShown())
			}
			again := sessions.Project(got, c.enabled, visible)
			if !proto.Equal(again, got) {
				t.Errorf("the copy projected again became %v", again)
			}
		})
	}
	for name, m := range map[string]*sessionsv1.Message{
		"a message of the user": {Role: sessionsv1.Role_ROLE_USER, Text: "Checking.", Commentary: []string{"Checking."}},
		"a hidden reply":        {Role: sessionsv1.Role_ROLE_ASSISTANT, Display: "hidden", Reasoning: "Checking.", Commentary: []string{"Checking."}},
		"a reply with no notes": {Role: sessionsv1.Role_ROLE_ASSISTANT, Reasoning: "Private."},
	} {
		if got := sessions.Project(m, true, visible); got != m {
			t.Errorf("%s was copied", name)
		}
	}
	shown := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Reasoning: "Private.\n\nChecking.\n\nMore.",
		ShownReasoning: "Private.\n\nChecking.", Commentary: []string{"Checking."}}
	if got := sessions.Project(shown, true, visible); got.GetShownReasoning() != "Private." || got.GetReasoning() != shown.GetReasoning() {
		t.Errorf("the reasoning already shown was not the one projected: %q over %q", got.GetShownReasoning(), got.GetReasoning())
	}
}
