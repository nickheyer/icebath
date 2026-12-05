package app

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/spf13/cast"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/app"
	agentsummary "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/summary"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/summary/turns"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
)

// Sessions written to whose windows closed, the newest last, each once
type visits []agentsummary.Visit

// Follows the profile the terminal works on: the first, the one it started on, is kept for the summary as the app quits, and the one now
// is shown on the bar
func (d *desk) started(kit *tui.Kit, value string) tea.Cmd {
	var name string
	if yaml.Unmarshal([]byte(value), &name) != nil {
		return nil
	}
	name = strings.TrimSpace(name)
	if d.home == "" {
		d.home = name
	}
	if d.here != name {
		d.here = name
		d.at(kit).restatus()
	}
	return nil
}

// Keeps what the summary as the app quits says of the session the window leaves, when the user wrote to it from the window
func (d *desk) remembered(c *chat) {
	v, ok := c.visit(d.home)
	if !ok {
		return
	}
	d.visited = slices.DeleteFunc(d.visited, func(was agentsummary.Visit) bool { return was.ID == v.ID })
	d.visited = append(d.visited, v)
}

// The session the window shows as the summary as the app quits says it: its messages as the transcript holds them, item 79's tally of its
// tool calls and model calls, how long the window has had it, and its profile where it is not the one the window started on. false unless
// the user sent it a message from the window since it took the session up
func (c *chat) visit(home string) (agentsummary.Visit, bool) {
	if c.id == "" || c.did.said.IsZero() || c.did.said.Before(c.tookUp) {
		return agentsummary.Visit{}, false
	}
	v := agentsummary.Visit{ID: c.id, Title: c.title, Lasted: time.Since(c.tookUp)}
	if on := c.on(); on != home && on != "" {
		v.Profile = on
	}
	var messages []*sessionsv1.Message
	for _, e := range c.log.entries {
		if e.message == nil || e.message.GetRemoved() {
			continue
		}
		messages = append(messages, e.message)
		switch e.message.GetRole() {
		case sessionsv1.Role_ROLE_USER:
			if e.message.GetDisplay() != "hidden" {
				v.Mine++
			}
		case sessionsv1.Role_ROLE_ASSISTANT:
			v.Calls += len(e.message.GetToolCalls())
		}
	}
	v.Messages = len(messages)
	v.Tally, v.Spent = turns.Tallied(messages)
	return v, true
}

// Parting returns the window's parting lines, printed under it in the terminal: a block for each session the user wrote to from it, the
// focused window first, then the sessions its windows show, then the sessions they left, the newest first. Then it lists the sessions still
// replying or waiting on the user that the window leaves behind, each with its outcome. It returns nothing when no message was sent and no
// session is still working.
func (d *desk) Parting(ctx context.Context, own bool) []string {
	chats := slices.Clone(d.chats)
	if at := slices.Index(chats, d.front); at > 0 {
		chats = append([]*chat{d.front}, slices.Delete(chats, at, at+1)...)
	}
	var said []agentsummary.Visit
	seen := map[string]bool{}
	for _, c := range chats {
		if v, ok := c.visit(d.home); ok && !seen[v.ID] {
			seen[v.ID] = true
			said = append(said, v)
		}
	}
	for _, v := range slices.Backward(d.visited) {
		if !seen[v.ID] {
			seen[v.ID] = true
			said = append(said, v)
		}
	}
	var lines []string
	for i, v := range said {
		if i > 0 {
			lines = append(lines, make([]string, space.Gap)...)
		}
		lines = append(lines, v.Lines()...)
	}
	if left := d.atWork(ctx, own); len(left) > 0 {
		if len(lines) > 0 {
			lines = append(lines, make([]string, space.Gap)...)
		}
		lines = append(append(lines, "Still running when you quit:"), left...)
	}
	return lines
}

// What a session still at work is doing as the app quits
const (
	phaseBusy    = "busy"
	phaseWaiting = "waiting"
)

