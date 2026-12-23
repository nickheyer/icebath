package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/delegation"
	delegationconfig "github.com/lotekrelay/icebath/v2/internal/delegation/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Agents handles /agents commands to list active agents and background processes, pause or resume subagents, or report delegation status.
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
		// Unblock any pending auto-resumes held by the pause.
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
	if a.terminal != nil && a.terminal.Jobs != nil {
		for _, view := range a.terminal.Jobs.Views("") {
			// Include only running processes belonging to this session's profile.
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

// listed formats running background delegation units for profile.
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

// delegationStatus formats subagent pause state, nesting and concurrency limits, and failed subagents.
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

// Delegation command argument constants.
const (
	delegationUsage = "[name] [now]"
	delegationNow   = "now"
)

// Delegation handles /delegation commands to list methods or configure the profile or session delegation backend.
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
	// A bare "now" selects a method only if a matching backend exists.
	if len(words) == 1 && strings.EqualFold(words[0], delegationNow) {
		if _, named := a.delegation.BackendOf(settings, delegationNow); !named {
			return "", errors.New("Specify the method to switch to: /delegation <name> now. /delegation lists them.")
		}
	}
	return a.SetDelegationMethod(ctx, settings, id, words[0], len(words) == 2)
}

// methodList formats available and unavailable delegation methods for /delegation.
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

// DelegationMethods lists available and unavailable delegation methods for cfg's profile.
func (a *Agent) DelegationMethods(cfg *config.Config) []delegation.Info {
	return a.delegation.List(cfg)
}

// SetDelegationMethod updates the profile default delegation backend and optionally applies it to session immediately.
func (a *Agent) SetDelegationMethod(ctx context.Context, cfg *config.Config, session, name string, now bool) (string, error) {
	profile := a.config.In(cfg.Profile())
	if name = strings.TrimSpace(name); name == "" {
		return "", errors.New("Specify the method subagents should run with. /delegation lists them.")
	}
	// Preserve variable references verbatim while validating against the expanded target.
	if !config.Referencing(name) {
		name = strings.ToLower(name)
	}
	method, _ := profile.Expanded(name).(string)
	method = cmp.Or(strings.ToLower(strings.TrimSpace(method)), delegation.Default)
	// Look up the active run to check subagent status or current method.
	r := a.here(session)
	if now {
		if session == "" {
			return "", errors.New("Specify the session that should switch now.")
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
			return "", errors.New("A subagent stays on the method it started with, so it cannot switch now. Type /delegation " + name +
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
	// No session override needed if the session already inherits or uses this method.
	case delegation.Configured(a.ownSettings(r)) == method:
		return "Method is now " + title + " in this session and new sessions.", nil
	case subagent:
		return "Method is now " + title + " for new sessions. This subagent stays on the method it started with.", nil
	case !now:
		return "Method is now " + title + " for new sessions. Type /delegation " + name + " now to use it in this session too.", nil
	}
	if err := a.keepOwn(ctx, r, map[string]any{delegationconfig.Backend: name}); err != nil {
		return "", err
	}
	return "Method is now " + title + " in this session and new sessions. Takes effect from your next message.", nil
}

// Stop cancels active subagents and background delegations for session, returning the count stopped.
func (d delegates) Stop(session string) int {
	stopped := d.async.stop(session)
	for _, c := range d.owned(d.ctx, session) {
		if c.interrupt("You stopped it with /stop.") {
			stopped++
		}
	}
	return stopped
}

// sentBy captures command caller attribution from the source surface.
type sentBy struct {
	asker approvals.Asker
	// Cleaned author metadata (zero for local window input).
	author   tools.Author
	platform string
	window   bool
	stand    standing
	// Command limits the sender runs under and the chat app the command is judged as coming from, which a command run from inside this
	// one keeps (writing.commands, writing.derived and writing.app).
	commands []string
	derived  bool
	app      string
	// surface is where the command came from, which the target of a quick command claims the session for in the quick command's
	// place (writing.claims).
	surface string
	// claims is the claim the command makes on the session as it is known to run (claiming), or nil for a command that claims nothing.
	claims *claiming
	// Where the command's answer goes, which the target of a quick command answers to in place of the quick command, as the target
	// would have if the sender had typed it (quick.go).
	answer answerTo
	// The single-query flags the command runs its prompts under (finite.go).
	finite, launched bool
	// True when the command came from a chat app that shows a question as choices to tap (writing.picks), so a bare command offers
	// its values that way.
	picks bool
}

type sentByKey struct{}

// Picks reports whether the command running in ctx came from a chat app that shows a question as choices to tap, so a bare /model,
// /reasoning, /fast or /personality offers its values as one instead of saying the current value.
func (a *Agent) Picks(ctx context.Context) bool {
	by, _ := ctx.Value(sentByKey{}).(sentBy)
	return by.picks
}

// standing is what the sender of a command may do to the session as a whole: whether the command came from a chat at all, whether
// its sender is an admin there (gateway Said.Admin), whether nobody is there to answer for it (absent: a run scheduled from a chat or a
// message another bot relayed), and why they may not lower a protection of the whole session (gateway Said.Guarded, scheduledGuard for
// an absent sender, empty when they may). A command run from inside another one, such as the target of a quick command, keeps the
// outer command's standing.
type standing struct {
	chat, admin, absent bool
	guarded             string
}

// absentSender reports whether the command running in ctx was sent for someone who is not there: a run scheduled from a chat or a
// message another bot relayed (Agent.absent).
func absentSender(ctx context.Context) bool {
	by, _ := ctx.Value(sentByKey{}).(sentBy)
	return by.stand.absent
}

// SteerMessage handles /steer by injecting guidance into the active reply and subagents, or queuing a new message if idle.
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
		return takenWords(lang.Of(ctx), agentv1.NoticeKind_NOTICE_KIND_STEERED, text), nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.release()
	r.push(queued{text: text, admission: a.admit(r, text, from), platform: by.platform, asker: by.asker, byline: from,
		viewer: by.window && len(r.life.clients) > 0 && a.answerable(r, server.RequestApproval)})
	r.publishQueue()
	if err := a.kick(r); err != nil {
		return "", err
	}
	return "No reply is running, so your message is sent as a new one: “" + strs.Line(text) + "”.", nil
}
