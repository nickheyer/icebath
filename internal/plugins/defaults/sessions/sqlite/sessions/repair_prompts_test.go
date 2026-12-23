package sessions

import (
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// toolGuidance is the guidance expected in the prompt of any session offered tool-a.
const toolGuidance = "Use tool-a with care."

// guidedBy returns toolGuidance for tool lists offering tool-a.
func guidedBy(tools []string) []string {
	if slices.Contains(tools, "tool-a") {
		return []string{toolGuidance}
	}
	return nil
}

// promptedSession creates a session in st that st runs, saving a prompt without the guidance for the tool-a it offers.
func promptedSession(t *testing.T, st *store) string {
	t.Helper()
	id := madeSession(t, st)
	if err := st.Own(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSystemPrompt(t.Context(), id, "You are a helper.", []string{"tool-a"}); err != nil {
		t.Fatal(err)
	}
	return id
}

// A profile-wide apply clears the damaged prompts of sessions this process may write, and lists one another live process runs in held
// with the refusal, leaving its prompt in place, while findings keep the reason each was found.
func TestRepairPromptsHoldsASessionAnotherProcessRuns(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	other, _ := openTestStore(t, dir)
	mine, theirs := promptedSession(t, st), promptedSession(t, other)
	out, err := st.RepairPrompts(ctx, &sessionsv1.RepairPromptsRequest{Profile: "default", Apply: true}, guidedBy)
	if err != nil {
		t.Fatal(err)
	}
	want := "Missing guidance for configured tools: " + toolGuidance
	if len(out.GetFindings()) != 2 || out.GetFindings()[0].GetReason() != want || out.GetFindings()[1].GetReason() != want {
		t.Fatalf("findings = %v, want both sessions with %q", out.GetFindings(), want)
	}
	if !slices.Equal(out.GetCleared(), []string{mine}) {
		t.Fatalf("cleared = %v, want [%s]", out.GetCleared(), mine)
	}
	// The refusal names the other process as the server when its registration is found, and as another process otherwise.
	refusals := []string{(&sessions.Elsewhere{Session: theirs, Owner: running.Process{Purpose: running.AsServer}}).Error(),
		(&sessions.Elsewhere{Session: theirs}).Error()}
	held := out.GetHeld()
	if len(held) != 1 || held[0].GetId() != theirs || !slices.Contains(refusals, held[0].GetReason()) || held[0].GetPromptChars() == 0 {
		t.Fatalf("held = %v, want %s with one of %q", held, theirs, refusals)
	}
	if kept, err := st.SystemPrompt(ctx, theirs); err != nil || kept != "You are a helper." {
		t.Fatalf("prompt of the held session = %q, %v, want it kept", kept, err)
	}
	if cleared, err := st.SystemPrompt(ctx, mine); err != nil || cleared != "" {
		t.Fatalf("prompt of the cleared session = %q, %v, want it cleared", cleared, err)
	}
}

// A named session is listed with what the check found in it, never the way it was named, and is cleared whatever the check finds.
func TestRepairPromptsNamesWhatTheCheckFoundInANamedSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	damaged, whole := promptedSession(t, st), promptedSession(t, st)
	if err := st.SetSystemPrompt(ctx, whole, "You are a helper. "+toolGuidance, []string{"tool-a"}); err != nil {
		t.Fatal(err)
	}
	reasons := map[string]string{damaged: "Missing guidance for configured tools: " + toolGuidance, whole: "No missing tool guidance was found"}
	for id, want := range reasons {
		out, err := st.RepairPrompts(ctx, &sessionsv1.RepairPromptsRequest{SessionId: id, Apply: true}, guidedBy)
		if err != nil {
			t.Fatal(err)
		}
		if len(out.GetFindings()) != 1 || out.GetFindings()[0].GetReason() != want || !slices.Equal(out.GetCleared(), []string{id}) {
			t.Fatalf("repair of %s = %v, want the reason %q and the session cleared", id, out, want)
		}
	}
}
