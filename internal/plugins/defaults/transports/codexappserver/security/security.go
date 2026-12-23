package security

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	codexappconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	codexapptransport "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

type checks struct {
	codex *codexapptransport.Codex
}

// Register registers Codex app sandbox, binary integrity, and vulnerability checks.
func Register(registry *security.Registry, codex *codexapptransport.Codex) {
	registry.Register(checks{codex: codex})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "codexapp.sandbox", Title: "Codex sandbox", Run: c.sandbox},
		{Name: "codexapp.program", Title: "Codex binary", Run: c.program},
	}
}

// set returns a repair callback updating a Codex app configuration key.
func set(cfg *config.Config, key string, value any, said string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		if err := cfg.Set(key, value); err != nil {
			return "", err
		}
		return said, nil
	}
}

func (c checks) sandbox(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	names := c.codex.Providers(cfg)
	if len(names) == 0 {
		return nil, nil
	}
	sandbox, asks := cfg.GetString(codexappconfig.Sandbox), cfg.GetString(codexappconfig.Asks)
	var out []security.Finding
	switch {
	case sandbox == codexappconfig.FullAccess && asks == codexappconfig.Never:
		out = append(out, security.Finding{Key: "unguarded", Severity: security.High,
			Title: "Codex runs commands without a sandbox or approval",
			About: "Codex app Sandbox is set to Full access and Approvals is set to Never, allowing any command or prompt-injected action " +
				"to modify or exfiltrate any file your user can access without confirmation.",
			Fix:     "Set Sandbox in /codexapp to Workspace, or Approvals to On request.",
			Repairs: "Sets Codex app Sandbox to Workspace.",
			Repair:  set(cfg, codexappconfig.Sandbox, codexappconfig.Workspace, "Codex now restricts writes to the session directory unless approved.")})
	case sandbox == codexappconfig.FullAccess:
		out = append(out, security.Finding{Key: "unsandboxed", Severity: security.Medium, Title: "Codex runs commands without a sandbox",
			About:   "Codex app Sandbox is set to Full access, so approved or auto-approved commands can access every file and service available to your user.",
			Fix:     "Set Sandbox in /codexapp to Workspace so Codex requests approval outside the session directory.",
			Repairs: "Sets Codex app Sandbox to Workspace.",
			Repair:  set(cfg, codexappconfig.Sandbox, codexappconfig.Workspace, "Codex now restricts writes to the session directory unless approved.")})
	}
	if sandbox == codexappconfig.Workspace && cfg.GetBool(codexappconfig.Network) && asks == codexappconfig.Never {
		out = append(out, security.Finding{Key: "network", Severity: security.Medium, Title: "Codex commands have unprompted network access",
			About:   "Codex app Network is enabled and Approvals is set to Never, allowing commands to send session files over the network without confirmation.",
			Fix:     "Disable Network in /codexapp, or set Approvals to On request.",
			Repairs: "Disables Codex app Network access.",
			Repair:  set(cfg, codexappconfig.Network, false, "Codex commands now require approval for network access.")})
	}
	return out, nil
}

// program checks whether the Codex binary can be replaced by unprivileged users.
func (c checks) program(ctx context.Context, cfg *config.Config) ([]security.Finding, error) {
	if len(c.codex.Providers(cfg)) == 0 {
		return nil, nil
	}
	standing := c.codex.Standing(ctx, cfg, true)
	if strings.TrimSpace(standing.Program) == "" {
		return nil, nil
	}
	return security.Swappable(standing.Program, "", "the Codex binary")
}

// Components reports the installed @openai/codex npm package version for OSV vulnerability scanning.
func (c checks) Components(ctx context.Context, cfg *config.Config) ([]security.Component, error) {
	if len(c.codex.Providers(cfg)) == 0 {
		return nil, nil
	}
	standing := c.codex.Standing(ctx, cfg, true)
	if standing.Version == "" {
		return nil, nil
	}
	component := security.Component{Ecosystem: "npm", Name: "@openai/codex", Version: standing.Version, Source: "the Codex app"}
	if standing.Managed {
		component.Fix, component.Slash = "Update Codex with /programs update "+codexappconfig.Name+".", "/programs update "+codexappconfig.Name
	} else {
		component.Fix = "Update Codex with the tool that installed " + standing.Program + "."
	}
	return []security.Component{component}, nil
}
