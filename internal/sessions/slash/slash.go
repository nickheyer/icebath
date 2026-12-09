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
		{Name: "autoprune", Usage: "[on|off|later|status]", Help: "Delete old sessions when the server starts", Run: c.autoprune},
		{Name: "discard", Usage: "[id...]", Help: "Unblock a session that icebath stopped mid-reply", Run: c.discard},
		{Name: "insights", Usage: insightsUsage, Help: "See how you used the agent lately", Run: c.insights},
	}
}

// /autoprune in a chat app: on and off are the shortcut to Delete old sessions, with the note its row gives, and later puts the question about
// a low disk off for a week. Alone or with status it says in one line how things stand
func (c commands) autoprune(ctx context.Context, call *slash.Call) (string, error) {
	_, setting, _ := c.config.Setting(sessionsconfig.AutoPrune)
	_, every, _ := c.config.Setting(sessionsconfig.MinIntervalHours)
	from, variable := c.config.Source(setting)
	on := c.config.GetBool(sessionsconfig.AutoPrune)
	retention := c.config.GetDuration(sessionsconfig.RetentionDays)
	when := fmt.Sprintf("deletes the sessions unused for %s when it starts and once per %s while it runs", strs.Span(retention), every.Title)
	switch answer := sessions.PruneWord(call.Argument); answer {
	case sessions.PruneStatus:
	case sessions.PruneOn, sessions.PruneOff, sessions.PruneLater:
		// A value the administrator pins or an environment variable sets wins over the settings file, so no answer here would change it
		switch from {
		case config.FromManaged, config.FromEnvironment:
			return fmt.Sprintf("%s is %s, %s, so it can't be changed here.", setting.Title, strs.OnOff(on), chosen(from, variable)), nil
		}
		if answer == sessions.PruneLater {
			if err := sessions.Snooze(c.config); err != nil {
				return "", err
			}
			return "icebath asks again in a week if the disk is still low.", nil
		}
		enable := answer == sessions.PruneOn
		if err := c.config.Change(sessionsconfig.AutoPrune, enable); err != nil {
			return "", fmt.Errorf("%s was not changed. The error was: %s", setting.Title, strings.TrimSuffix(err.Error(), ".")+".")
		}
		if !enable {
			return setting.Title + " is now Off, and icebath won't ask about a low disk again. Takes effect after icebath restarts.", nil
		}
		return setting.Title + " is now On: the server " + when + ". Takes effect after icebath restarts.", nil
	default:
		return "", errors.New("/autoprune takes on, off, later or status.")
	}
	store, err := c.sessions.Current()
	if err != nil {
		return "", err
	}
	line := fmt.Sprintf("%s is %s, %s. ", setting.Title, strs.OnOff(on), chosen(from, variable))
	if on {
		line += "The server " + when
	} else {
		line += "When on, the server " + when
	}
	return line + reclaim(ctx, store, retention) + "." + sessions.DiskLine(ctx, store) + " /autoprune takes on, off or later.", nil
}

// chosen says who decides how a setting stands, by where its value comes from
func chosen(from config.Source, variable string) string {
	switch from {
	case config.FromManaged:
		return "as your administrator set it"
	case config.FromEnvironment:
		return "as the environment variable " + variable + " sets it"
	case config.FromFile:
		return "as you set it"
	}
	return "by default"
}

// reclaim says how many sessions a cleanup that keeps the retention takes now and how much of the store file they hold, weighed by the
// stored bytes of their messages, and nothing when the store can't tell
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
		return ", and no session is that old now"
	}
	return fmt.Sprintf(": %s now, about %s of the file", strs.Count(int(found.Prunable), "session"), strs.Size(float64(found.Bytes)))
}

// /discard ends the turns of the session that icebath cut short when it stopped mid-reply, those the ids after it name or every one, the
// way the Discard call of the sessions service does: each ends interrupted, its message is never sent again, and the transcript says the
// turn did not finish when it ended on the message or on a tool call with no result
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
		return "This session has no message that icebath lost when it stopped, so there is nothing to discard.", nil
	}
	lost := "the lost message was"
	if len(discarded) > 1 {
		lost = "the lost messages were"
	}
	return fmt.Sprintf("Discarded %s. The session works again, and %s not sent again.", strs.And(discarded), lost), nil
}