// atWork returns this terminal's sessions still replying or waiting on the user when it quits, both those its windows show and those
// without a window, one sentence each that names the session and its outcome, then the working subagents under them. On the terminal's own
// server the reply stops with icebath and continues when the session is opened again within Resume within. On another server it continues
// there.
func (d *desk) atWork(ctx context.Context, own bool) []string {
	type still struct {
		id, label, profile, phase string
	}
	var all []still
	seen := map[string]bool{}
	for _, c := range d.chats {
		phase := ""
		switch {
		case c.id == "" || c.readOnly():
		case len(c.log.approvals) > 0 || c.log.questions != nil:
			phase = phaseWaiting
		case c.log.busy:
			phase = phaseBusy
		}
		if phase != "" {
			seen[c.id] = true
			all = append(all, still{id: c.id, label: c.Title(), profile: c.on(), phase: phase})
		}
	}
	for _, s := range d.registry.unshown() {
		phase := ""
		switch {
		case s.GetWaiting():
			phase = phaseWaiting
		case s.GetBusy():
			phase = phaseBusy
		}
		if phase != "" && !seen[s.GetSessionId()] {
			all = append(all, still{id: s.GetSessionId(), label: d.nameOf(s), profile: s.GetProfile(), phase: phase})
		}
	}
	slices.SortFunc(all, func(a, b still) int { return cmp.Or(strings.Compare(a.label, b.label), strings.Compare(a.id, b.id)) })
	// Each session sits one nest step in under the heading that Parting puts over them
	nest := strings.Repeat(" ", space.Lead)
	var lines []string
	for _, s := range all {
		name := "“" + s.label + "”"
		within := time.Duration(0)
		if own {
			within = d.resumeWithin(ctx, s.profile)
		}
		switch {
		case own && s.phase == phaseWaiting && within > 0:
			lines = append(lines, nest+name+" was waiting for your answer. It stops now and asks again if you open it within "+
				strs.Span(within)+".")
		case own && s.phase == phaseWaiting:
			lines = append(lines, nest+name+" was waiting for your answer. It stops now. Send it a message to continue.")
		case own && within > 0:
			lines = append(lines, nest+name+" was still replying. Reopen the session within "+strs.Span(within)+" to resume the interrupted reply.")
		case own:
			lines = append(lines, nest+name+" was still replying. The reply stops now. Send it a message to continue.")
		case s.phase == phaseWaiting:
			lines = append(lines, nest+name+" waits for your answer on the server. Open it from Sessions.")
		default:
			lines = append(lines, nest+name+" is still replying on the server. Open it from Sessions to follow it.")
		}
	}
	// Subagents at work under a session of this terminal stop with this process on its own server and keep working on another
	roots, under := d.families()
	for _, root := range roots {
		working := 0
		for _, s := range under[root.GetSessionId()] {
			if s.GetRelation() == relationSubagent && s.GetBusy() {
				working++
			}
		}
		if working == 0 {
			continue
		}
		name, they, keep := "“"+d.nameOf(root)+"”", "They stop", "keep"
		if working == 1 {
			they, keep = "It stops", "keeps"
		}
		if own {
			lines = append(lines, nest+name+" had "+strs.Count(working, "subagent")+" running. "+they+" now.")
		} else {
			lines = append(lines, nest+strs.Count(working, "subagent")+" of "+name+" "+keep+" working on the server.")
		}
	}
	return lines
}

// How long after a reply started it is picked up again when its session is opened, as Resume replies and Resume within of the profile say;
// zero when replies are not picked up. A setting that can't be read counts as its default
func (d *desk) resumeWithin(ctx context.Context, profile string) time.Duration {
	if value, err := app.Used(ctx, d.settings, sessionsconfig.AutoContinueEnabled, profile); err == nil &&
		strings.TrimSpace(value) != "null" && !app.On(value) {
		return 0
	}
	within := 15 * time.Minute
	if value, err := app.Used(ctx, d.settings, sessionsconfig.AutoContinueFreshness, profile); err == nil {
		var held any
		if yaml.Unmarshal([]byte(value), &held) == nil {
			if read, err := cast.ToDurationE(held); err == nil {
				within = read
			}
		}
	}
	return max(within, 0)
}
