package doctor

import (
	"context"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// stuck is how long an app may remain in Connecting before doctor flags it.
const stuck = 2 * time.Minute

type checks struct {
	gateway *gateway.Gateway
}

// Register registers chat app diagnostics: connection states, shared accounts across profiles, and failed chat summarizations.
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

// cleanup reports chats with consecutive pre-reply summarization failures.
func (c checks) cleanup(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	chats, err := c.gateway.Untidied(ctx, cfg)
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	for _, chat := range chats {
		out = append(out, doctor.Finding{Status: doctor.Warn,
			Text:   "Summarization failed " + strs.Count(chat.Failures, "time") + " in a row for " + chat.App + " chat " + chat.Chat,
			Detail: strs.Line(chat.Why), Key: "cleanup:" + chat.App + ":" + chat.Chat,
			Fix: "Check the summary model with /settings summaries, or send /new in the chat to start a fresh session."})
	}
	return out, nil
}

// apps checks enabled chat apps for missing settings, connection failures, stalled connections, or pending user actions.
// Apps enabled only by default without credentials are skipped as unconfigured.
func (c checks) apps(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	connected := 0
	for _, app := range c.gateway.Statuses(cfg.Profile()) {
		platform := app.Platform
		title, name := platform.Title, platform.Name
		if !app.Wanted {
			if gateway.Chosen(cfg, platform) {
				out = append(out, doctor.Finding{Status: doctor.Warn, Text: title + " is enabled but not configured", Key: "unset:" + name,
					Fix: "Configure " + title + " in /chatapps, or disable it there."})
			}
			continue
		}
		if !app.Here {
			continue
		}
		switch {
		case app.Note != "":
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: title + " requires user action", Detail: strs.Line(app.Note), Key: "waits:" + name,
				Fix: strs.Full(app.Note)})
		case app.State == gateway.Failed:
			profileName := cfg.Profile()
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: title + " cannot connect", Detail: strs.Line(app.Problem),
				Key: "failed:" + name, Fix: "Check " + title + " settings in /chatapps; icebath keeps retrying in the background.",
				Repair: func(context.Context) (string, error) {
					return "Reconnected " + title, c.gateway.Reconnect(profileName, name)
				}})
		case app.State == gateway.Connecting && !app.Since.IsZero() && time.Since(app.Since) > stuck:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: title + " has been connecting for " + strs.Span(time.Since(app.Since).Round(time.Second)),
				Detail: strs.Line(app.Problem), Key: "stuck:" + name, Fix: "Check network connectivity and " + title + " settings in /chatapps."})
		case app.State == gateway.Connected:
			connected++
		}
	}
	if connected > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(connected, "chat app", "is", "are") + " connected"})
	}
	return out, nil
}

// shared flags enabled chat apps that reuse the same account secret (such as a bot token) across profiles.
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
						Fix: "Use separate accounts for each profile in /chatapps, or disable " + app.Platform.Title + " in one of them. " +
							"Both connections currently compete for the same messages."})
					break
				}
			}
		}
	}
	return out, nil
}
