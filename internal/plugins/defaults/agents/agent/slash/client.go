package slash

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
)

// clientCommands are the session commands a client performs itself, because they work on what only the client holds: its clipboard,
// its message box, its editor, its windows and what it has drawn. Each is listed so every client learns the whole set with its usage,
// and each is offered only to a client that declared it performs the action of that name (slash.ActionFeature).
type clientCommands struct{}

// clientActions lists the session commands a client performs itself, in listing order.
func clientActions() []slash.Command {
	return []slash.Command{
		{Name: "rewind", Usage: "[n | clone n]", Help: "Go back to an earlier message to change it"},
		{Name: "history", Help: "Show this session's messages"},
		{Name: "prompt", Aliases: []string{"compose"}, Usage: "[text]", Help: "Write your next message in your editor, then send it"},
		{Name: "copy", Usage: "[n]", Help: "Copy selected text or a previous reply"},
		{Name: "paste", Help: "Attach the image on the clipboard to the message"},
		{Name: "image", Usage: "<path> [pages]", Help: "Attach an image or PDF pages to the message"},
		{Name: "stash", Usage: "[list|pop [n]|drop [n]|clear]", Help: "Restore or list saved drafts"},
		{Name: "delete", Help: "Delete this session permanently and start a new one"},
		{Name: "replay", Usage: "[n|last|list|all|load <path>]", Help: "Show the subagents from a finished reply"},
		{Name: "replay-diff", Usage: "<baseline> <candidate>", Help: "Compare subagents between two replies"},
		{Name: "quit", Aliases: []string{"exit"}, Usage: "[--delete]", Help: "Quit icebath, optionally deleting this session with --delete"},
	}
}

func (clientCommands) Commands(*config.Config) []slash.Command {
	out := clientActions()
	for i, command := range out {
		command.LocalOnly, command.Sessionless, command.ReadOnly = true, true, true
		command.UiAction = slash.ClientAction(command.Name)
		out[i] = command
	}
	return out
}

// sessionDetail is the client action that keeps a detail level for one session, which /detail <level> --session asks of the client
// because no setting holds how a client draws one session (display.go).
const sessionDetail = "detail"

// ClientFeatures returns the client features of the session commands a client performs itself, and of the detail level for one
// session that /detail asks the client to keep, for a client that performs them all to declare.
func ClientFeatures() []string {
	actions := clientActions()
	out := make([]string, 0, len(actions)+1)
	for _, command := range actions {
		out = append(out, slash.ActionFeature(command.Name))
	}
	return append(out, slash.ActionFeature(sessionDetail))
}
