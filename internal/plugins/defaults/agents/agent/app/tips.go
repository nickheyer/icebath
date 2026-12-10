package app

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentlaunch "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/launch"
	setupconfig "github.com/nickheyer/icebath/v2/internal/setup/config"
	"github.com/nickheyer/icebath/v2/pkg/display"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// longTool is the minimum tool call duration before showing the /verbose tip.
const longTool = 30 * time.Second

// progressTip is shown once per profile after a long tool call.
const progressTip = "Tip: that tool ran for a while. To show fewer tool calls, use /verbose new. To hide them, use /verbose off. " +
	"This tip shows once."

// shownTip identifies a tip already shown in a profile.
type shownTip struct {
	profile, name string
}

// busyModes maps each /busy mode to its description for tip messages.
var busyModes = []struct{ mode, does string }{
	{agentconfig.BusyQueue, "make new messages wait for the reply"},
	{agentconfig.BusySteer, "have the agent read new messages at its next step"},
	{agentconfig.BusyInterrupt, "have new messages interrupt the reply"},
}

// tipLongTool displays the /verbose tip once per profile when a tool call exceeds longTool while all tool calls are visible.
func (c *chat) tipLongTool(response *agentv1.WatchResponse, replay bool) tea.Cmd {
	message := response.GetMessage()
	if replay || message.GetRole() != sessionsv1.Role_ROLE_TOOL || message.GetTime() == nil || c.toolLines() != display.ProgressAll {
		return nil
	}
	began, ok := c.called(message.GetToolCallId())
	if !ok || message.GetTime().AsTime().Sub(began) < longTool {
		return nil
	}
	return c.tipOnce(setupconfig.TipProgress, progressTip)
}

// tipBusy displays a one-time /busy tip when a message is sent while the agent is replying.
func (c *chat) tipBusy(response *agentv1.WatchResponse, replay bool) tea.Cmd {
	if replay || !c.log.busy || !c.did.said.After(c.did.began) {
		return nil
	}
	tip := c.busyTip(response.GetNotice())
	if tip == "" {
		return nil
	}
	return c.tipOnce(setupconfig.TipBusy, tip)
}

// busyTip builds the /busy tip for an accepted-input notice, omitting the noticed mode and current session mode.
func (c *chat) busyTip(notice string) string {
	var said, met string
	switch {
	case notice == agentlaunch.Queued:
		said, met = "your message was queued for after this reply.", agentconfig.BusyQueue
	case strings.HasPrefix(notice, agentlaunch.Steered):
		said, met = "your message was added to this reply, and the agent reads it at its next step.", agentconfig.BusySteer
	case notice == agentlaunch.Redirected:
		said, met = "your message corrected this reply, and the work it finished stays.", agentconfig.BusyInterrupt
		// Include the stop shortcut if bound.
		if stop := c.kit.WM.Keys().Display("session.stop"); stop != "" {
			said += " Press " + stop + " to stop the reply."
		}
	case notice == agentlaunch.Stopping:
		said, met = "your message stopped the reply and is sent next.", agentconfig.BusyInterrupt
	default:
		return ""
	}
	var others []string
	for _, m := range busyModes {
		if m.mode != met && m.mode != c.log.state.GetBusyInputMode() {
			others = append(others, "/busy "+m.mode+" to "+m.does)
		}
	}
	return "Tip: " + said + " Use " + strings.Join(others, ", or ") + ". This tip shows once."
}

// tipOnce records name in the Shown tips setting and appends text to the transcript once per profile.
func (c *chat) tipOnce(name, text string) tea.Cmd {
	on := c.on()
	key := shownTip{profile: on, name: name}
	if c.desk.tipped[key] {
		return nil
	}
	if c.desk.tipped == nil {
		c.desk.tipped = map[shownTip]bool{}
	}
	c.desk.tipped[key] = true
	settings, ctx := c.desk.settings, c.kit.Env.Ctx
	failed := func() tea.Cmd {
		delete(c.desk.tipped, key)
		return nil
	}
	return tui.Async(func() func() tea.Cmd {
		value, err := app.Used(ctx, settings, setupconfig.Seen, on)
		if err != nil {
			return failed
		}
		var seen []string
		// Reset non-slice setting values to a fresh slice.
		if json.Unmarshal([]byte(value), &seen) != nil {
			seen = nil
		}
		if slices.Contains(seen, name) {
			return nil
		}
		data, err := json.Marshal(append(seen, name))
		if err != nil {
			return failed
		}
		if _, err := settings.Set(ctx, &configv1.SetRequest{Key: setupconfig.Seen, Value: string(data), Profile: on}); err != nil {
			return failed
		}
		return func() tea.Cmd {
			c.log.note(text)
			return nil
		}
	})
}

// called returns the timestamp of tool call id from the most recent matching assistant message, or false if not found.
func (c *chat) called(id string) (time.Time, bool) {
	for i := len(c.log.entries) - 1; i >= 0; i-- {
		message := c.log.entries[i].message
		if message.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || message.GetTime() == nil {
			continue
		}
		if slices.ContainsFunc(message.GetToolCalls(), func(call *sessionsv1.ToolCall) bool { return call.GetId() == id }) {
			return message.GetTime().AsTime(), true
		}
	}
	return time.Time{}, false
}
