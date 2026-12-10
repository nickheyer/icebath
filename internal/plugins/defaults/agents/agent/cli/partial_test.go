package cli

import (
	"testing"

	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
)

// The headless client reads a turn that ended on a reply cut at its output limit that could not be continued as unfinished and partial,
// neither completed nor failed, with the verdict the exit carries: truncated, or timeout for a stream that kept dropping mid tool call,
// either worth sending again; a reply that ended on its own completes (upstream partial_result)
func TestTheHeadlessClientReadsACutReplyAsUnfinished(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, exit, code string
		partial          bool
	}{
		{"a reply cut at its output limit", agentfailure.ExitTruncated, "truncated", true},
		{"a reply cut with words after the exit", agentfailure.ExitTruncated + "(the reply hit its output limit)", "truncated", true},
		{"a stream that kept dropping mid tool call", agentfailure.ExitCallDropped, "timeout", true},
		{"a reply that ended on its own", "text_response(finish_reason=stop)", "", false},
	} {
		r := &runner{exit: c.exit, reply: "The first half of the answer"}
		if r.partial() != c.partial || r.unfinished() != c.partial || r.completed() == c.partial || r.failed() {
			t.Errorf("%s: partial %v, unfinished %v, completed %v, failed %v", c.name, r.partial(), r.unfinished(), r.completed(), r.failed())
		}
		code, retryable, named := r.verdict()
		if c.code == "" {
			if named {
				t.Errorf("%s: the turn carries the verdict %s", c.name, code)
			}
			continue
		}
		if !named || code != c.code || !retryable {
			t.Errorf("%s: the verdict is %s, retryable %v (%v), want %s and retryable", c.name, code, retryable, named, c.code)
		}
	}
}
