package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/delegation"
	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What /agents says: the agents running, the background processes and delegations. Or the spawn pause set, or how delegation stands
func (a *Agent) Agents(ctx context.Context, id, argument string) (string, error) {
	self, err := a.run(id)
	if err != nil {
		return "", err
	}
	switch word := strings.ToLower(strings.TrimSpace(argument)); word {
	case "pause", "resume":
		if a.tree.setPaused(self, word == "pause") {
			return "New subagents are paused for this session. Type /agents resume to allow them again.", nil
		}
		// A resume the pause held back may start now
		a.async.auto.freed()
		return "New subagents are allowed again for this session.", nil
	case "status":
		return a.delegationStatus(ctx, id)
	case "":
	default:
		return "", errors.New("Usage: /agents [pause|resume|status]")
	}
	now := time.Now()
	lines := []string{"**Running agents and tasks**", ""}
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
	for i, row := range busy {
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, row))
	}
	var processes []string
	if a.terminal != nil {
		for _, view := range a.terminal.Jobs.Views("") {
			// Only the processes of this session's profile, whose sessions started them
			if view.Status == "running" && view.Profile == self.profileName() {
				processes = append(processes, fmt.Sprintf("- `%s` · running for %s · `%s`", view.ID, strs.About(now.Sub(view.Started)),
					strs.Line(view.Command)))
			}
		}
	}
	lines = append(lines, "", "**Background processes running:** "+strs.Number(float64(len(processes))))
	lines = append(lines, processes...)
	units := a.async.listed(self.profileName())
	if len(units) > 0 {
		lines = append(lines, "", "**Subagents working in the background:** "+strs.Number(float64(len(units))))
		lines = append(lines, units...)
	}
	if len(busy) == 0 && len(processes) == 0 && len(units) == 0 {
		lines = append(lines, "", "No agent, subagent or background process is working right now.")
	}
	return strings.Join(lines, "\n"), nil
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
			row += " · " + strs.Line(u.b.tasks[0].goal)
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

// Words /delegation takes after its name, and the word that switches the session it is typed in as well
const (
	delegationUsage = "[name] [now]"
	delegationNow   = "now"
)

// What /delegation says: the methods of the profile, the one the session runs on and the one new sessions take marked, those that can't
// run here with why. With a name the method of new sessions set to it, and with now the session's own as well. The note the control gives
func (a *Agent) Delegation(ctx context.Context, id, argument string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	settings := a.settings(r)
	words := strings.Fields(argument)
	switch {
	case len(words) == 0:
		return a.methodList(r, settings), nil
	case len(words) > 2, len(words) == 2 && !strings.EqualFold(words[1], delegationNow):
		return "", errors.New("Usage: /delegation " + delegationUsage)
	}
	// A lone now is a method's name only where a method of that name is there
	if len(words) == 1 && strings.EqualFold(words[0], delegationNow) {
		if _, named := a.delegation.BackendOf(settings, delegationNow); !named {
			return "", errors.New("Name the method to switch to: /delegation <name> now. /delegation lists them.")
		}
	}
	return a.SetDelegationMethod(ctx, settings, id, words[0], len(words) == 2)
}

// The methods of the profile as /delegation lists them: those that can run first, the one the session runs on and the one new sessions take
// marked, then those that can't run here with why, the session's own among them when nothing brings it any more
func (a *Agent) methodList(r *run, settings *config.Config) string {
	current, fresh := delegation.Configured(settings), delegation.Configured(a.config.In(r.profileName()))
	infos := a.DelegationMethods(settings)
	for _, name := range []string{current, fresh} {
		if !slices.ContainsFunc(infos, func(info delegation.Info) bool { return info.Name == name }) {
			_, reason := a.delegation.Status(settings, name)
			infos = append(infos, delegation.Info{Name: name, Title: name, Reason: reason})
		}
	}
	lines := []string{"**Where subagents run**", ""}
	var blocked []string
	for _, info := range infos {
		line := "- **" + info.Title + "** (`" + info.Name + "`)"
		mark := ""
		switch {
		case info.Name == current && info.Name == fresh:
			mark = " · In use"
		case info.Name == current:
			mark = " · In use in this session"
		case info.Name == fresh:
			mark = " · New sessions"
		}
		if !info.Available {
			blocked = append(blocked, line+mark+": "+info.Reason)
			continue
		}
		if info.Summary != "" {
			line += ": " + info.Summary
		}
		lines = append(lines, line+mark)
	}
	if len(blocked) > 0 {
		lines = append(append(lines, "", "**Can't run here**"), blocked...)
	}
	return strings.Join(append(lines, "", "Usage: /delegation "+delegationUsage), "\n")
}

