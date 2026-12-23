package slash

import (
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions/insights"
)

// Verify that reported includes stored message and tool result breakdowns only when stored exceeds shown.
func TestReportedStatesWhatIsStored(t *testing.T) {
	text := reported(insights.Report{Days: 1, Sessions: 1, Roles: insights.Roles{User: 1, Assistant: 1}, StoredMessages: 3,
		Stored: insights.Roles{User: 1, Assistant: 2}, Results: []insights.Tally{{Name: "terminal", Count: 2, Share: 100}},
		Hours: make([]int64, 24), Weekdays: make([]int64, 7)})
	for _, want := range []string{"**Stored messages:** 3 (user 1, assistant 2, tool results 0), including rewound and hidden",
		"**Tool results stored:**", "- terminal: 2 results (100.0%)"} {
		if !strings.Contains(text, want) {
			t.Fatalf("output missing %q:\n%s", want, text)
		}
	}
	if text := reported(insights.Report{Days: 1, Sessions: 1, Roles: insights.Roles{User: 1}, StoredMessages: 1, Hours: make([]int64, 24),
		Weekdays: make([]int64, 7)}); strings.Contains(text, "Stored") {
		t.Fatalf("output included Stored when all messages are visible:\n%s", text)
	}
}
