package slash

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/slash"
)

// Words of /queue that manage the queue rather than queue a message
var (
	queueListWords   = []string{"list", "ls", "show"}
	queueRemoveWords = []string{"rm", "remove", "delete", "del", "pop", "drop"}
	queueEditWords   = []string{"edit", "set"}
)

// /queue: with a message, queues it for after the reply running whatever enter does while the agent works; list, edit, rm, move, steer,
// send and clear manage the messages that wait. Anything else is a message to queue, a word such as list followed by more words too
func (c commands) queue(ctx context.Context, call *slash.Call) (string, error) {
	argument := strings.TrimSpace(call.Argument)
	head, rest, _ := strings.Cut(argument, " ")
	verb, rest := strings.ToLower(head), strings.TrimSpace(rest)
	words := strings.Fields(rest)
	numberedFirst := len(words) > 0 && numbered(words[0])
	usage := func(form string) (string, error) {
		return "", errors.New("Usage: /queue " + form)
	}
	switch {
	case argument == "" || slices.Contains(queueListWords, verb) && rest == "":
		return c.agent.QueueList(call.SessionID)
	case verb == "add":
		if rest == "" {
			return usage("add <message>")
		}
		return c.agent.QueueMessage(ctx, call.SessionID, rest)
	case verb == "clear" && rest == "":
		return c.agent.ClearQueue(ctx, call.SessionID)
	case verb == "send" && rest == "":
		return c.agent.ReleaseQueue(ctx, call.SessionID)
	case slices.Contains(queueEditWords, verb) && numberedFirst:
		text := strings.TrimSpace(strings.TrimPrefix(rest, words[0]))
		if text == "" {
			return usage("edit N <message>")
		}
		return c.agent.EditQueued(ctx, call.SessionID, place(words[0]), text)
	case slices.Contains(queueEditWords, verb) && rest == "":
		return usage("edit N <message>")
	case slices.Contains(queueRemoveWords, verb) && numberedFirst:
		if len(words) != 1 {
			return usage("rm N")
		}
		return c.agent.RemoveQueued(ctx, call.SessionID, place(words[0]))
	case slices.Contains(queueRemoveWords, verb) && rest == "":
		return usage("rm N")
	case verb == "move" && numberedFirst:
		if len(words) != 2 || !numbered(words[1]) {
			return usage("move A B")
		}
		return c.agent.MoveQueued(ctx, call.SessionID, place(words[0]), place(words[1]))
	case verb == "move" && rest == "":
		return usage("move A B")
	case verb == "steer" && numberedFirst && len(words) == 1:
		return c.agent.SteerQueued(ctx, call.SessionID, place(words[0]))
	case verb == "steer" && rest == "":
		return usage("steer N")
	default:
		return c.agent.QueueMessage(ctx, call.SessionID, argument)
	}
}
