package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"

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
		{Name: "autoprune", Usage: "[on|off|later]", Help: "Delete old sessions when the server starts", Run: c.autoprune},
		{Name: "discard", Usage: "[id...]", Help: "Unblock a session that icebath stopped mid-reply", Run: c.discard},
		{Name: "insights", Usage: insightsUsage, Help: "See how you used the agent lately", Run: c.insights},
	}
}

// /autoprune in a chat app: on and off are the shortcut to Delete old sessions, with the note its row gives, and later puts the question about
// a low disk off for a week. Alone it says in one line how things stand
func (c commands) autoprune(ctx context.Context, call *slash.Call) (string, error) {
	switch word := strings.ToLower(strings.TrimSpace(call.Argument)); word {
	case "on", "off":
		if err := c.config.Change(sessionsconfig.AutoPrune, word == "on"); err != nil {
			return "", fmt.Errorf("Delete old sessions was not changed. The error was: %s", strings.TrimSuffix(err.Error(), ".")+".")
		}
		return "Delete old sessions is now " + strs.OnOff(c.config.GetBool(sessionsconfig.AutoPrune)) + ". Takes effect after icebath restarts.", nil
	case "later":
		if err := sessions.Snooze(c.config); err != nil {
			return "", err
		}
		return "icebath asks again in a week if the disk is still low.", nil
	case "":
	default:
		return "", errors.New("/autoprune takes on, off or later.")
	}
	store, err := c.sessions.Current()
	if err != nil {
		return "", err
	}
	if !c.config.GetBool(sessionsconfig.AutoPrune) {
		return "Delete old sessions is Off." + sessions.DiskLine(ctx, store), nil
	}
	return fmt.Sprintf("Delete old sessions is On. Each time the server starts, it deletes the sessions unused for %s.%s",
		strs.Span(c.config.GetDuration(sessionsconfig.RetentionDays)), sessions.DiskLine(ctx, store)), nil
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
