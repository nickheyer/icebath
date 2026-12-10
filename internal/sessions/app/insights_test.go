package app

import (
	"slices"
	"strings"
	"testing"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// drawnInsights renders insightsPage lines at width 110 in lowercase with ANSI color codes stripped.
func drawnInsights(found *sessionsv1.InsightsResponse) []string {
	lines := (&insightsPage{}).body(found, 110, theme.Plain())
	for i, line := range lines {
		lines[i] = strings.ToLower(colors.ReplaceAllString(line, ""))
	}
	return lines
}

// TestInsightsPageStatesWhatIsStored verifies stored-message breakdown, tool result tallies, and sampling notices.
func TestInsightsPageStatesWhatIsStored(t *testing.T) {
	found := &sessionsv1.InsightsResponse{Days: 30, Sessions: 400, ActiveDays: 1, Messages: 2, UserMessages: 1, AssistantMessages: 1,
		SkillsRead: 400, ToolsRead: 300, StoredMessages: 5, StoredUserMessages: 2, StoredAssistantMessages: 3,
		ToolResults: []*sessionsv1.Tally{{Name: "terminal", Count: 2, Share: 100}}}
	lines := drawnInsights(found)
	text := strings.Join(lines, "\n")
	if !strings.Contains(text, "stored: 5 messages, 2 user, 3 assistant, 0 tool results, including rewound and hidden") ||
		strings.Contains(text, "sampled from newest") {
		t.Fatalf("missing stored message breakdown or unexpected sampling notice:\n%s", text)
	}
	at := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "stored tool results") })
	if at < 0 || at+1 >= len(lines) || !strings.Contains(lines[at+1], "results") || strings.Contains(lines[at+1], "calls") ||
		!strings.Contains(text, "terminal") || !strings.Contains(text, "sampled from the newest 300 sessions.") {
		t.Fatalf("missing stored tool results table or sampling notice:\n%s", text)
	}
	found.StoredMessages, found.ToolResults = 2, nil
	if text := strings.Join(drawnInsights(found), "\n"); strings.Contains(text, "stored") {
		t.Fatalf("unexpected stored line when all messages are visible and no tool results exist:\n%s", text)
	}
}
