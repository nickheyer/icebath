package app

import (
	"testing"

	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// A stream of text and reasoning does not show a guessed token count beside the working indicator.
func TestWorkingStatusDoesNotShowGuessedTokens(t *testing.T) {
	c := &chat{desk: &desk{}, log: transcript{busy: true}, outcome: "finishing"}
	c.worked(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Delta{Delta: &agentv1.Delta{
		Text: "A response being written", Reasoning: "The model's hidden output",
	}}}, false, true, false)
	if got := c.status(); got != "working · finishing" {
		t.Errorf("working status after streamed output = %q, want the status without a token estimate", got)
	}
}
