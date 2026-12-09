package app

import (
	"encoding/json"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	setupconfig "github.com/nickheyer/icebath/v2/internal/setup/config"
	"github.com/nickheyer/icebath/v2/pkg/display"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// longTool is the minimum tool call duration before the window shows the tip that /verbose gives fewer tool lines, the same half minute
// that alpha uses
const longTool = 30 * time.Second

// progressTip is the long tool tip, which the window shows once for each profile
const progressTip = "To show fewer tool calls, use /verbose new. To hide them, use /verbose off."

// tipLongTool shows the long tool tip once in the profile, like the alpha session window: when a tool call that ran for half a minute or
// more ends while every tool call gets a line, a note under it says that /verbose gives fewer lines. The tip is first recorded in the Shown
// tips setting, so no other window or terminal shows it again
func (c *chat) tipLongTool(response *agentv1.WatchResponse, replay bool) tea.Cmd {
	message := response.GetMessage()
	if replay || c.desk.tipping || message.GetRole() != sessionsv1.Role_ROLE_TOOL || message.GetTime() == nil ||
		c.toolLines() != display.ProgressAll {
		return nil
	}
	began, ok := c.called(message.GetToolCallId())
	if !ok || message.GetTime().AsTime().Sub(began) < longTool {
		return nil
	}
	c.desk.tipping = true
	settings, ctx, on := c.desk.settings, c.kit.Env.Ctx, c.on()
	return tui.Async(func() func() tea.Cmd {
		value, err := app.Used(ctx, settings, setupconfig.Seen, on)
		if err != nil {
			return nil
		}
		var seen []string
		if json.Unmarshal([]byte(value), &seen) != nil || slices.Contains(seen, setupconfig.TipProgress) {
			return nil
		}
		data, err := json.Marshal(append(seen, setupconfig.TipProgress))
		if err != nil {
			return nil
		}
		if _, err := settings.Set(ctx, &configv1.SetRequest{Key: setupconfig.Seen, Value: string(data), Profile: on}); err != nil {
			return nil
		}
		return func() tea.Cmd {
			c.log.note(progressTip)
			return nil
		}
	})
}

// called returns when the call with the id was made, from the time on the agent message that made it, searching from the newest message.
// It returns false when the transcript has no such call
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
