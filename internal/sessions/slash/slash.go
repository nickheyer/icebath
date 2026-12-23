package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	sessionsserver "github.com/lotekrelay/icebath/v2/internal/sessions/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type commands struct {
	config   *config.Config
	sessions *sessions.Sessions
	// tools names the files each tool call touched for /recap.
	tools *tools.Registry
	// verbs runs /storage and /search with the work of the session service.
	verbs *sessionsserver.Verbs
}

// Register adds the session commands to registry. told is the sessions host's own status, which /storage ends with, and verbs runs
// /storage and /search on the session service.
func Register(registry *slash.Slash, cfg *config.Config, s *sessions.Sessions, toolset *tools.Registry, told status.Registrant,
	verbs *sessionsserver.Verbs) {
	c := commands{config: cfg, sessions: s, tools: toolset, verbs: verbs}
	registry.Register(c)
	registry.Register(c.viewing(told))
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "autoprune", UiAction: slash.OpenView("autoprune"), Usage: "[on|off|later|status]", Help: "Delete old sessions at server startup", Run: c.autoprune},
		{Name: "discard", Usage: "[id...]", Help: "Clear interrupted turns blocking a session", Run: c.discard},
		{Name: "insights", UiAction: slash.OpenView("insights"), Usage: insightsUsage, Help: "Summarize recent session usage and activity", Run: c.insights},
		{Name: "recap", Help: "Summarize this session's recent turns, tools, and touched files", Run: c.recap},
		{Name: "repair", Usage: repairUsage, Help: "Find chat sessions that lost their routing or titles named after a skill, and fix them",
			Run: c.repair},
	}
}

// autoprune handles /autoprune: toggling automatic cleanup, snoozing low-disk prompts, or reporting status.
func (c commands) autoprune(ctx context.Context, call *slash.Call) (string, error) {
	cfg := c.config
	var arg string
	if call != nil {
		if call.Config != nil {
			cfg = call.Config
		}
		arg = call.Argument
	}
	_, setting, _ := cfg.Setting(sessionsconfig.AutoPrune)
	from, variable := cfg.Source(setting)
	on := cfg.GetBool(sessionsconfig.AutoPrune)
	retention := cfg.GetDuration(sessionsconfig.RetentionDays)
	interval := cfg.GetDuration(sessionsconfig.MinIntervalHours)
	when := fmt.Sprintf("deletes sessions unused for %s at startup", strs.Span(retention))
	if interval > 0 {
		when = fmt.Sprintf("deletes sessions unused for %s at startup and every %s while running", strs.Span(retention), strs.Span(interval))
	}
	switch answer := sessions.PruneWord(arg); answer {
	case sessions.PruneStatus:
	case sessions.PruneOn, sessions.PruneOff, sessions.PruneLater:
		// Managed or environment overrides cannot be changed from chat.
		switch from {
		case config.FromManaged, config.FromEnvironment:
			return fmt.Sprintf("%s is %s (%s), so it cannot be changed here.", setting.Title, strs.OnOff(on), chosen(from, variable)), nil
		}
		if answer == sessions.PruneLater {
			if err := sessions.Snooze(cfg); err != nil {
				return "", err
			}
			return "Low-disk reminders snoozed for one week.", nil
		}
		enable := answer == sessions.PruneOn
		if err := cfg.Change(sessionsconfig.AutoPrune, enable); err != nil {
			return "", fmt.Errorf("Failed to update %s: %s", setting.Title, strings.TrimSuffix(err.Error(), ".")+".")
		}
		if !enable {
			return setting.Title + " is now Off, and low-disk warnings are disabled. Takes effect after restart.", nil
		}
		return setting.Title + " is now On: server " + when + ". Takes effect after restart.", nil
	default:
		return "", errors.New("Usage: /autoprune [on|off|later|status]")
	}
	store, err := c.sessions.Of(cfg)
	if err != nil {
		return "", err
	}
	line := fmt.Sprintf("%s is %s (%s). ", setting.Title, strs.OnOff(on), chosen(from, variable))
	if on {
		line += "Server " + when
	} else {
		line += "When on, server " + when
	}
	return line + reclaim(ctx, store, retention) + "." + sessions.DiskLine(ctx, store) + " Usage: /autoprune [on|off|later].", nil
}

