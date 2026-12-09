package slash

import (
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
)

// The gateway text states the messages stored beside those shown when more are stored, and the tool results stored by tool. Each report
// holds the hours and weekdays Aggregate gives every report, which the busiest line reads
func TestReportedStatesWhatIsStored(t *testing.T) {
	text := reported(insights.Report{Days: 1, Sessions: 1, Roles: insights.Roles{User: 1, Assistant: 1}, StoredMessages: 3,
		Stored: insights.Roles{User: 1, Assistant: 2}, Results: []insights.Tally{{Name: "terminal", Count: 2, Share: 100}},
		Hours: make([]int64, 24), Weekdays: make([]int64, 7)})
	for _, want := range []string{"**Stored messages:** 3 (user 1, assistant 2, tool results 0), with those rewound and hidden",
		"**Tool results stored:**", "- terminal: 2 results (100.0%)"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the text lacks %q:\n%s", want, text)
		}
	}
	if text := reported(insights.Report{Days: 1, Sessions: 1, Roles: insights.Roles{User: 1}, StoredMessages: 1, Hours: make([]int64, 24),
		Weekdays: make([]int64, 7)}); strings.Contains(text, "Stored") {
		t.Fatalf("the text states stored messages when every one is shown:\n%s", text)
	}
}
