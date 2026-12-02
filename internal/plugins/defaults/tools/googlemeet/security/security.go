package security

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	meetconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/nickheyer/icebath/v2/internal/security"
)

type checks struct{}

// What the bot does that others in a call or a chat may not expect: it writes down calls without saying so, people in chat apps send it
// into calls and read what was said, and its browser holds a Google sign-in
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "meet.announce", Title: "Whether the Meet bot says who it is", Run: announce},
		{Name: "meet.chats", Title: "Who sends the Meet bot into calls", Run: chats},
		{Name: "meet.signin", Title: "The Meet bot's Google sign-in", Run: signin},
	}
}

// A bot that writes down what everyone in a call says and never tells them so in the call
func announce(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !meet.Used(cfg) || cfg.GetBool(meetconfig.Announce) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "The Google Meet bot writes down calls without saying so",
		About: "The bot joins under its name and writes down what everyone says from the call's captions, and says nothing of it in the " +
			"call's chat. Recording people without telling them is unlawful in many places.",
		Fix:     "Turn on Say who it is under Google Meet in the settings, or tell the people in each call yourself.",
		Repairs: "Turns on Say who it is under Google Meet.", Repair: func(context.Context) (string, error) {
			if err := cfg.Set(meetconfig.Announce, true); err != nil {
				return "", err
			}
			return "The bot says in the call's chat who it is as it is let in, from now on.", nil
		}}}, nil
}

// People in chat apps who have the bot join calls, speak in them and read what was said
func chats(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !meet.Used(cfg) || !cfg.GetBool(meetconfig.FromChats) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Low, Title: "People in chat apps send the Google Meet bot into calls",
		About: "Whoever a chat app lets run /meet can have the bot join a call under this profile, speak there and read what was said in " +
			"it, its signed-in Google account too.",
		Fix:     "Limit who may run /meet in the access settings of each chat app, or turn off Join from chat apps under Google Meet.",
		Repairs: "Turns off Join from chat apps under Google Meet.", Repair: func(context.Context) (string, error) {
			if err := cfg.Set(meetconfig.FromChats, false); err != nil {
				return "", err
			}
			return "People in chat apps can only read how the bot's call stands now.", nil
		}}}, nil
}

// A Google account signed in to the bot's browser, which joins calls as that account and reaches whatever else it may
func signin(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	signed, _ := meet.Signed(cfg)
	if !signed {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Low, Title: "The Google Meet bot's browser is signed in to Google",
		About: "The bot joins calls as that Google account, and its browser profile, kept in the profile's folder, holds a sign-in that " +
			"reaches the account's mail, files and calendar.",
		Fix: "Sign the bot in to a Google account made for it alone. /meet signout forgets the sign-in."}}, nil
}
