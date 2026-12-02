package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/delegation"
	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Rows of one kind /agents lists before it says how many more there are
const agentRows = 20

// What /agents says: the agents running, the background processes and delegations; or the spawn pause set, or how delegation stands
func (a *Agent) Agents(ctx context.Context, id, argument string) (string, error) {
	self, err := a.run(id)
	if err != nil {
		return "", err
	}
	switch word := strings.ToLower(strings.TrimSpace(argument)); word {
	case "pause", "resume":
		if a.tree.setPaused(self, word == "pause") {
			return "New subagents of this session are paused. Type /agents resume to let them start again.", nil
		}
		return "New subagents of this session may start again.", nil
	case "status":
		return a.delegationStatus(ctx, id)
	case "":
	default:
		return "", errors.New("Usage: /agents [pause|resume|status]")
	}
	now := time.Now()
	lines := []string{"**Agents and tasks at work**", ""}
	var busy []string
	for _, live := range a.Live(self.profileName()) {
		if !live.GetBusy() {
			continue
		}
		row := "`" + live.GetSessionId() + "` · replying"
		a.mu.Lock()
		started := a.life.turns[live.GetSessionId()]
		a.mu.Unlock()
		if !started.IsZero() {
			row += " for " + strs.About(now.Sub(started))
		}
		r, err := a.run(live.GetSessionId())
		if err == nil {
			if _, route, err := a.current(r); err == nil && route.Model != "" {
				row += " · `" + route.Model + "`"
			}
			r.mu.Lock()
			doing, sub := r.doing, r.child
			r.mu.Unlock()
			if sub != nil {
				row += " · subagent " + sub.id
			}
			if doing != "" {
				row += " · " + doing
			}
		}
		if live.GetSessionId() == id {
			row += " · this session"
		}
		busy = append(busy, row)
	}
	lines = append(lines, "**Agents replying:** "+strs.Number(float64(len(busy))))
	for i, row := range capped(busy) {
		if i < agentRows {
			row = fmt.Sprintf("%d. %s", i+1, row)
		}
		lines = append(lines, row)
	}
	var processes []string
	if a.terminal != nil {
		for _, view := range a.terminal.Jobs.Views("") {
			// Only the processes of this session's profile, whose sessions started them
			if view.Status == "running" && view.Profile == self.profileName() {
				processes = append(processes, fmt.Sprintf("- `%s` · running for %s · `%s`", view.ID, strs.About(now.Sub(view.Started)),
					strs.Clip(strs.Line(view.Command), 90)))
			}
		}
	}
	lines = append(lines, "", "**Background processes running:** "+strs.Number(float64(len(processes))))
	lines = append(lines, capped(processes)...)
	units := a.async.listed(self.profileName())
	if len(units) > 0 {
		lines = append(lines, "", "**Subagents working in the background:** "+strs.Number(float64(len(units))))
		lines = append(lines, capped(units)...)
	}
	if len(busy) == 0 && len(processes) == 0 && len(units) == 0 {
		lines = append(lines, "", "No agent, subagent or background process is working right now.")
	}
	return strings.Join(lines, "\n"), nil
}

// Rows up to the cap, the rest counted
func capped(rows []string) []string {
	if len(rows) <= agentRows {
		return rows
	}
	return append(slices.Clone(rows[:agentRows]), "And "+strs.Number(float64(len(rows)-agentRows))+" more")
}

