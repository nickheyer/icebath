package server

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
)

// asking ranks the approval modes by how much they ask a person before a risky command: a lower rank asks less.
var asking = map[string]int{approvalsconfig.Off: 0, approvalsconfig.Smart: 1, approvalsconfig.Manual: 2}

// Loosens reports whether text, a command typed in session, would lower a protection for everyone the session answers
// (gateway.Loosener): /yolo, or /approvals --session with no mode or with off, while the session still asks before risky commands; or
// /approvals with a mode that asks less than the profile's current one, which reaches every session of the profile. A command's alias,
// another letter case and a chat app's /command@bot form are caught too. Turning a protection back on is never loosening.
func (c Chats) Loosens(ctx context.Context, session, text string) bool {
	a := c.Agent
	if a.slash == nil || a.approvals == nil {
		return false
	}
	word, argument, _ := slash.Split(strings.TrimSpace(text))
	word, _, _ = strings.Cut(word, "@")
	settings := a.loosening(ctx, session)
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
		return !a.approvals.Skips(session)
	case "approvals":
		mode, own := "", false
		for _, given := range strings.Fields(strings.ToLower(argument)) {
			switch given {
			case "--session":
				own = true
			case approvalsconfig.Manual, approvalsconfig.Smart, approvalsconfig.Off:
				mode = given
			}
		}
		switch {
		case own:
			return (mode == "" || mode == approvalsconfig.Off) && !a.approvals.Skips(session)
		case mode == "":
			return false
		}
		return asking[mode] < asking[approvals.Mode(settings)]
	}
	return false
}

// loosening returns the settings of session's profile for judging a typed command: the run's own when this process holds it, else the
// stored session's profile, else the default profile's.
func (a *Agent) loosening(ctx context.Context, session string) *config.Config {
	if r := a.here(session); r != nil {
		return a.config.In(r.profileName())
	}
	if store, err := a.store(); err == nil && session != "" {
		if stored, err := store.Get(ctx, session); err == nil && stored.GetProfile() != "" {
			return a.config.In(stored.GetProfile())
		}
	}
	return a.config
}

// Tighten turns approvals back on in session when the session skips them, and reports whether it did (gateway.Tightener). The
// gateway calls it when a session moves into a chat (a resume, a handoff, a thread branch) whose sender may not turn approvals off
// there, since the bypass is kept on the session and would otherwise follow it into a chat several people share. The session is
// loaded first, so a bypass stored with a session this process does not hold yet is turned off too, and the stored row keeps the
// change through the same path /yolo takes. A process started with approvals off for every session keeps them off: that was chosen
// for the whole process.
func (c Chats) Tighten(_ context.Context, session string) (bool, error) {
	a := c.Agent
	if a.approvals == nil || a.approvals.Launched() || session == "" {
		return false, nil
	}
	if _, err := a.run(session); err != nil {
		return false, err
	}
	if !a.approvals.Yolo(session) {
		return false, nil
	}
	if _, err := a.approvals.Skip(session, false); err != nil {
		return false, err
	}
	return true, nil
}
