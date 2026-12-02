package app

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/app"
	agentsummary "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/summary"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/summary/turns"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Sessions written to that the chats of the window left, the newest last, each once
type visits []agentsummary.Visit

// Follows the profile the window runs on, keeping the first, the one it started on, which a command line coming back to a session finds
// its sessions on unless it names another
func (d *desk) started(_ *tui.Kit, value string) tea.Cmd {
	var name string
	if d.home == "" && yaml.Unmarshal([]byte(value), &name) == nil {
		d.home = strings.TrimSpace(name)
	}
	return nil
}

// Keeps what the summary as the app quits says of the session the chat leaves, when the person wrote to it from the chat
func (d *desk) remembered(c *chat) {
	v, ok := c.visit(d.home)
	if !ok {
		return
	}
	d.visited = slices.DeleteFunc(d.visited, func(was agentsummary.Visit) bool { return was.ID == v.ID })
	d.visited = append(d.visited, v)
}

// The session the chat shows as the summary as the app quits says it: its messages as the transcript holds them, item 79's tally of its
// tool calls and model calls, how long the chat has had it, and its profile where it is not the one the window started on; false unless
// the person sent it a message from the chat since it took the session up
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

// What the window says once it is gone, printed below it in the terminal: a block for each session the person wrote to from it, the chat in
// front first, then those its chats hold, then those they left, the newest first; then the sessions still replying or waiting on the person
// that the window leaves behind, each with what becomes of it. Nothing when no message was sent and no session is left at work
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
			lines = append(lines, "")
		}
		lines = append(lines, v.Lines()...)
	}
	if left := d.atWork(ctx, own); len(left) > 0 {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(append(lines, "Still at work as you quit:"), left...)
	}
	return lines
}

// Sessions of the window still replying or waiting on the person as it quits, those its chats show and those they left, a sentence each
// naming it and saying what becomes of it: on the window's own server the reply stops with icebath and, where its profile resumes replies,
// goes on at the next start; on another server it goes on there, the way back to it said
func (d *desk) atWork(ctx context.Context, own bool) []string {
	type still struct {
		id, label, profile, phase string
	}
	var all []still
	seen := map[string]bool{}
	for _, c := range d.chats {
		phase := ""
		switch {
		case c.id == "":
		case len(c.log.approvals) > 0 || c.log.questions != nil:
			phase = phaseWaiting
		case c.log.busy:
			phase = phaseBusy
		}
		if phase != "" {
			seen[c.id] = true
			all = append(all, still{id: c.id, label: label(c.id, c.title), profile: c.on(), phase: phase})
		}
	}
	for id, held := range d.left {
		if phase := d.phases[id]; !seen[id] && (phase == phaseBusy || phase == phaseWaiting) {
			all = append(all, still{id: id, label: held.label, profile: held.profile, phase: phase})
		}
	}
	slices.SortFunc(all, func(a, b still) int { return cmp.Or(strings.Compare(a.label, b.label), strings.Compare(a.id, b.id)) })
	var lines []string
	for _, s := range all {
		name := "“" + s.label + "”"
		switch {
		case own && s.phase == phaseWaiting && d.resumes(ctx, s.profile):
			lines = append(lines, "  "+name+" was waiting for your answer. It stops as icebath quits and asks again when icebath starts again.")
		case own && s.phase == phaseWaiting:
			lines = append(lines, "  "+name+" was waiting for your answer. It stops as icebath quits; send it a message to go on.")
		case own && d.resumes(ctx, s.profile):
			lines = append(lines, "  "+name+" was still replying. The reply stops as icebath quits and goes on when icebath starts again.")
		case own:
			lines = append(lines, "  "+name+" was still replying. The reply stops as icebath quits; send it a message to go on.")
		case s.phase == phaseWaiting:
			lines = append(lines, "  "+name+" waits for your answer on the server. /resume "+s.id+" in icebath takes you to it.")
		default:
			lines = append(lines, "  "+name+" is still replying on the server. /sessions in icebath shows it.")
		}
	}
	return lines
}

// Whether a reply cut short when the server stopped goes on as it starts again, as the profile's setting says it, on when it can't be read
func (d *desk) resumes(ctx context.Context, profile string) bool {
	value, err := app.Used(ctx, d.settings, sessionsconfig.AutoContinueEnabled, profile)
	if err != nil || strings.TrimSpace(value) == "null" {
		return true
	}
	return app.On(value)
}
