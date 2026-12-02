package security

import (
	"cmp"
	"context"
	"net"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	webhooksconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/server"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/hooksig"
)

type checks struct {
	hooks *server.Service
}

// Where the webhooks of a profile take their events from: a listener other computers reach unencrypted, and webhooks that take events no
// signature proves
func Register(registry *security.Registry, hooks *server.Service) {
	registry.Register(checks{hooks: hooks})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "webhooks.exposed", Title: "Where webhooks are taken", Global: true, Run: listener},
		{Name: "webhooks.unsigned", Title: "Webhooks of no signature", Run: c.unsigned},
		{Name: "webhooks.replayable", Title: "Webhooks open to replay", Run: c.replayable},
	}
}

// Webhooks of the profile whose events came proved by a signature of the body alone, or by GitLab's token, which carries no time: whoever
// saw one such event, on the way or in a log, can send it again and start the same run again
func (c checks) replayable(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	hooks, _, err := c.hooks.Hooks(cfg)
	if err != nil {
		return nil, err
	}
	received, err := c.hooks.Events(cfg, "")
	if err != nil {
		return nil, err
	}
	var out []security.Finding
	for _, hook := range hooks {
		// A webhook of a kind whose events icebath carries itself, such as Microsoft Graph's, takes them from this computer alone
		if hook.Disabled || hook.Unsigned || hook.Kind != "" {
			continue
		}
		scheme := ""
		for _, r := range received {
			if r.Hook == hook.Name && r.Scheme != "" {
				scheme = r.Scheme
				break
			}
		}
		named, _ := hooksig.Named(cmp.Or(hook.Scheme, scheme))
		if !named.Replayable {
			continue
		}
		fix := "Have its sender add " + hooksig.TimestampHeader + " and sign with " + hooksig.SignatureV2Header + ", as How to sign in " +
			"/webhooks shows, then pick Generic, with a timestamp as its Signature."
		switch named.Name {
		case hooksig.GitLab:
			fix = "GitLab sends its token as it is. Keep the listener behind HTTPS so no one on the way reads it, and rotate the secret if a " +
				"log ever held it."
		case hooksig.Icebath:
			fix = "The shell hooks of icebath that post to it sign with a timestamp as well: pick Generic, with a timestamp as its Signature " +
				"in /webhooks."
		}
		out = append(out, security.Finding{Key: hook.Name, Severity: security.Low,
			Title: "Events of the webhook " + hook.Name + " can be sent again by whoever saw one",
			About: "They are proved by " + named.Title + ", which carries no time, so an event seen once on the way or in a log still matches " +
				"when it is sent again.", Fix: fix})
	}
	return out, nil
}

// Whether the one listener of this computer takes events on an address other computers reach: the events, and what the agent is asked to
// do with them, cross the network unencrypted, and anyone who reaches it can post to it as often as the rate allows
func listener(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	address := strings.TrimSpace(cfg.GetString(webhooksconfig.Address))
	if !cfg.GetBool(webhooksconfig.Enabled) || address == "" || !security.Listening(address) {
		return nil, nil
	}
	_, port, err := net.SplitHostPort(address)
	if err != nil || port == "" {
		_, port, _ = net.SplitHostPort(webhooksconfig.DefaultAddress)
	}
	local := "127.0.0.1:" + port
	written := strings.TrimSpace(cast.ToString(cfg.Written(webhooksconfig.Address)))
	return []security.Finding{{Severity: security.Medium, Title: "The listener of webhooks takes events from other computers over plain HTTP",
		About: "It listens at " + written + ", so the events services post, and what they ask the agent to do, cross the network " +
			"unencrypted, and anyone who reaches the address can post as often as the rate allows.",
		Fix: "Set Address of the listener to " + local + " and forward the events to it with a tunnel or a proxy that adds HTTPS, " +
			"giving that one's address as Public.",
		Repairs: "Sets Address of the listener to " + local + ", so only this computer, and a tunnel or proxy on it, reaches it.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(webhooksconfig.Address, local); err != nil {
				return "", err
			}
			return "The listener takes events at " + local + " once icebath starts again.", nil
		}}}, nil
}

// Webhooks of the profile that take events with no signature: any program of this computer can post one and start a run of the agent
func (c checks) unsigned(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	hooks, _, err := c.hooks.Hooks(cfg)
	if err != nil {
		return nil, err
	}
	var out []security.Finding
	for _, hook := range hooks {
		if !hook.Unsigned || hook.Disabled {
			continue
		}
		out = append(out, security.Finding{Key: hook.Name, Severity: security.Low,
			Title: "The webhook " + hook.Name + " takes events no signature proves",
			About: "Any program of this computer, a page open in a browser of it among them, can post an event to it and start a run " +
				"of the agent with what it posts.",
			Fix: "Have the webhook check signatures in /webhooks and give the service that posts to it its secret."})
	}
	return out, nil
}
