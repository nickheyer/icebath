package security

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	codexapptransport "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
	"github.com/nickheyer/icebath/v2/internal/security"
)

type checks struct {
	codex *codexapptransport.Codex
}

// What lets the Codex program do more than the person sees: commands it runs with no sandbox or without asking, commands that reach the
// network unasked, and a program of it others may swap; and the release of it the audit looks up flaws of
func Register(registry *security.Registry, codex *codexapptransport.Codex) {
	registry.Register(checks{codex: codex})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "codexapp.sandbox", Title: "What Codex runs unasked", Run: c.sandbox},
		{Name: "codexapp.program", Title: "The Codex program", Run: c.program},
	}
}

// Sets a setting of the Codex app and says what it does now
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
			Title: "Codex runs any command with no sandbox and without asking",
			About: "Sandbox of the Codex app is Full access and Asks is Never, so a command Codex decides on, or one a page or file it reads " +
				"talks it into, changes or sends anything your user can reach, and nobody sees it first.",
			Fix:     "Set Sandbox in /codexapp to Workspace, or Asks to When it needs to.",
			Repairs: "Sets Sandbox of the Codex app to Workspace.",
			Repair:  set(cfg, codexappconfig.Sandbox, codexappconfig.Workspace, "Codex writes only in the folder of the session now, unless you allow more.")})
	case sandbox == codexappconfig.FullAccess:
		out = append(out, security.Finding{Key: "unsandboxed", Severity: security.Medium, Title: "Codex runs commands with no sandbox",
			About: "Sandbox of the Codex app is Full access, so every command you allow, or one Codex runs without asking as Asks lets it, " +
				"reaches every file and service your user can.",
			Fix:     "Set Sandbox in /codexapp to Workspace, so Codex asks before it reaches beyond the folder of the session.",
			Repairs: "Sets Sandbox of the Codex app to Workspace.",
			Repair:  set(cfg, codexappconfig.Sandbox, codexappconfig.Workspace, "Codex writes only in the folder of the session now, unless you allow more.")})
	}
	if sandbox == codexappconfig.Workspace && cfg.GetBool(codexappconfig.Network) && asks == codexappconfig.Never {
		out = append(out, security.Finding{Key: "network", Severity: security.Medium, Title: "Codex's commands reach the network unasked",
			About: "Network of the Codex app is on and Asks is Never, so a command Codex runs can send what is in the folder of the session " +
				"anywhere, and nobody sees it first.",
			Fix:     "Turn Network off in /codexapp, or set Asks to When it needs to.",
			Repairs: "Turns Network of the Codex app off.",
			Repair:  set(cfg, codexappconfig.Network, false, "Codex's commands reach no network now unless you allow it.")})
	}
	return out, nil
}

// Whether others can swap the Codex program the providers on the Codex app run, as it runs as the person
func (c checks) program(ctx context.Context, cfg *config.Config) ([]security.Finding, error) {
	if len(c.codex.Providers(cfg)) == 0 {
		return nil, nil
	}
	standing := c.codex.Standing(ctx, cfg, true)
	if strings.TrimSpace(standing.Program) == "" {
		return nil, nil
	}
	return security.Swappable(standing.Program, "", "the Codex program")
}

// The release of Codex the providers on the Codex app run, as npm names it, which OSV keeps the flaws of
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
		component.Fix = "Update Codex in /programs."
	} else {
		component.Fix = "Update Codex with the tool that installed " + standing.Program + "."
	}
	return []security.Component{component}, nil
}
