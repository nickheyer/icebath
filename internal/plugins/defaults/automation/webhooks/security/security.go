package security

import (
	"cmp"
	"context"
	"net"
	"strings"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webhooksconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/server"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/pkg/hooksig"
)

type checks struct {
	hooks *server.Service
}

// Register adds security checks for webhook listener exposure, unsigned webhooks, and replayable signatures.
func Register(registry *security.Registry, hooks *server.Service) {
	registry.Register(checks{hooks: hooks})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "webhooks.exposed", Title: "Webhook listener exposure", Global: true, Run: listener},
		{Name: "webhooks.unsigned", Title: "Unsigned webhooks", Run: c.unsigned},
		{Name: "webhooks.replayable", Title: "Webhooks open to replay", Run: c.replayable},
	}
}

// replayable flags webhooks using signature schemes without timestamps, which allow captured payloads to be replayed.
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
		// Non-HTTP webhook kinds (e.g., Microsoft Graph) receive events internally rather than over the HTTP listener.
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
		fix := "Update the sender to include " + hooksig.TimestampHeader + " and sign with " + hooksig.SignatureV2Header +
			", then run /webhooks sign " + hook.Name + " and set scheme=generic with /webhooks edit " + hook.Name + "."
		switch named.Name {
		case hooksig.GitLab:
			fix = "GitLab sends its secret token in plain text. Put the listener behind HTTPS so it cannot be intercepted in transit, " +
				"and rotate the secret with /webhooks rotate " + hook.Name + " if it ever appeared in a log."
		case hooksig.Icebath:
			fix = "icebath shell hooks can also sign with a timestamp. Run /webhooks edit " + hook.Name + " scheme=generic."
		}
		out = append(out, security.Finding{Key: hook.Name, Severity: security.Low,
			Title: "Events for webhook " + hook.Name + " can be replayed",
			About: "Events are verified with " + named.Title + ", which lacks a timestamp, so a captured payload still verifies when replayed.",
			Fix:   fix})
	}
	return out, nil
}

// listener flags when the shared HTTP listener is bound to a non-loopback address over plain HTTP.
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
	return []security.Finding{{Severity: security.Medium, Title: "Webhook listener accepts unencrypted remote HTTP requests",
		About: "Listening on " + written + " exposes incoming webhook payloads and prompts over unencrypted HTTP and allows remote " +
			"callers up to the rate limit.",
		Fix: "Bind Address to " + local + " and forward requests through an HTTPS tunnel or reverse proxy. " +
			"Set Public URL to the external HTTPS URL.",
		Repairs: "Binds Address to " + local + " so only local processes or a local tunnel/proxy can connect.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(webhooksconfig.Address, local); err != nil {
				return "", err
			}
			return "The listener moves to " + local + ".", nil
		}}}, nil
}

// unsigned flags active webhooks configured to accept unsigned payloads.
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
			Title: "Webhook " + hook.Name + " accepts unsigned events",
			About: "Any local process, including scripts in a local browser tab, can post an event and trigger an agent run.",
			Fix:   "Run /webhooks edit " + hook.Name + " unsigned=no to verify signatures, then configure the secret on the sender."})
	}
	return out, nil
}
