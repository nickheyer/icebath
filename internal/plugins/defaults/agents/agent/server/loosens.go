package server

import (
	"cmp"
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
)

// approvalsUsage is the argument syntax for /approvals shown in slash help.
const approvalsUsage = "[manual|smart|off|default] [--session] | [@profile] " + approvals.WordsUsage

// approvalsDefault resets an approval mode override (with --session it inherits the profile again, otherwise resets the profile
// to default). inherit and reset are aliases.
const approvalsDefault = approvals.DefaultWord

// approvalsAsk holds parsed arguments for /approvals.
type approvalsAsk struct {
	// session restricts the change to this session (--session).
	session bool
	// mode is manual, smart, or off, or empty when omitted or resetting to default.
	mode string
	// reset restores the default approval mode.
	reset bool
}

// named reports whether ask explicitly specifies a mode or reset instead of toggling.
func (k approvalsAsk) named() bool {
	return k.mode != "" || k.reset
}

// readApprovals parses /approvals arguments, returning false if an unrecognized token is given.
func readApprovals(argument string) (ask approvalsAsk, ok bool) {
	for _, word := range strings.Fields(strings.ToLower(argument)) {
		switch word {
		case "--session":
			ask.session = true
		case approvalsconfig.Manual, approvalsconfig.Smart, approvalsconfig.Off:
			ask.mode, ask.reset = word, false
		case approvalsDefault, "inherit", "reset":
			ask.mode, ask.reset = "", true
		default:
			return ask, false
		}
	}
	return ask, true
}

// asksLess reports whether ask would weaken command approvals in session according to approvals.Asking rank order.
// Session-scoped changes compare against the session's current effective mode (disabling approvals checks Skipping, matching /yolo,
// because a session-level off override persists across profile changes). Profile-scoped changes compare against the profile's own
// mode, which governs all sessions without an override. settings is the effective session config and profile is the profile config.
func (a *Agent) asksLess(settings, profile *config.Config, session string, ask approvalsAsk) bool {
	switch {
	case ask.session && (!ask.named() || ask.mode == approvalsconfig.Off):
		return !a.approvals.Skipping(settings, session)
	case ask.session:
		// Resetting returns the session to its configured approval mode.
		return approvals.Asking(cmp.Or(ask.mode, approvals.Mode(settings))) < approvals.Asking(a.approvals.EffectiveMode(settings, session))
	case ask.reset:
		return approvals.Asking(approvals.DefaultMode(profile)) < approvals.Asking(approvals.Mode(profile))
	case ask.mode != "":
		return approvals.Asking(ask.mode) < approvals.Asking(approvals.Mode(profile))
	}
	return false
}

// Loosens reports whether a slash command typed in session would relax protections (gateway.Loosener): /yolo while approvals are
// active, or /approvals reducing approval strictness for the session (--session) or the profile (asksLess). It handles command
// aliases, case variations, quick-command aliases, and /command@bot syntax. Re-enabling protections never counts as loosening.
func (c Chats) Loosens(ctx context.Context, session, text string) bool {
	a := c.Agent
	if a.slash == nil || a.approvals == nil {
		return false
	}
	word, argument, _ := slash.Split(strings.TrimSpace(text))
	word, _, _ = strings.Cut(word, "@")
	own, settings := a.loosening(ctx, session)
	command, argument, ok := a.slash.Command(settings, word+" "+argument)
	if !ok {
		return false
	}
	// A quick command that stands for another command is judged as the command it runs.
	if command.Own {
		raw, _ := settings.Get(agentconfig.QuickCommands).(map[string]any)
		if kind, deeper, ok := quickEntry(raw, command.Name); ok && kind == agentconfig.QuickAlias {
			target, err := a.quickTarget(settings, "/"+command.Name, deeper)
			if err != nil {
				return false
			}
			if command, argument, ok = a.slash.Command(settings, strings.TrimSpace(target+" "+argument)); !ok {
				return false
			}
		}
	}
	switch command.Name {
	case "yolo":
		return !a.approvals.Skipping(own, session)
	case "approvals":
		if words := a.approvals.Words(); words != nil && words.Answers(argument) {
			return words.Loosens(argument)
		}
		// An argument the command refuses changes nothing.
		ask, ok := readApprovals(argument)
		return ok && a.asksLess(own, settings, session, ask)
	}
	return false
}

// loosening returns the effective session settings (own) and base profile settings (profile) used to evaluate a command in session,
// preferring the active run, then the stored session's profile, and finally the default profile.
func (a *Agent) loosening(ctx context.Context, session string) (own, profile *config.Config) {
	if r := a.here(session); r != nil {
		return a.ownSettings(r), a.config.In(r.profileName())
	}
	if store, err := a.store(); err == nil && session != "" {
		if stored, err := store.Get(ctx, session); err == nil && stored.GetProfile() != "" {
			profile = a.config.In(stored.GetProfile())
			return profile, profile
		}
	}
	return a.config, a.config
}

// Tighten re-enables approvals on session if skipped, clears any session override weaker than the profile mode (such as smart
// on a manual profile), and asks runner registrants to revoke relaxed protections such as unattended writable folders on loops
// (gateway.Tightener). Stricter session overrides are preserved. The gateway calls this when moving a session into a shared or
// restricted chat so weakened session protections do not carry over. If the whole process launched with approvals disabled,
// process-wide bypass remains while schedule writable folders are still cleared.
func (c Chats) Tighten(ctx context.Context, session string) (gateway.Tightened, error) {
	a := c.Agent
	if session == "" {
		return gateway.Tightened{}, nil
	}
	r, err := a.run(session)
	if err != nil {
		return gateway.Tightened{}, err
	}
	var put gateway.Tightened
	if a.approvals != nil && !a.approvals.Launching(a.ownSettings(r)) {
		switch own := a.approvals.SessionMode(session); {
		case own == approvalsconfig.Off:
			if _, err := a.approvals.Skip(a.ownSettings(r), session, false); err != nil {
				return gateway.Tightened{}, err
			}
			put.Asks = true
		case own != "" && approvals.Asking(own) < approvals.Asking(approvals.Mode(a.ownSettings(r))):
			if _, err := a.approvals.SetSessionMode(a.ownSettings(r), session, ""); err != nil {
				return gateway.Tightened{}, err
			}
			put.Fewer = true
		}
	}
	if a.runner != nil {
		folders, err := a.runner.Tighten(ctx, a.config.In(r.profileName()), session)
		if err != nil {
			return put, err
		}
		put.Folders = folders
	}
	return put, nil
}
