package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	sessionsserver "github.com/nickheyer/icebath/v2/internal/sessions/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type commands struct {
	config   *config.Config
	sessions *sessions.Sessions
}

func Register(registry *slash.Slash, cfg *config.Config, s *sessions.Sessions) {
	registry.Register(commands{config: cfg, sessions: s})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "autoprune", Usage: "[on|off|later|status]", Help: "Delete old sessions at server startup", Run: c.autoprune},
		{Name: "discard", Usage: "[id...]", Help: "Clear interrupted turns blocking a session", Run: c.discard},
		{Name: "insights", Usage: insightsUsage, Help: "Summarize recent session usage and activity", Run: c.insights},
	}
}

// autoprune handles /autoprune: toggling automatic cleanup, snoozing low-disk prompts, or reporting status.
func (c commands) autoprune(ctx context.Context, call *slash.Call) (string, error) {
	_, setting, _ := c.config.Setting(sessionsconfig.AutoPrune)
	_, every, _ := c.config.Setting(sessionsconfig.MinIntervalHours)
	from, variable := c.config.Source(setting)
	on := c.config.GetBool(sessionsconfig.AutoPrune)
	retention := c.config.GetDuration(sessionsconfig.RetentionDays)
	when := fmt.Sprintf("deletes sessions unused for %s at startup and every %s while running", strs.Span(retention), every.Title)
	switch answer := sessions.PruneWord(call.Argument); answer {
	case sessions.PruneStatus:
	case sessions.PruneOn, sessions.PruneOff, sessions.PruneLater:
		// Managed or environment overrides cannot be changed from chat.
		switch from {
		case config.FromManaged, config.FromEnvironment:
			return fmt.Sprintf("%s is %s (%s), so it cannot be changed here.", setting.Title, strs.OnOff(on), chosen(from, variable)), nil
		}
		if answer == sessions.PruneLater {
			if err := sessions.Snooze(c.config); err != nil {
				return "", err
			}
			return "Low-disk reminders snoozed for one week.", nil
		}
		enable := answer == sessions.PruneOn
		if err := c.config.Change(sessionsconfig.AutoPrune, enable); err != nil {
			return "", fmt.Errorf("Failed to update %s: %s", setting.Title, strings.TrimSuffix(err.Error(), ".")+".")
		}
		if !enable {
			return setting.Title + " is now Off, and low-disk warnings are disabled. Takes effect after restart.", nil
		}
		return setting.Title + " is now On: server " + when + ". Takes effect after restart.", nil
	default:
		return "", errors.New("Usage: /autoprune [on|off|later|status]")
	}
	store, err := c.sessions.Current()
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
