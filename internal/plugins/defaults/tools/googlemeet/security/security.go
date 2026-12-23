package security

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	meetconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

type checks struct{}

// Register adds Google Meet privacy and access security checks.
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "meet.announce", Title: "Google Meet bot chat announcement", Run: announce},
		{Name: "meet.chats", Title: "Google Meet access from chat apps", Run: chats},
		{Name: "meet.signin", Title: "Google Meet bot account sign-in", Run: signin},
	}
}

// Flags profiles where the bot transcribes calls without posting a chat announcement.
func announce(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !meet.Used(cfg) || cfg.GetBool(meetconfig.Announce) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "The Google Meet bot transcribes calls without announcing it",
		About: "The bot transcribes calls from live captions without posting a chat notice. " +
			"Recording participants without notice may be unlawful.",
		Fix:     "Enable Announce in Google Meet settings, or notify participants in each call.",
		Repairs: "Enable Announce under Google Meet.", Repair: func(context.Context) (string, error) {
			if err := cfg.Set(meetconfig.Announce, true); err != nil {
				return "", err
			}
			return "Enabled chat announcements when the bot joins a call.", nil
		}}}, nil
}

// Flags profiles where chat app users can control the Google Meet bot.
func chats(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !meet.Used(cfg) || !cfg.GetBool(meetconfig.FromChats) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Low, Title: "Chat app users can control the Google Meet bot",
		About: "Users permitted to run /meet in a chat app can join calls, speak, and read transcripts using this profile's bot " +
			"and its signed-in Google account.",
		Fix:     "Restrict /meet access in chat app settings, or disable From chat apps under Google Meet.",
		Repairs: "Disable From chat apps under Google Meet.", Repair: func(context.Context) (string, error) {
			if err := cfg.Set(meetconfig.FromChats, false); err != nil {
				return "", err
			}
			return "Disabled bot control from chat apps; chat users can only view call status.", nil
		}}}, nil
}

// Flags profiles with a persistent Google sign-in in the bot browser.
func signin(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	signed, _ := meet.Signed(cfg)
	if !signed {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Low, Title: "The Google Meet bot's browser is signed in to Google",
		About: "The bot joins calls with this Google account. The browser profile stores credentials that grant access to " +
			"the account's mail, files, and calendar.",
		Fix: "Use a dedicated Google account for the bot, or run /meet signout to clear the session."}}, nil
}
