package engine

import (
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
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

// Verify that refused spots a refusal written with a straight or a curly apostrophe and passes summaries and refusals with
// section headings.
func TestRefusedReadsStraightAndCurlyApostrophes(t *testing.T) {
	for content, want := range map[string]bool{
		"I can't summarize this conversation.":               true,
		"I can’t summarize this conversation.":               true,
		"Sorry, but I won’t write a checkpoint for this.":    true,
		"I’m unable to summarize these turns.":               true,
		"We couldn’t produce the summary.":                   true,
		"Here is the summary you asked for.":                 false,
		"I can't help with that.":                            false,
		"I can’t summarize this.\n## Goal\nShip the release": false,
	} {
		if got := refused(content); got != want {
			t.Errorf("refused(%q) = %v, want %v", content, got, want)
		}
	}
}

// Verify that checkProvenance accepts the no-user snapshot and rejects a summary that names a user request when no user spoke.
func TestCheckProvenanceRejectsInventedUsers(t *testing.T) {
	clean := contexts.TaskHeading + "\n" + noUserTask + "\n\n## Goal\nKeep the scheduled job healthy."
	if err := checkProvenance(clean, false); err != nil {
		t.Errorf("checkProvenance(no-user snapshot) = %v, want nil", err)
	}
	for _, summary := range []string{
		contexts.TaskHeading + "\nDeploy the release.\n\n## Goal\nShip.",
		clean + "\nUser asked: deploy the release.",
	} {
		if checkProvenance(summary, false) == nil {
			t.Errorf("checkProvenance(%q) accepted a summary that names a user request", summary)
		}
	}
	if err := checkProvenance(contexts.TaskHeading+"\nUser asked: deploy.", true); err != nil {
		t.Errorf("checkProvenance with a user = %v, want nil", err)
	}
}

// Verify that groundTask replaces only the first task section with the latest user message and prepends a section to a summary without one.
func TestGroundTaskRestatesTheLatestUserMessage(t *testing.T) {
	messages := []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: "Fix the flaky test"},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Working on it."},
	}
	snapshot := "User asked (deterministic, from compacted turns): \"Fix the flaky test\"\n" + contexts.HistoricalOnly
	summary := contexts.TaskHeading + "\nUser wanted something else.\n\n## Goal\nShip."
	if got, want := groundTask("", summary, messages), contexts.TaskHeading+"\n"+snapshot+"\n\n## Goal\nShip."; got != want {
		t.Errorf("groundTask = %q, want %q", got, want)
	}
	if got, want := groundTask("", "## Goal\nShip.", messages), contexts.TaskHeading+"\n"+snapshot+"\n\n## Goal\nShip."; got != want {
		t.Errorf("groundTask without a task section = %q, want %q", got, want)
	}
}

// Verify that anchorIndex lists exact identifiers in pattern order with repeat counts, and that compactTurn and records clean turn text.
func TestAnchorIndexAndTurnCleanup(t *testing.T) {
	index := anchorIndex([]*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: "Review #1234 on fix/login-flow and src/app/main.py"},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Looked at #1234 again, see https://example.com/docs/page"},
	})
	if !strings.HasPrefix(index, "\n\n"+leanAnchorHead+"\n") {
		t.Fatalf("anchorIndex = %q, want the Anchor Index heading first", index)
	}
	for _, line := range []string{"PRs/issues: #1234(x2)", "files: src/app/main.py", "urls: https://example.com/docs/page"} {
		if !strings.Contains(index, "\n"+line+"\n") {
			t.Errorf("anchorIndex is missing the line %q: %q", line, index)
		}
	}
	if strings.Index(index, "PRs/issues:") > strings.Index(index, "urls:") {
		t.Errorf("anchorIndex lines are out of pattern order: %q", index)
	}
	if got := compactTurn("", "line one\n\n   line two"); got != "line one line two" {
		t.Errorf("compactTurn collapsed whitespace to %q", got)
	}
	read := records("", []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "look at MEDIA:/tmp/shot.png now"}})
	if len(read) != 1 || read[0] != "[USER]: look at [media attachment] now" {
		t.Errorf("records = %q, want the media mark replaced", read)
	}
}

// Verify that fallbackAnchors collects paths from tool arguments and results and keeps tool results that report a failure as blockers.
func TestFallbackAnchorsCollectsFilesAndBlockers(t *testing.T) {
	turns := []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "c1", Name: "terminal", Arguments: `{"path": "/srv/app/main.go"}`}}},
		{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "c1", Text: "build failed in /srv/app/util.go"},
		{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "c1", Text: "all checks passed"},
	}
	a := fallbackAnchors("", turns, func(name, _, content string) string { return name + ": " + content })
	if want := []string{"/srv/app/main.go", "/srv/app/util.go"}; strings.Join(a.files, ",") != strings.Join(want, ",") {
		t.Errorf("fallbackAnchors files = %q, want %q", a.files, want)
	}
	if len(a.blockers) != 1 || a.blockers[0] != "build failed in /srv/app/util.go" {
		t.Errorf("fallbackAnchors blockers = %q, want the failed build only", a.blockers)
	}
}

// Verify that the prompt sections follow whether the session has user turns and that the lean log section holds its heading and
// token budget.
func TestPromptSectionsAndLeanLog(t *testing.T) {
	if sectionsFor(true) != withUser || sectionsFor(false) != withoutUser || withUser == withoutUser {
		t.Error("sectionsFor does not pick the sections that match hasUser")
	}
	if !strings.Contains(withoutUser.task, noUserTask) {
		t.Errorf("the no-user task section does not quote %q", noUserTask)
	}
	lean := leanLogSection()
	if !strings.HasPrefix(lean, "\n\n"+leanLogHead+"\n") || !strings.Contains(lean, "Spend up to ~4000 tokens here.") {
		t.Errorf("leanLogSection = %q", lean)
	}
}
