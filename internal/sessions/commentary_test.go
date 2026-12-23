package sessions_test

import (
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestNotesLeaveTheReasoningByWholeLines verifies Without removes full-line commentary while preserving inline substrings and line spacing.
func TestNotesLeaveTheReasoningByWholeLines(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		reasoning string
		notes     []string
		want      string
	}{
		{"inline substring", "Summary mentioning Same phrase as an incidental substring.", []string{"Same phrase"},
			"Summary mentioning Same phrase as an incidental substring."},
		{"between blank lines", "Before.\n\nSame phrase\n\nAfter.", []string{"Same phrase"}, "Before.\n\nAfter."},
		{"between single line breaks", "Private before.\nPublic update.\nPrivate after.", []string{"Public update."},
			"Private before.\nPrivate after."},
		{"repeated commentary", "Private before.\n\nPublic update.\n\nPrivate after.\n\nPublic update.", []string{"Public update."},
			"Private before.\n\nPrivate after."},
		{"overlapping longest first", "Private.\n\nStart\nTail public", []string{"Start", "Start\nTail public"}, "Private."},
		{"leading commentary", "Checking.\n\nPrivate.", []string{"Checking."}, "Private."},
		{"trailing commentary", "Private.\nChecking.", []string{"Checking."}, "Private."},
		{"only commentary", "Checking.\n\nLooking.", []string{"Looking.", "Checking."}, ""},
		{"partial line match", "Checking.more\nPrivate.", []string{"Checking."}, "Checking.more\nPrivate."},
		{"empty and duplicate commentary", "Private.\n\nChecking.", []string{"", "Checking.", "Checking.", ""}, "Private."},
		{"no commentary", "Private.", nil, "Private."},
	}
	for _, c := range cases {
		given := slices.Clone(c.notes)
		if got := sessions.Without(c.reasoning, c.notes); got != c.want {
			t.Errorf("%s: Without = %q, want %q", c.name, got, c.want)
		}
		if !slices.Equal(given, c.notes) {
			t.Errorf("%s: input notes mutated to %v", c.name, c.notes)
		}
	}
}

// TestTheShownCopyOfAnAgentMessage verifies Project extracts commentary and updates ShownReasoning/Shown without mutating input.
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
		{"commentary extracted from reasoning", agent("Final answer.", "Private.\n\nChecking.", "Checking."), true, []string{"Checking."},
			"Private.", "Private.\n\nChecking.", ""},
		{"reasoning containing only commentary", agent("Final answer.", "Checking.", "Checking."), true, []string{"Checking."}, "", "", ""},
		{"commentary filtered by visible", agent("Final answer.", "Private.\n\nA secret path.", "A secret path."), true, nil, "Private.",
			"Private.\n\nA secret path.", ""},
		{"commentary disabled", agent("Final answer.", "Private.\n\nChecking.", "Checking."), false, nil, "Private.", "Private.\n\nChecking.", ""},
		{"blank commentary entries", agent("Final answer.", "Private.", "  ", ""), true, nil, "", "Private.", ""},
		{"text starting with commentary", agent("Checking. <think>hidden</think>\n\nFinal answer.", "Private.",
			"Checking. <think>hidden</think>"), true, nil, "Private.", "Private.", "Checking. \n\nFinal answer."},
		{"text ending with commentary", agent("Final answer.\n\nChecking.", "Private.", "Checking."), true, []string{"Checking."}, "Private.",
			"Private.", "Final answer.\n\nChecking."},
		{"inline commentary substring in text", agent("Checking. The answer is 42.", "Private.", "Checking."), true,
			[]string{"Checking."}, "Private.", "Private.", ""},
		{"text starting with commentary when disabled", agent("Checking.\n\nFinal answer.", "Private.", "Checking."), false, nil,
			"Private.", "Private.", "Checking.\n\nFinal answer."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			stored := proto.Clone(c.m).(*sessionsv1.Message)
			got := sessions.Project(c.m, c.enabled, visible)
			if !proto.Equal(c.m, stored) {
				t.Fatalf("input message mutated to %v", c.m)
			}
			if got == c.m {
				t.Fatal("Project returned input pointer instead of a copy")
			}
			if !slices.Equal(got.GetCommentary(), c.notes) || got.GetShownReasoning() != c.shownReasoning || got.GetReasoning() != c.reasoning ||
				got.GetShown() != c.shown || got.GetText() != c.m.GetText() {
				t.Errorf("got commentary=%q shownReasoning=%q reasoning=%q shown=%q", got.GetCommentary(), got.GetShownReasoning(), got.GetReasoning(),
					got.GetShown())
			}
			again := sessions.Project(got, c.enabled, visible)
			if !proto.Equal(again, got) {
				t.Errorf("second Project call changed output to %v", again)
			}
		})
	}
	for name, m := range map[string]*sessionsv1.Message{
		"user message":                 {Role: sessionsv1.Role_ROLE_USER, Text: "Checking.", Commentary: []string{"Checking."}},
		"hidden assistant message":     {Role: sessionsv1.Role_ROLE_ASSISTANT, Display: "hidden", Reasoning: "Checking.", Commentary: []string{"Checking."}},
		"assistant without commentary": {Role: sessionsv1.Role_ROLE_ASSISTANT, Reasoning: "Private."},
	} {
		if got := sessions.Project(m, true, visible); got != m {
			t.Errorf("%s should be returned unchanged without copying", name)
		}
	}
	shown := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Reasoning: "Private.\n\nChecking.\n\nMore.",
		ShownReasoning: "Private.\n\nChecking.", Commentary: []string{"Checking."}}
	if got := sessions.Project(shown, true, visible); got.GetShownReasoning() != "Private." || got.GetReasoning() != shown.GetReasoning() {
		t.Errorf("existing ShownReasoning not preserved for projection: got %q over %q", got.GetShownReasoning(), got.GetReasoning())
	}
}
