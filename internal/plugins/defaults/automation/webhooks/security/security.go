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
		{Name: "webhooks.unsigned", Title: "Unsigned webhooks", Run: c.unsigned},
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
			fix = "GitLab sends its token in plain text. Keep the listener behind HTTPS so it can't be read in transit, and rotate the secret if " +
				"it ever appeared in a log."
		case hooksig.Icebath:
			fix = "icebath's shell hooks that post to it also sign with a timestamp. Set its Signature to Generic, with a timestamp " +
				"in /webhooks."
		}
		out = append(out, security.Finding{Key: hook.Name, Severity: security.Low,
			Title: "Events for the webhook " + hook.Name + " can be replayed",
			About: "They are verified with " + named.Title + ", which has no timestamp, so an event captured in transit or in a log still verifies " +
				"when it is replayed.", Fix: fix})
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
	return []security.Finding{{Severity: security.Medium, Title: "The webhook listener accepts events from other computers over plain HTTP",
		About: "It listens at " + written + ", so the events services post, and what they ask the agent to do, cross the network " +
			"unencrypted, and anyone who reaches the address can post as often as the rate allows.",
		Fix: "Set the listener's Address to " + local + " and forward events to it with a tunnel or proxy that adds HTTPS. " +
			"Set Public to the tunnel or proxy address.",
		Repairs: "Sets the listener's Address to " + local + ", so only this computer, and a tunnel or proxy on it, can reach it.",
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
			About: "Any program on this computer, including a page open in a local browser, can post an event to it and start an agent run " +
				"with the posted content.",
			Fix: "Have the webhook check signatures in /webhooks and give the service that posts to it its secret."})
	}
	return out, nil
}
