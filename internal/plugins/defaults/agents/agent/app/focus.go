package app

import (
	"cmp"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/pkg/display"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/toggle"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// focusView answers /verbose focus [on|off|status]: on hides every tool line and keeps the mode in use so off restores it, and all
// keys are written at once, so a refused key leaves focus view as it was. now is the tool line mode in use.
func (d *desk) focusView(kit *tui.Kit, echo, now, argument string) tea.Cmd {
	action, on := display.Focus(argument, d.display.focus)
	saved := display.ProgressOf(cmp.Or(d.display.saved, now), display.ProgressAll)
	switch {
	case action == display.FocusUsage:
		return d.tell(kit, echo, "Usage: /verbose focus ["+strings.Join(display.FocusWords, "|")+"].", wm.Warn)
	case action == display.FocusStatus:
		return d.tell(kit, echo, display.FocusSaid(d.display.focus, saved), wm.Info)
	case on:
		// Turning it on twice keeps the first stash, so off restores the mode the person chose.
		if !d.display.focus {
			saved = display.ProgressOf(now, display.ProgressAll)
		}
		return d.keepDisplay(kit, echo, display.FocusToggled(true, saved), written{agentconfig.FocusSaved, strconv.Quote(saved)},
			written{agentconfig.ToolProgress, strconv.Quote(display.FocusProgress)}, written{agentconfig.FocusView, "true"})
	}
	return d.keepDisplay(kit, echo, display.FocusToggled(false, saved), written{agentconfig.ToolProgress, strconv.Quote(saved)},
		written{agentconfig.FocusView, "false"})
}

// focusCount counts, while focus view is on, the tool lines the reply running now would have shown in the mode focus view keeps,
// and when the reply ends adds one local line saying how many it hid. It never touches the transcript or what the model sees.
func (c *chat) focusCount(response *agentv1.WatchResponse, replay bool) {
	if replay {
		return
	}
	if busy, ok := response.GetEvent().(*agentv1.WatchResponse_Busy); ok && !busy.Busy {
		if line := toggle.Hidden(c.hidden); line != "" {
			c.log.note(line)
		}
		c.hidden, c.lastTool = 0, ""
		return
	}
	if !c.desk.display.focus {
		return
	}
	for _, call := range response.GetMessage().GetToolCalls() {
		if toggle.Shows(c.desk.display.saved, call.GetName(), c.lastTool) {
			c.hidden++
		}
		c.lastTool = call.GetName()
	}
}
