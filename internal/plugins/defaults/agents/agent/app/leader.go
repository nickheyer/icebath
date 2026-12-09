package app

import (
	tea "charm.land/bubbletea/v2"

	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Session actions that keys after the leader fire: the session's subagents, and taking out the waiting message being changed
const (
	agentsAction    = "session.agents"
	queueDropAction = "session.queue.drop"
)

// Session actions in the key map that keys after the leader fire, then the keys after the leader in a session window: a new session, the
// sessions, the model and the session's subagents. The prompt in the editor, the image on the clipboard, taking out the waiting
// message being changed, and a recording into the prompt
var leading = []keys.Action{
	{ID: agentsAction, Context: keys.Session, Label: "subagents", Doc: "Show the subagents this session started, as /agents does"},
	{ID: queueDropAction, Context: keys.Session, Label: "drop queued", Doc: "Take out the waiting message the prompt is changing"},
	keys.Leading("session", "open.chat", "new session", "Start a new session beside this one", "n"),
	keys.Leading("session", "open."+sessionsScreen, "sessions", "Open another session in this window", "s", "b"),
	keys.Leading("session", "session.model", "model", "Choose this session's model", "m"),
	keys.Leading("session", agentsAction, "subagents", "Show the subagents this session started", "a"),
	keys.Leading("session", "agent.yolo", "skip approvals", "Run commands without asking in this session, or ask again", "Y"),
	keys.Leading("session", "agent.dock", "fold processes", "Fold the list of background processes, or unfold it", "B"),
	keys.Leading("prompt", "session.editor", "editor", "Write the prompt in your editor", "e"),
	keys.Leading("prompt", imageAction, "paste image", "Attach the image on the clipboard", "i"),
	keys.Leading("prompt", "composer.fold", "pasted text", "Show or fold the pasted text", "p"),
	keys.Leading("prompt", queueDropAction, "drop queued", "Take out the waiting message the prompt is changing", "d"),
	keys.Leading("prompt", voiceAction, "record", "Record your voice into the prompt", "R"),
}

// Runs the window action that a key after the leader fires, and returns false when the id is another action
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

// Takes out the waiting message the prompt is changing, which /queue edit put there, and clears the prompt. When no message is being
// changed, it says how to put a waiting message in the prompt
func (c *chat) dropQueued() tea.Cmd {
	if c.readOnly() {
		return nil
	}
	message, id, on := c.requeue, c.id, c.on()
	if message == "" {
		return c.kit.WM.Toast("No waiting message is being changed. /queue edit and its number puts one in the prompt.", wm.Info,
			wm.DefaultToastTTL)
	}
	c.requeue, c.composer.Hint = "", c.hint()
	cleared := c.composer.SetValue("")
	dropping := c.await("Taking out the waiting message...")
	return tea.Batch(cleared, tui.Async(func() func() tea.Cmd {
		response, err := c.desk.agents.RemoveQueued(c.kit.Env.Ctx, &agentv1.RemoveQueuedRequest{SessionId: id, Id: message, Profile: on})
		return func() tea.Cmd {
			dropping()
			if err != nil {
				c.say("/queue", "✗ "+lang.Reason(err))
				return nil
			}
			c.say("/queue", response.GetSaid())
			return nil
		}
	}))
}
