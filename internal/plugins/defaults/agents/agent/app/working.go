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

// works has what the terminal windows do while the agent works, following the Notifications settings: the terminal bell when a reply
// ends or fails and when the agent waits on the user, the bell threshold, the progress messages between tool calls, and the subagent hint.
// noInterim and noAgentsHint are true when Progress messages and Subagent hint are off, so the zero value for each field matches the
// setting default
type works struct {
	bellDone, bellQuestion  bool
	noInterim, noAgentsHint bool
	// bellFailed reports whether the bell rings when a reply fails. bellAfter is the minimum reply duration for a reply bell or an error
	// bell, and zero rings for every reply
	bellFailed bool
	bellAfter  time.Duration
}

// hintFor is how long the agents view hint stays on screen
const hintFor = 6 * time.Second

// worksFollows returns the followers for the Notifications settings. A change to Progress messages moves the shown settings count, so
// every window draws its transcript again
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

// worked returns what one session stream event triggers while the agent works: an attention request when the reply ends or fails or when
// the agent starts to wait on an approval or answers, and a toast with the agents view key when the reply starts its first subagent. It
// returns nil when the event comes from a replay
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
	// A single kit rule decides whether each event deserves the bell, a desktop notification or both (heed.go)
	switch {
	case busy && !c.log.busy && c.did.failed.After(c.did.began):
		cmds = append(cmds, c.kit.Attend(c.attention(tui.ReplyFailed, w.bellFailed)))
	case busy && !c.log.busy:
		cmds = append(cmds, c.kit.Attend(c.attention(tui.ReplyDone, w.bellDone)))
	case waits && !waited && c.freshWait():
		cmds = append(cmds, c.kit.Attend(c.attention(tui.WaitsOnYou, w.bellQuestion)))
	}
	// The hint comes as a subagent starts or waits to start, and an open agents view keeps it for a later start of the same reply
	if kind := response.GetSubagent().GetKind(); (kind == "spawn_requested" || kind == "start") && !w.noAgentsHint && !c.agentsTold &&
		c.tree == nil {
		c.agentsTold = true
		reach := cmp.Or(c.kit.Env.Keys.Reach(agentsAction), "/agents")
		cmds = append(cmds, c.kit.WM.Toast("Subagents are running. "+reach+" shows them.", wm.Info, hintFor))
	}
	return tea.Batch(cmds...)
}

// tokenFlow returns the tokens a running reply wrote as ↓ 123 tok, ↓ 1.2k tok or ↓ 1.2M tok, and empty for none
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

// freshWait reports whether the session waits on an approval or a question set that the window has not announced to the user, and
// remembers each wait. A reopened stream replays the waits that the window already announced, and those must not ring a second time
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

// said reports whether the text of an assistant message shows. Text from a message without tool calls always shows, and text from a
// message with tool calls shows while Progress messages is on
func (c *chat) said(calls int) bool {
	return calls == 0 || !c.desk.works.noInterim
}
