package app

import (
	"encoding/json"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	setupconfig "github.com/nickheyer/icebath/v2/internal/setup/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/toggle"
)

// Least a tool call runs before the window tips that /verbose gives fewer tool lines, alpha's half minute
const longTool = 30 * time.Second

// The tip of a long tool, said once in the profile
const progressTip = "Tip: that tool ran for a while, and every tool call gets a line. /verbose goes on to fewer lines: new, then off, then " +
	"verbose. This tip shows once."

// Tells the tip of a long tool once in the profile, as alpha's session window does: as a tool call that ran half a minute or more ends while every
// tool call gets a line, a line under it says /verbose gives fewer. Kept as told in Tips told before it shows, so no other window or terminal
// tells it again
func (c *chat) tipLongTool(response *agentv1.WatchResponse, replay bool) tea.Cmd {
	message := response.GetMessage()
	if replay || c.desk.tipping || message.GetRole() != sessionsv1.Role_ROLE_TOOL || message.GetTime() == nil ||
		c.toolLines() != toggle.ProgressAll {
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

// When the call of the id was made, by the message of the agent that made it, the newest first. false while the transcript has none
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