// chosen formats the configuration source description for display.
func chosen(from config.Source, variable string) string {
	switch from {
	case config.FromManaged:
		return "set by administrator"
	case config.FromEnvironment:
		return "set via " + variable
	case config.FromFile:
		return "set in config"
	}
	return "default"
}

// reclaim estimates how many sessions and bytes qualify for pruning under retention.
func reclaim(ctx context.Context, store sessions.Store, retention time.Duration) string {
	stats, err := store.Stats(ctx, "")
	if err != nil {
		return ""
	}
	found, err := sessions.Reclaimable(ctx, store, time.Now().Add(-retention), stats.GetBytes())
	switch {
	case err != nil:
		return ""
	case found.Prunable == 0:
		return ", and no sessions currently qualify"
	}
	return fmt.Sprintf(": %s eligible (~%s)", strs.Count(int(found.Prunable), "session"), strs.Size(float64(found.Bytes)))
}

// discard handles /discard, resolving interrupted turns in the current session so it can accept new messages.
func (c commands) discard(ctx context.Context, call *slash.Call) (string, error) {
	store, err := c.sessions.Current()
	if err != nil {
		return "", err
	}
	// Run the same conversation write guard as the Discard RPC so both entry points enforce identical permissions.
	if err := sessionsserver.Guard(ctx, c.sessions, store, call.SessionID); err != nil {
		return "", err
	}
	discarded, err := sessionsserver.DiscardTurns(ctx, store, call.SessionID, strings.Fields(call.Argument))
	if err != nil {
		return "", err
	}
	if len(discarded) == 0 {
		return "This session has no interrupted turns to discard.", nil
	}
	lost := "that input"
	if len(discarded) > 1 {
		lost = "those inputs"
	}
	return fmt.Sprintf("Discarded %s. The session is unblocked and will not retry %s.", strs.And(discarded), lost), nil
}

// recap handles /recap: a summary of the session's recent turns, tool use, and touched files read from the stored transcript, with no
// model call.
func (c commands) recap(ctx context.Context, call *slash.Call) (string, error) {
	if strings.TrimSpace(call.SessionID) == "" {
		return "", errors.New("Open a session first: /recap summarizes the session it is typed in.")
	}
	if strings.TrimSpace(call.Argument) != "" {
		return "", errors.New("Usage: /recap")
	}
	store, err := c.sessions.Current()
	if err != nil {
		return "", err
	}
	session, err := store.Get(ctx, call.SessionID)
	if err != nil {
		return "", err
	}
	cfg := call.Config
	if cfg == nil {
		cfg = c.config.In(session.GetProfile())
	}
	recap, err := sessionsserver.Recap(ctx, cfg, store, c.tools, session)
	if err != nil {
		return "", err
	}
	return recap.Text(session.GetId()), nil
}

// repairUsage lists the /repair jobs; each reports what it would change unless apply is given.
const repairUsage = "routing|titles [apply]"

// repair handles /repair: "routing" restores the chat identity of continuation sessions that lost it, and "titles" re-derives the
// titles of sessions titled after the skill they opened with. Both only report until apply is given.
func (c commands) repair(ctx context.Context, call *slash.Call) (string, error) {
	words := strings.Fields(strings.ToLower(call.Argument))
	if len(words) == 0 || len(words) > 2 || len(words) == 2 && words[1] != "apply" {
		return "", errors.New("Usage: /repair " + repairUsage)
	}
	var task sessionsv1.Task
	switch words[0] {
	case "routing":
		task = sessionsv1.Task_TASK_ORPHANS
	case "titles":
		task = sessionsv1.Task_TASK_RETITLE_SKILLS
	default:
		return "", errors.New("Usage: /repair " + repairUsage)
	}
	cfg := call.Config
	if cfg == nil {
		cfg = c.config
	}
	store, err := c.sessions.Current()
	if err != nil {
		return "", err
	}
	apply := len(words) == 2
	var lines []string
	err = store.Maintain(ctx, &sessionsv1.MaintainRequest{Task: task, DryRun: !apply, Profile: cfg.Profile()}, func(line string, _ sessions.Tone) {
		lines = append(lines, line)
	})
	if unneeded, ok := errors.AsType[*sessions.Unneeded](err); ok {
		return unneeded.Text, nil
	}
	if err != nil {
		return "", err
	}
	if !apply {
		lines = append(lines, "Nothing was changed. Run /repair "+words[0]+" apply to make these changes.")
	}
	return strings.Join(lines, "\n"), nil
}
