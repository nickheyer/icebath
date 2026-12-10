package app

import (
	"cmp"
	"strconv"
	"time"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// works tracks notification and progress display preferences; zero values match the defaults.
type works struct {
	bellDone, bellQuestion  bool
	noInterim, noAgentsHint bool
	// bellFailed rings the bell on reply failure; bellAfter sets the minimum reply duration before ringing (0 rings for any duration).
	bellFailed bool
	bellAfter  time.Duration
}

// hintFor is how long the subagent view hint toast stays visible.
const hintFor = 6 * time.Second

// worksFollows returns setting watchers for notification and progress options, bumping shownRead when interim visibility changes.
func (d *desk) worksFollows() map[string]func(*tui.Kit, string) tea.Cmd {
	return map[string]func(*tui.Kit, string) tea.Cmd{
		agentconfig.BellDone:     func(_ *tui.Kit, value string) tea.Cmd { d.works.bellDone = app.On(value); return nil },
		agentconfig.BellQuestion: func(_ *tui.Kit, value string) tea.Cmd { d.works.bellQuestion = app.On(value); return nil },
		agentconfig.BellFailed:   func(_ *tui.Kit, value string) tea.Cmd { d.works.bellFailed = app.On(value); return nil },
		agentconfig.BellAfter: func(_ *tui.Kit, value string) tea.Cmd {
			var held any
			yaml.Unmarshal([]byte(value), &held)
			if length, ok := config.Length(held, time.Second); ok && length >= 0 {
				d.works.bellAfter = length
			} else {
				d.works.bellAfter = 0
			}
			return nil
		},
		agentconfig.Interim: func(_ *tui.Kit, value string) tea.Cmd {
			if off := !app.On(value); off != d.works.noInterim {
				d.works.noInterim, d.shownRead = off, d.shownRead+1
			}
			return nil
		},
		agentconfig.AgentsHint: func(_ *tui.Kit, value string) tea.Cmd { d.works.noAgentsHint = !app.On(value); return nil },
	}
}

// worked dispatches attention notifications and the subagent-view toast for live stream events (ignored during replay).
func (c *chat) worked(response *agentv1.WatchResponse, replay, busy, waited bool) tea.Cmd {
	if replay {
		return nil
	}
	if !busy && c.log.busy {
		c.agentsTold = false
	}
	var cmds []tea.Cmd
	w := c.desk.works
	waits := len(c.log.approvals) > 0 || c.log.questions != nil
	// Kit rules decide whether an event triggers a bell, desktop notification, or both (heed.go).
	switch {
	case busy && !c.log.busy && c.did.failed.After(c.did.began):
		cmds = append(cmds, c.kit.Attend(c.attention(tui.ReplyFailed, w.bellFailed)))
	case busy && !c.log.busy:
		cmds = append(cmds, c.kit.Attend(c.attention(tui.ReplyDone, w.bellDone)))
	case waits && !waited && c.freshWait():
		cmds = append(cmds, c.kit.Attend(c.attention(tui.WaitsOnYou, w.bellQuestion)))
	}
	// Show the subagent view hint once per reply when the first subagent starts and the tree drawer is closed.
	if kind := response.GetSubagent().GetKind(); (kind == "spawn_requested" || kind == "start") && !w.noAgentsHint && !c.agentsTold &&
		c.tree == nil {
		c.agentsTold = true
		reach := cmp.Or(c.kit.Env.Keys.Reach(agentsAction), "/agents")
		cmds = append(cmds, c.kit.WM.Toast("Subagents are running. "+reach+" shows them.", wm.Info, hintFor))
	}
	return tea.Batch(cmds...)
}

// tokenFlow formats the output token count (e.g. "↓ 123 tok", "↓ 1.2k tok"), returning "" when n <= 0.
func tokenFlow(n int64) string {
	switch {
	case n <= 0:
		return ""
	case n < 1000:
		return "↓ " + strconv.FormatInt(n, 10) + " tok"
	case n < 1_000_000:
		return "↓ " + strconv.FormatFloat(float64(n)/1000, 'f', 1, 64) + "k tok"
	}
	return "↓ " + strconv.FormatFloat(float64(n)/1_000_000, 'f', 1, 64) + "M tok"
}

// freshWait reports whether any pending approval or question has not yet been announced in this window, recording newly seen IDs.
func (c *chat) freshWait() bool {
	if c.callers == nil {
		c.callers = map[string]bool{}
	}
	fresh := false
	for _, pending := range c.log.approvals {
		if id := pending.GetId(); !c.callers[id] {
			c.callers[id], fresh = true, true
		}
	}
	if q := c.log.questions; q != nil && !c.callers[q.GetId()] {
		c.callers[q.GetId()], fresh = true, true
	}
	return fresh
}

// said reports whether assistant message text should be shown: always when there are no tool calls, or when progress messages are enabled.
func (c *chat) said(calls int) bool {
	return calls == 0 || !c.desk.works.noInterim
}
