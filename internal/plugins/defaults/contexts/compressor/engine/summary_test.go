package engine

import (
	"strings"
	"testing"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Sample leaked API key and OAuth callback URL used to verify strict summary redaction.
var (
	leakedKey = "sk-proj-" + strings.Repeat("a", 40)
	oauthURL  = "https://localhost/callback?code=opaque-code-123&access_token=opaque-token-456&state=keep"
)

// assertClean verifies that API keys and opaque OAuth parameters are masked while non-secret query parameters remain intact.
func assertClean(t *testing.T, what, text string) {
	t.Helper()
	for _, leaked := range []string{leakedKey, "sk-proj-", "code=opaque-code-123", "access_token=opaque-token-456"} {
		if strings.Contains(text, leaked) {
			t.Errorf("%s leaked %q: %s", what, leaked, text)
		}
	}
	for _, kept := range []string{"code=***", "access_token=***", "state=keep"} {
		if !strings.Contains(text, kept) {
			t.Errorf("%s missing %q: %s", what, kept, text)
		}
	}
}

// Verify that masked redacts secrets and URL credentials across empty and named profiles while preserving empty input.
func TestMaskedIsStrictForEveryProfile(t *testing.T) {
	for _, profile := range []string{"", "summary-profile"} {
		assertClean(t, "masked output for profile "+profile, masked(profile, "key "+leakedKey+" url "+oauthURL))
		if got := masked(profile, ""); got != "" {
			t.Errorf("masked empty string for profile %q = %q", profile, got)
		}
	}
}

// Verify that records redacts message bodies, tool arguments, and tool results.
func TestRecordsMaskContentAndToolArguments(t *testing.T) {
	turns := []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: "token " + leakedKey + " url " + oauthURL},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "terminal",
			Arguments: `{"command": "curl ` + oauthURL + `", "note": "` + leakedKey + `"}`}}},
		{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "call-1", Text: "got " + leakedKey + " from " + oauthURL},
	}
	read := records("", turns)
	if len(read) != len(turns) {
		t.Fatalf("records returned %d entries for %d turns: %q", len(read), len(turns), read)
	}
	assertClean(t, "records", strings.Join(read, "\n\n"))
	if !strings.Contains(read[1], "terminal(") || !strings.HasPrefix(read[2], "[TOOL RESULT call-1]: ") {
		t.Errorf("records lost tool call or result labels: %q", read)
	}
}

// Verify that staticSummary redacts secrets across compacted turns.
func TestStaticSummaryMasksTheTurns(t *testing.T) {
	c := &compressor{}
	turns := []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: "deploy with " + leakedKey + " via " + oauthURL},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "ran curl " + oauthURL},
	}
	summary := c.staticSummary("", turns, "test outage")
	assertClean(t, "staticSummary", summary)
	if !strings.Contains(summary, "User asked: ") || !strings.Contains(summary, "test outage") {
		t.Errorf("staticSummary missing task or failure reason: %s", summary)
	}
}

// Verify that deriveFocus redacts secrets from recent user messages.
func TestDerivedFocusIsMasked(t *testing.T) {
	focus := deriveFocus("", []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "older assistant turn"},
		{Role: sessionsv1.Role_ROLE_USER, Text: "focus has " + leakedKey + " and " + oauthURL},
	})
	if focus == "" {
		t.Fatal("deriveFocus returned empty string")
	}
	assertClean(t, "deriveFocus", focus)
}

// Verify that memorySection redacts secrets before wrapping memory context as JSON.
func TestMemorySectionIsMasked(t *testing.T) {
	section := memorySection("", "remembered "+leakedKey+" at "+oauthURL)
	if !strings.Contains(section, "<memory-provider-context>") {
		t.Fatalf("memorySection = %q", section)
	}
	assertClean(t, "memorySection", section)
	if got := memorySection("", "   "); got != "" {
		t.Errorf("whitespace memorySection = %q, want empty", got)
	}
}
