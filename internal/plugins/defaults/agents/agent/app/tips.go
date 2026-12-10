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

// longTool is the minimum tool call duration before the window shows the tip that /verbose gives fewer tool lines, the same half minute
// that alpha uses
const longTool = 30 * time.Second

// progressTip is the long tool tip, which the window shows once for each profile
const progressTip = "Tip: that tool ran for a while. To show fewer tool calls, use /verbose new. To hide them, use /verbose off. " +
	"This tip shows once."

// A tip the app showed, or began to show, since it opened: the profile it showed in and its name in the Shown tips setting
type shownTip struct {
	profile, name string
}

// What each /busy mode makes Enter do with a message sent while the agent replies, in the order the tips name them
var busyModes = []struct{ mode, does string }{
	{agentconfig.BusyQueue, "make new messages wait for the reply"},
	{agentconfig.BusySteer, "have the agent read new messages at its next step"},
	{agentconfig.BusyInterrupt, "have new messages interrupt the reply"},
}

// tipLongTool shows the long tool tip once in the profile, like the alpha session window: when a tool call that ran for half a minute or
// more ends while every tool call gets a line, a note under it says that /verbose gives fewer lines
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

// tipBusy shows the busy tip once in the profile, like the alpha terminal: when the session tells what became of a message this window sent
// while the agent replied (queued for after the reply, read at its next step, correcting the reply or stopping it), a note under that
// notice says what /busy makes Enter do instead. The server tells it as it takes the message in, so a notice of that kind that comes while
// the reply runs answers this window's message when the window sent one since the reply began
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

// busyTip returns the busy tip for the notice that tells what became of a message sent while the agent replied, empty for any other notice.
// It names the /busy modes other than the one the message met and the one the session uses
func (c *chat) busyTip(notice string) string {
	var said, met string
	switch {
	case notice == agentlaunch.Queued:
		said, met = "your message was queued for after this reply.", agentconfig.BusyQueue
	case strings.HasPrefix(notice, agentlaunch.Steered):
		said, met = "your message was added to this reply, and the agent reads it at its next step.", agentconfig.BusySteer
	case notice == agentlaunch.Redirected:
		said, met = "your message corrected this reply, and the work it finished stays.", agentconfig.BusyInterrupt
		// The key that stops the reply is named where the terminal can send one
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

// tipOnce shows the tip of the name once in the window's profile: it is first recorded in the Shown tips setting, so no other window or
// terminal shows it again, and then noted in the transcript. A tip the app showed or began to show in the profile is not looked up again,
// unless the setting could not be read or written, when the next occasion tries again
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
		// A value that is no list of tip names counts as none, and the write puts a list in its place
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
