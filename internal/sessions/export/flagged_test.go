package export

import (
	"slices"
	"testing"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A refused message carries its notice into the exports, after the notices of what the scanner found, and a message with neither has none
func TestFlaggedCarriesTheRefusalNotice(t *testing.T) {
	if got := flagged(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "plain"}); len(got) != 0 {
		t.Fatalf("a message with nothing found and no refusal has the notices %q, want none", got)
	}
	refused := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Refused: "The provider refused this reply."}
	if got := flagged(refused); !slices.Equal(got, []string{"The provider refused this reply."}) {
		t.Fatalf("a refused message has the notices %q, want its refusal notice alone", got)
	}
	both := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Refused: "The provider refused this reply.",
		Injections: []*sessionsv1.Injection{{From: "a web page", Threats: []string{"hidden instructions"}, Did: "removed"}}}
	got := flagged(both)
	if len(got) != 2 || got[1] != "The provider refused this reply." || got[0] == "" || got[0] == got[1] {
		t.Fatalf("a refused message with a finding has the notices %q, want the finding first and the refusal last", got)
	}
}
