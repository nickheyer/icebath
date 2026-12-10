package cli

import (
	"testing"

	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
)

// TestTheHeadlessClientReadsACutReplyAsUnfinished verifies that truncated or stream-dropped turns are reported as partial/unfinished with retryable verdicts.
func TestTheHeadlessClientReadsACutReplyAsUnfinished(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, exit, code string
		partial          bool
	}{
		{"output limit truncation", agentfailure.ExitTruncated, "truncated", true},
		{"output limit truncation with suffix", agentfailure.ExitTruncated + "(the reply hit its output limit)", "truncated", true},
		{"stream dropped mid tool call", agentfailure.ExitCallDropped, "timeout", true},
		{"completed reply", "text_response(finish_reason=stop)", "", false},
	} {
		r := &runner{exit: c.exit, reply: "The first half of the answer"}
		if r.partial() != c.partial || r.unfinished() != c.partial || r.completed() == c.partial || r.failed() {
			t.Errorf("%s: partial=%v unfinished=%v completed=%v failed=%v", c.name, r.partial(), r.unfinished(), r.completed(), r.failed())
		}
		code, retryable, named := r.verdict()
		if c.code == "" {
			if named {
				t.Errorf("%s: got verdict %s, want empty", c.name, code)
			}
			continue
		}
		if !named || code != c.code || !retryable {
			t.Errorf("%s: verdict() = (%s, %v, %v), want (%s, true, true)", c.name, code, retryable, named, c.code)
		}
	}
}
