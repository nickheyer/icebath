package engine

import (
	"strings"
	"testing"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A key, and the address of an OAuth callback whose code and token are opaque, which only the strict scrub of what a summary carries masks
// (upstream tests/agent/test_compaction_redaction_boundaries.py)
var (
	leakedKey = "sk-proj-" + strings.Repeat("a", 40)
	oauthURL  = "https://localhost/callback?code=opaque-code-123&access_token=opaque-token-456&state=keep"
)

// Fails unless the text has the key and the opaque values of the address masked and the rest of the address kept (upstream _assert_clean)
func assertClean(t *testing.T, what, text string) {
	t.Helper()
	for _, leaked := range []string{leakedKey, "sk-proj-", "code=opaque-code-123", "access_token=opaque-token-456"} {
		if strings.Contains(text, leaked) {
			t.Errorf("%s carries %q: %s", what, leaked, text)
		}
	}
	for _, kept := range []string{"code=***", "access_token=***", "state=keep"} {
		if !strings.Contains(text, kept) {
			t.Errorf("%s lacks %q: %s", what, kept, text)
		}
	}
}

// What a summary carries is masked strictly for every profile, the credentials of addresses included, and empty text stays empty
func TestMaskedIsStrictForEveryProfile(t *testing.T) {
	for _, profile := range []string{"", "summary-profile"} {
		assertClean(t, "the masked text of profile "+profile, masked(profile, "key "+leakedKey+" url "+oauthURL))
		if got := masked(profile, ""); got != "" {
			t.Errorf("empty text of profile %q was masked to %q", profile, got)
		}
	}
}

// The records the summariser reads have the text of each message, the arguments of each tool call and each tool result masked (upstream
// test_serializer_input_redacts_content_and_tool_args)
func TestRecordsMaskContentAndToolArguments(t *testing.T) {
	turns := []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: "token " + leakedKey + " url " + oauthURL},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "terminal",
			Arguments: `{"command": "curl ` + oauthURL + `", "note": "` + leakedKey + `"}`}}},
		{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "call-1", Text: "got " + leakedKey + " from " + oauthURL},
	}
	read := records("", turns)
	if len(read) != len(turns) {
		t.Fatalf("the summariser reads %d records of %d messages: %q", len(read), len(turns), read)
	}
	assertClean(t, "the records", strings.Join(read, "\n\n"))
	if !strings.Contains(read[1], "terminal(") || !strings.HasPrefix(read[2], "[TOOL RESULT call-1]: ") {
		t.Errorf("the records lost the call or the result they name: %q", read)
	}
}

// The summary built without the summariser has the turns it tells of masked (upstream test_fallback_summary_redacts_secrets)
func TestStaticSummaryMasksTheTurns(t *testing.T) {
	c := &compressor{}
	turns := []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: "deploy with " + leakedKey + " via " + oauthURL},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "ran curl " + oauthURL},
	}
	summary := c.staticSummary("", turns, "test outage")
	assertClean(t, "the summary built without the summariser", summary)
	if !strings.Contains(summary, "User asked: ") || !strings.Contains(summary, "test outage") {
		t.Errorf("the summary lost the ask or the reason: %s", summary)
	}
}

// The focus a summary derives from the user's newest messages is masked (upstream test_auto_focus_topic_redacted)
func TestDerivedFocusIsMasked(t *testing.T) {
	focus := deriveFocus("", []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "older assistant turn"},
		{Role: sessionsv1.Role_ROLE_USER, Text: "focus has " + leakedKey + " and " + oauthURL},
	})
	if focus == "" {
		t.Fatal("no focus was derived from the user's message")
	}
	assertClean(t, "the derived focus", focus)
}

// What a memory provider hands the summariser is masked before it is quoted as data
func TestMemorySectionIsMasked(t *testing.T) {
	section := memorySection("", "remembered "+leakedKey+" at "+oauthURL)
	if !strings.Contains(section, "<memory-provider-context>") {
		t.Fatalf("the memory section is %q", section)
	}
	assertClean(t, "the memory section", section)
	if got := memorySection("", "   "); got != "" {
		t.Errorf("blank memory gave the section %q", got)
	}
}
