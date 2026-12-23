package slash

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/slash"
)

// Handles /rewind: lists the messages, says what one holds, takes it back with everything after it and sends new text in its place, or
// starts a branch of the session before it and asks the caller's client to open the branch.
func (c commands) rewind(ctx context.Context, call *slash.Call) (string, error) {
	said, branch, err := c.agent.Rewind(ctx, call.SessionID, call.Argument)
	if err == nil && branch != "" {
		call.Open(slash.OpenView("resume").WithArgument(branch))
	}
	return said, err
}

// Handles /history: lists the messages the person sent in the session.
func (c commands) history(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.History(ctx, call.SessionID)
}

// Handles /replay: shows, lists or loads saved subagent fan-outs.
func (c commands) replay(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.Replay(ctx, call.SessionID, call.Argument)
}

// Handles /replay-diff: compares the subagents of two replies.
func (c commands) replayDiff(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.ReplayDiff(ctx, call.SessionID, call.Argument)
}

// Handles /image: stages a file from the server's computer for the next message.
func (c commands) image(ctx context.Context, call *slash.Call) (string, error) {
	return c.agent.Image(ctx, call.SessionID, call.Argument)
}

// Handles /delete: deletes the session after the person confirms it. The session's watchers move to the one that takes its place with
// the renewed event, as after /new.
func (c commands) deleteSession(ctx context.Context, call *slash.Call) (string, error) {
	said, _, err := c.agent.DeleteSession(ctx, call.SessionID)
	return said, err
}
