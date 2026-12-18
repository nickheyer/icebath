package app

import (
	tea "charm.land/bubbletea/v2"

	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Session actions triggered via the leader key.
const (
	agentsAction    = "session.agents"
	queueDropAction = "session.queue.drop"
)

// leading returns the leader-key actions and bindings for the session window.
func leading() []keys.Action {
	return []keys.Action{
		{ID: agentsAction, Context: keys.Session, Label: "subagents", Doc: "Show the subagents this session started, like /agents"},
		{ID: queueDropAction, Context: keys.Session, Label: "drop queued", Doc: "Remove the queued message being edited"},
		keys.Leading("session", "open.chat", "new session", "Start a new session beside this one", "n"),
		keys.Leading("session", "open."+sessionsScreen, "sessions", "Open another session in this window", "s", "b"),
		keys.Leading("session", "session.model", "model", "Choose this session's model", "m"),
		keys.Leading("session", agentsAction, "subagents", "Show the subagents this session started", "a"),
		keys.Leading("session", "agent.yolo", "skip approvals", "Run commands without asking in this session, or ask again", "Y"),
		keys.Leading("session", "agent.dock", "fold processes", "Fold the list of background processes, or unfold it", "B"),
		keys.Leading("prompt", "session.editor", "editor", "Write the prompt in your editor", "e"),
		keys.Leading("prompt", imageAction, "paste image", "Attach the image on the clipboard", "i"),
		keys.Leading("prompt", "composer.fold", "pasted text", "Show or fold the pasted text", "p"),
		keys.Leading("prompt", queueDropAction, "drop queued", "Remove the queued message being edited", "d"),
		keys.Leading("prompt", voiceAction, "record", "Record your voice into the prompt", "R"),
	}
}

// led dispatches leader-key actions, returning false for other actions.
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

// dropQueued removes the queued message currently being edited from the queue and clears the prompt.
func (c *chat) dropQueued() tea.Cmd {
	if c.readOnly() {
		return nil
	}
	message, id, on := c.requeue, c.id, c.on()
	if message == "" {
		return c.kit.WM.Toast("No queued message is being edited. Use /queue edit <n> to load a message.", wm.Info,
			wm.DefaultToastTTL)
	}
	c.requeue, c.composer.Hint = "", c.hint()
	cleared := c.composer.SetValue("")
	dropping := c.await("Removing queued message...")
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
