package app

import (
	"strconv"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// What the windows of the terminal do while the agent works, as While it works says: the bell of the terminal as a reply ends and as the
// agent waits on the person, and, each kept by what it leaves out so the zero value is the setting's default, the words between tool calls,
// the tokens that came in so far and the hint of the key of the agents view
type works struct {
	bellDone, bellQuestion bool
	noInterim, noFlow      bool
	// agentsHint starts off, the same as its setting's default.
	agentsHint bool
	// The bell as a reply fails, and the shortest reply whose end rings it, zero for every one
	bellFailed bool
	bellAfter  time.Duration
}

// How long the hint of the agents view shows
const hintFor = 6 * time.Second

// What follows the settings of While it works, each window drawn again where what it shows changed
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
		agentconfig.TokenFlow:  func(_ *tui.Kit, value string) tea.Cmd { d.works.noFlow = !app.On(value); return nil },
		agentconfig.AgentsHint: func(_ *tui.Kit, value string) tea.Cmd { d.works.agentsHint = app.On(value); return nil },
	}
}

// What one event of the session's stream sets off while the agent works, never for what a replay brings back: the tokens of a reply counted
// from its first, the bell rung once the reply ended or the agent began to wait on an approval or answers, and the key of the agents view
// said as the reply starts its first subagent
func (c *chat) worked(response *agentv1.WatchResponse, replay, busy, waited bool) tea.Cmd {
	if replay {
		return nil
	}
	if !busy && c.log.busy {
		c.flowed, c.agentsTold = 0, false
	}
	if delta := response.GetDelta(); delta != nil {
		c.flowed += utf8.RuneCountInString(delta.GetText()) + utf8.RuneCountInString(delta.GetReasoning())
	}
	var cmds []tea.Cmd
	w := c.desk.works
	waits := len(c.log.approvals) > 0 || c.log.questions != nil
	// The one rule of the kit decides what of the bell and a notification of the desktop each deserves (heed.go)
	switch {
	case busy && !c.log.busy && c.did.failed.After(c.did.began):
		cmds = append(cmds, c.kit.Attend(c.attention(tui.ReplyFailed, w.bellFailed)))
	case busy && !c.log.busy:
		cmds = append(cmds, c.kit.Attend(c.attention(tui.ReplyDone, w.bellDone)))
	case waits && !waited && c.freshWait():
		cmds = append(cmds, c.kit.Attend(c.attention(tui.WaitsOnYou, w.bellQuestion)))
	}
	if response.GetSubagent() != nil && w.agentsHint && !c.agentsTold && c.tree == nil {
		c.agentsTold = true
		if key := c.kit.Env.Keys.Reach(agentsAction); key != "" {
			cmds = append(cmds, c.kit.WM.Toast("Subagents are at work. "+key+" shows them.", wm.Info, hintFor))
		}
	}
	return tea.Batch(cmds...)
}

// Whether the session waits on an approval or a question set the window has not called the person for yet, each then remembered: a stream
// opened again replays the waits the window already called for, which must not ring a second time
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

// The tokens that came in for the reply running, beside the working sign while Tokens flowing says so, as alpha counts them: four
// characters to a token, reasoning among them; empty before the first
func (c *chat) flowing() string {
	tokens := (c.flowed + 3) / 4
	if c.desk.works.noFlow || tokens <= 0 {
		return ""
	}
	switch {
	case tokens < 1000:
		return " · ↓ " + strconv.Itoa(tokens) + " tok"
	case tokens < 1_000_000:
		return " · ↓ " + strconv.FormatFloat(float64(tokens)/1000, 'f', 1, 64) + "k tok"
	}
	return " · ↓ " + strconv.FormatFloat(float64(tokens)/1_000_000, 'f', 1, 64) + "M tok"
}

// Whether the text of an assistant message shows: always that of an answer, and that written between tool calls while Words on the way says
// so
func (c *chat) said(calls int) bool {
	return calls == 0 || !c.desk.works.noInterim
}
