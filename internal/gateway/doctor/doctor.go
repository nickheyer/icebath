package doctor

import (
	"context"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long a connection may stay in the connecting state before the doctor reports it as stuck
const stuck = 2 * time.Minute

type checks struct {
	gateway *gateway.Gateway
}

// Registers the chat app checks for the profile: the state of each connection, a bot account shared with another profile, and long
// chats that could not be shortened
func Register(host *doctor.Doctor, gw *gateway.Gateway) {
	host.Register(checks{gateway: gw})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "gateway.apps", Title: "Chat apps", Area: doctor.AreaChats, Order: 10, Run: c.apps},
		{Name: "gateway.shared", Title: "Chat apps shared by profiles", Area: doctor.AreaChats, Order: 11, Run: c.shared},
		{Name: "gateway.cleanup", Title: "Long chats", Area: doctor.AreaChats, Order: 12, Run: c.cleanup},
	}
}

// Profile chats where cleanup before a reply failed: the count of consecutive failures, and why the last attempt failed while the chat
// waits for the next attempt
func (c checks) cleanup(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	chats, err := c.gateway.Untidied(ctx, cfg)
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	for _, chat := range chats {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The " + chat.App + " chat " + chat.Chat + " could not be shortened " +
			strs.Count(chat.Failures, "time") + " in a row", Detail: strs.Line(chat.Why), Key: "cleanup:" + chat.App + ":" + chat.Chat,
			Fix: "Check the summary model with /settings summaries, or send /new in the chat to start it over."})
	}
	return out, nil
}

// Connection state for each chat app in use: turned on by the user without the settings it needs, failing, stuck connecting, or waiting
// for the user, for example to scan a code. Repair reconnects a failing app. An app that is only on by default and lacks settings is not
// set up, and the doctor skips it
func (c checks) apps(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	connected := 0
	for _, app := range c.gateway.Statuses(cfg.Profile()) {
		platform := app.Platform
		title, name := platform.Title, platform.Name
		if !app.Wanted {
			if gateway.Chosen(cfg, platform) {
				out = append(out, doctor.Finding{Status: doctor.Warn, Text: title + " is turned on but not set up", Key: "unset:" + name,
					Fix: "Give " + title + " what it needs to connect in /chatapps, or turn it off there."})
			}
			continue
		}
		if !app.Here {
			continue
		}
		switch {
		case app.Note != "":
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: title + " waits on you", Detail: strs.Line(app.Note), Key: "waits:" + name,
				Fix: strs.Full(app.Note)})
		case app.State == gateway.Failed:
			profileName := cfg.Profile()
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: title + " can't connect", Detail: strs.Line(app.Problem),
				Key: "failed:" + name, Fix: "Check the " + title + " settings in /chatapps. icebath keeps retrying meanwhile.",
				Repair: func(context.Context) (string, error) {
					return "Reconnected " + title, c.gateway.Reconnect(profileName, name)
				}})
		case app.State == gateway.Connecting && !app.Since.IsZero() && time.Since(app.Since) > stuck:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: title + " has been connecting for " + strs.Span(time.Since(app.Since).Round(time.Second)),
				Detail: strs.Line(app.Problem), Key: "stuck:" + name, Fix: "Check the network and the " + title + " settings in /chatapps."})
		case app.State == gateway.Connected:
			connected++
		}
	}
	if connected > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(connected, "chat app", "is", "are") + " connected"})
	}
	return out, nil
}

// Chat apps connected with the same secret as in another profile, for example a bot token. Both connections then compete for the same
// messages
func (c checks) shared(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	names, err := profile.Names(cfg)
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	for _, app := range c.gateway.Statuses(cfg.Profile()) {
		if !app.Wanted {
			continue
		}
		section, ok := cfg.Section(gatewayconfig.Platform(app.Platform.Name))
		if !ok {
			continue
		}
		var secrets []string
		for _, setting := range section.Settings {
			if setting.Secret {
				secrets = append(secrets, setting.Key)
			}
		}
		for _, other := range names {
			if other == cfg.Profile() {
				continue
			}
			theirs := cfg.In(other)
			if !gateway.Wanted(theirs, app.Platform) {
				continue
			}
			for _, key := range secrets {
				mine := strings.TrimSpace(cfg.GetString(key))
				if mine != "" && mine == strings.TrimSpace(theirs.GetString(key)) {
					out = append(out, doctor.Finding{Status: doctor.Warn, Text: app.Platform.Title + " uses the same account as profile " + other,
						Detail: key, Key: "shared:" + app.Platform.Name + ":" + other,
						Fix: "Give one of the two profiles a separate account in /chatapps, or turn " + app.Platform.Title + " off there. " +
							"Both connections currently compete for the same account's messages."})
					break
				}
			}
		}
	}
	return out, nil
}
