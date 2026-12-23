package export

import (
	"slices"
	"testing"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Verify that flagged appends the refusal notice after injection warnings, and returns nil when neither is present.
func TestFlaggedCarriesTheRefusalNotice(t *testing.T) {
	if got := flagged(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "plain"}); len(got) != 0 {
		t.Fatalf("plain message notices = %q, want empty", got)
	}
	refused := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Refused: "The provider refused this reply."}
	if got := flagged(refused); !slices.Equal(got, []string{"The provider refused this reply."}) {
		t.Fatalf("refused message notices = %q, want refusal notice only", got)
	}
	both := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Refused: "The provider refused this reply.",
		Injections: []*sessionsv1.Injection{{From: "a web page", Threats: []string{"hidden instructions"}, Did: "removed"}}}
	got := flagged(both)
	if len(got) != 2 || got[1] != "The provider refused this reply." || got[0] == "" || got[0] == got[1] {
		t.Fatalf("refused message with injection = %q, want injection warning first and refusal last", got)
	}
}
