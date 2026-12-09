package app

import (
	"slices"
	"strings"
	"testing"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// drawnInsights returns the lines the insights page draws for the answer at a width of 110, as plain words in lower case
func drawnInsights(found *sessionsv1.InsightsResponse) []string {
	lines := (&insightsPage{}).body(found, 110, theme.Plain())
	for i, line := range lines {
		lines[i] = strings.ToLower(colors.ReplaceAllString(line, ""))
	}
	return lines
}

// The page states the messages stored beside those shown when more are stored, and lists the tool results stored under a column of
// results, noting the newest sessions they were read from when fewer were read than counted. Neither shows when nothing more is stored
func TestInsightsPageStatesWhatIsStored(t *testing.T) {
	found := &sessionsv1.InsightsResponse{Days: 30, Sessions: 400, ActiveDays: 1, Messages: 2, UserMessages: 1, AssistantMessages: 1,
		SkillsRead: 400, ToolsRead: 300, StoredMessages: 5, StoredUserMessages: 2, StoredAssistantMessages: 3,
		ToolResults: []*sessionsv1.Tally{{Name: "terminal", Count: 2, Share: 100}}}
	lines := drawnInsights(found)
	text := strings.Join(lines, "\n")
	if !strings.Contains(text, "stored: 5 messages, 2 user, 3 assistant, 0 tool results, with those rewound and hidden") ||
		strings.Contains(text, "sampled from newest") {
		t.Fatalf("the page lacks the stored messages, or says they were sampled when every session was read:\n%s", text)
	}
	at := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "tool results stored") })
	if at < 0 || at+1 >= len(lines) || !strings.Contains(lines[at+1], "results") || strings.Contains(lines[at+1], "calls") ||
		!strings.Contains(text, "terminal") || !strings.Contains(text, "sampled from the newest 300 sessions.") {
		t.Fatalf("the page lacks the tool results stored under a column of results, with the sessions they were read from:\n%s", text)
	}
	found.StoredMessages, found.ToolResults = 2, nil
	if text := strings.Join(drawnInsights(found), "\n"); strings.Contains(text, "stored") {
		t.Fatalf("the page states what is stored when every message is shown and no tool result is stored:\n%s", text)
	}
}
