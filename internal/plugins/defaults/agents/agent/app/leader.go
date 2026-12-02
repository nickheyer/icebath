package app

import (
	tea "charm.land/bubbletea/v2"

	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Actions of the chat that keys after the leader fire, each the key of a command: the subagents of the session, and the waiting message
// the prompt is changing taken out
const (
	agentsAction    = "session.agents"
	queueDropAction = "session.queue.drop"
)

// Actions of the chat's own in the key map that keys after the leader fire, then the keys after the leader of the chats, as alpha has them:
// a new chat, the sessions, the model and the subagents of the session; the prompt in the editor, the image on the clipboard, the waiting
// message being changed taken out, and a recording into the prompt
var leading = []keys.Action{
	{ID: agentsAction, Context: keys.Session, Label: "agents", Doc: "Show the subagents this session started, as /agents does"},
	{ID: queueDropAction, Context: keys.Session, Label: "drop queued", Doc: "Take out the waiting message the prompt is changing"},
	keys.Leading("session", "open.chat", "new chat", "Open a new chat beside this one", "n"),
	keys.Leading("session", "open."+sessionsScreen, "sessions", "Switch the session shown here", "s", "b"),
	keys.Leading("session", "open.model", "model", "Choose the model of this chat", "m"),
	keys.Leading("session", agentsAction, "agents", "Show the subagents this session started", "a"),
	keys.Leading("prompt", "session.editor", "editor", "Write the prompt in your editor", "e"),
	keys.Leading("prompt", imageAction, "paste image", "Attach the image on the clipboard", "i"),
	keys.Leading("prompt", "composer.fold", "pasted text", "Show or fold the pasted text", "p"),
	keys.Leading("prompt", queueDropAction, "drop queued", "Take out the waiting message the prompt is changing", "d"),
	keys.Leading("prompt", voiceAction, "record", "Record your voice into the prompt", "R"),
}

// Runs an action of the chat a key after the leader fires, false for any other
func (c *chat) led(id string) (tea.Cmd, bool) {
	switch id {
	case agentsAction:
		cmd, _ := c.agents("")
		return cmd, true
	case queueDropAction:
		return c.dropQueued(), true
	}
	return nil, false
}

// Takes out the waiting message the prompt is changing, as /queue edit put it there, clearing the prompt; with none being changed it says
// how one is
func (c *chat) dropQueued() tea.Cmd {
	message, id, on := c.requeue, c.id, c.on()
	if message == "" {
		return c.kit.WM.Toast("No waiting message is being changed. /queue edit and its number puts one in the prompt.", wm.Info,
			wm.DefaultToastTTL)
	}
	c.requeue, c.composer.Hint = "", c.hint()
	cleared := c.composer.SetValue("")
	dropping := c.await("Taking out the waiting message…")
	return tea.Batch(cleared, tui.Async(func() func() tea.Cmd {
		response, err := c.desk.agents.RemoveQueued(c.kit.Env.Ctx, &agentv1.RemoveQueuedRequest{SessionId: id, Id: message, Profile: on})
		return func() tea.Cmd {
			dropping()
			if err != nil {
				c.say("/queue", "✗ "+tui.Reason(err))
				return nil
			}
			c.say("/queue", response.GetSaid())
			return nil
		}
	}))
}