// Every method subagents may run with for the profile of the settings, those its extensions bring among them: the built-in one first, the
// rest by name, those that can't run here with why, each with the keys of the settings of its own
func (a *Agent) DelegationMethods(cfg *config.Config) []delegation.Info {
	return a.delegation.List(cfg)
}

// Sets where the subagents of new sessions of the profile of the settings run, by the method's name, refused with why before anything is
// written when it can't run here. With now the session named takes it as well, so its next message builds delegate_task for it, which
// breaks the session's prompt cache once. A subagent keeps the method it started with. The note the control gives
func (a *Agent) SetDelegationMethod(ctx context.Context, cfg *config.Config, session, name string, now bool) (string, error) {
	profile := a.config.In(cfg.Profile())
	if name = strings.TrimSpace(name); name == "" {
		return "", errors.New("Name the method subagents should run with. /delegation lists them.")
	}
	// A method written as a reference to a variable is kept as written and judged by the method the variable names, the built-in one when
	// the variable is blank
	if !config.Referencing(name) {
		name = strings.ToLower(name)
	}
	method, _ := profile.Expanded(name).(string)
	method = cmp.Or(strings.ToLower(strings.TrimSpace(method)), delegation.Default)
	// The session is taken to keep the method alone; without now the one this process runs already says whether it runs on the method
	r := a.here(session)
	if now {
		if session == "" {
			return "", errors.New("Name the session that should switch now.")
		}
		var err error
		if r, err = a.run(session); err != nil {
			return "", err
		}
	}
	subagent := false
	if r != nil {
		if r.profileName() != profile.Profile() {
			return "", fmt.Errorf("The session %s belongs to another profile.", session)
		}
		r.mu.Lock()
		subagent = r.child != nil || r.delegated
		r.mu.Unlock()
		if now && subagent {
			return "", errors.New("A subagent keeps the method it started with, so it can't switch now. Type /delegation " + name +
				" to use it in new sessions.")
		}
	}
	if err := profile.Change(delegationconfig.Backend, name); err != nil {
		return "", err
	}
	backend, _ := a.delegation.BackendOf(profile, method)
	title := cmp.Or(backend.Title, method)
	switch {
	case r == nil:
		return "Method is now " + title + " for new sessions.", nil
	// A session that runs on the method already, or takes it from its profile as it first runs, has nothing to keep
	case delegation.Configured(a.ownSettings(r)) == method:
		return "Method is now " + title + " in this session and new sessions.", nil
	case subagent:
		return "Method is now " + title + " for new sessions. This subagent keeps the method it started with.", nil
	case !now:
		return "Method is now " + title + " for new sessions. Type /delegation " + name + " now to use it in this session too.", nil
	}
	if err := a.keepOwn(ctx, r, map[string]any{delegationconfig.Backend: name}); err != nil {
		return "", err
	}
	return "Method is now " + title + " in this session and new sessions. Takes effect from your next message.", nil
}

// Ends the subagents the session's spawn tree runs and its background delegations, as /stop asks. How many it ended
func (d delegates) Stop(session string) int {
	stopped := d.async.stop(session)
	for _, c := range d.owned(d.ctx, session) {
		if c.interrupt("You stopped it with /stop.") {
			stopped++
		}
	}
	return stopped
}

// Who sent the message a command runs for, which wrote puts on the command's context: the person of a chat app and the app's id for the
// message, zero for a window or a run, and whether a window's user typed it
type sentBy struct {
	asker approvals.Asker
	// Who wrote the message, cleaned, zero for the person at a window
	author   tools.Author
	platform string
	window   bool
}

type sentByKey struct{}

// What /steer says: the text sent to the reply running, read at the next step of the agent and of every subagent running under it, or
// sent as the next message when no reply runs, for whoever sent the command. The queue shows where it is until it is read
func (a *Agent) SteerMessage(ctx context.Context, id, text string) (string, error) {
	if text = strings.TrimSpace(text); text == "" {
		return "", errors.New("Usage: /steer <message>")
	}
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	if err := a.blocked(ctx, r); err != nil {
		return "", err
	}
	by, _ := ctx.Value(sentByKey{}).(sentBy)
	from := byline{author: by.author}
	if a.steerAll(ctx, r, text, false, by.platform, by.asker.ID, from) {
		return steeredNote(text), nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.release()
	r.push(queued{text: text, admission: a.admit(r, text, from), platform: by.platform, asker: by.asker, byline: from,
		viewer: by.window && len(r.life.clients) > 0})
	r.publishQueue()
	if err := a.kick(r); err != nil {
		return "", err
	}
	return "No reply is running, so your message is sent as a new one: “" + strs.Line(text) + "”.", nil
}