// Lines of the background units the sessions of the profile run: their id and goal, how long they went quiet, and each subagent's calls
// and step
func (g *delegations) listed(profile string) []string {
	g.mu.Lock()
	units := make([]*unit, 0, len(g.units))
	for _, u := range g.units {
		units = append(units, u)
	}
	g.mu.Unlock()
	units = slices.DeleteFunc(units, func(u *unit) bool { return u.b.parent.profileName() != profile })
	slices.SortFunc(units, func(x, y *unit) int { return strings.Compare(x.id, y.id) })
	var lines []string
	for _, u := range units {
		row := "- `" + u.id + "` · running"
		var latest time.Time
		var children []string
		for _, c := range u.b.children {
			if c == nil {
				continue
			}
			f := c.fingerprint()
			latest = maxTime(latest, f.last)
			c.mu.Lock()
			doing := cmp.Or(c.doing, "between steps")
			c.mu.Unlock()
			children = append(children, fmt.Sprintf("  - subagent %d: %s · %s · last active %s ago", c.index, strs.Count(f.calls, "model call"), doing,
				strs.About(time.Since(f.last))))
		}
		if quiet := time.Since(latest); !latest.IsZero() && quiet >= time.Minute {
			row += " · quiet for " + strs.About(quiet)
		}
		if len(u.b.tasks) > 0 {
			row += " · " + strs.Clip(strs.Line(u.b.tasks[0].goal), 70)
		}
		lines = append(lines, row)
		lines = append(lines, children...)
	}
	return lines
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// How delegation stands for the session: active or paused, the depth and parallel caps, and its failed background tasks
func (a *Agent) delegationStatus(ctx context.Context, id string) (string, error) {
	status, err := a.Subagents(ctx, id)
	if err != nil {
		return "", err
	}
	state := "may start"
	if status.GetPaused() {
		state = "are paused"
	}
	lines := []string{fmt.Sprintf("New subagents %s. They nest up to %s deep, with at most %s running at once.", state,
		strs.Number(float64(status.GetMaxSpawnDepth())), strs.Number(float64(status.GetMaxConcurrentChildren())))}
	if failed := status.GetFailed(); len(failed) > 0 {
		lines = append(lines, "", "**Failed subagents:** "+strs.Number(float64(len(failed))))
		for _, f := range failed {
			lines = append(lines, fmt.Sprintf("- %s · %s · %s", cmp.Or(f.GetGoal(), "Subagent"), f.GetStatus(), cmp.Or(f.GetError(), "No reason given")))
		}
	}
	return strings.Join(lines, "\n"), nil
}

// What /delegation says: the methods that can run and the one in use, or with a name the method of the profile set to it, through the
// check every way of setting it goes through. The note the control gives
func (a *Agent) Delegation(id, argument string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	settings := a.settings(r)
	name := strings.ToLower(strings.TrimSpace(argument))
	if name == "" {
		current := delegation.Configured(settings)
		lines := []string{"**Where subagents run**", ""}
		for _, info := range a.delegation.List(settings) {
			if !info.Available {
				continue
			}
			line := "- **" + info.Title + "** (`" + info.Name + "`)"
			if info.Summary != "" {
				line += ": " + info.Summary
			}
			if info.Name == current {
				line += " · In use"
			}
			lines = append(lines, line)
		}
		return strings.Join(append(lines, "", "Usage: /delegation [name]"), "\n"), nil
	}
	if err := a.config.In(r.profileName()).Change(delegationconfig.Backend, name); err != nil {
		return "", err
	}
	backend, _ := a.delegation.BackendOf(a.config.In(r.profileName()), name)
	return "Method is now " + cmp.Or(backend.Title, name) + ". Takes effect from your next message.", nil
}

// Ends the subagents the session's spawn tree runs and its background delegations, as /stop asks; how many it ended
func (d delegates) Stop(session string) int {
	stopped := d.async.stop(session)
	for _, c := range d.owned(d.ctx, session) {
		if c.interrupt("You stopped it with /stop.") {
			stopped++
		}
	}
	return stopped
}

// What /steer says: the text sent to the reply running, read at the next step of the agent and of every subagent running under it, or
// sent as the next message when no reply runs; the queue shows where it is until it is read
func (a *Agent) SteerMessage(ctx context.Context, id, text string) (string, error) {
	if text = strings.TrimSpace(text); text == "" {
		return "", errors.New("Usage: /steer <message>")
	}
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	r.mu.Lock()
	err = a.blocked(ctx, r)
	r.mu.Unlock()
	if err != nil {
		return "", err
	}
	if a.steerAll(ctx, r, text, false, "") {
		return steeredNote(text), nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.release()
	r.push(queued{text: text, admission: a.admit(r, text)})
	r.publishQueue()
	if err := a.kick(r); err != nil {
		return "", err
	}
	return "No reply is running, so your message is sent as a new one: “" + steerPreview(text) + "”.", nil
}

// Start of the text a steer's reply quotes
func steerPreview(text string) string {
	return strs.Clip(text, 50)
}
