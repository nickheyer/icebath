package security

import (
	"context"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	shellconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type checks struct {
	shell *hooks.Registrant
}

// Register registers security checks for shell hooks, hook folders, and outbound webhooks.
func Register(registry *security.Registry, shell *hooks.Registrant) {
	registry.Register(checks{shell: shell})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "hooks.accept", Title: "Auto-approved shell hooks", Run: accept},
		{Name: "hooks.scripts", Title: "Shell hook script permissions", Run: c.scripts},
		{Name: "hooks.posts", Title: "Unencrypted outbound webhooks", Run: c.posts},
		{Name: "hooks.folders", Title: "Writable hook folders", Run: c.folders},
	}
}

// folders reports hook folders and referenced scripts writable by other users.
func (c checks) folders(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !cfg.GetBool(shellconfig.Folders) {
		return nil, nil
	}
	var paths []string
	for _, root := range hooks.Roots(cfg) {
		if fsx.IsDir(root) {
			paths = append(paths, root)
		}
	}
	for _, f := range c.shell.Folders(cfg) {
		paths = append(paths, f.Dir)
		paths = append(paths, f.Folder.Files...)
	}
	var out []security.Finding
	for _, path := range paths {
		reach, err := security.Others(path)
		if err != nil || !reach.Write {
			continue
		}
		out = append(out, security.Finding{Key: path, Severity: security.High,
			Title: "Others can write to " + path + ", which runs hook folders",
			About: reach.Subject() + " can modify " + path + ". Anyone with write access can add or edit hook scripts that run as your user " +
				"once approved or while Automatic approval is on.",
			Fix:     "Restrict write access on " + path + " to your user only.",
			Repairs: "Removes write permissions from everyone else on " + path + ".",
			Repair: func(context.Context) (string, error) {
				if err := security.Unwritable(path); err != nil {
					return "", err
				}
				return "Restricted write permissions on " + path + " to your user.", nil
			}})
	}
	return out, nil
}

// accept warns when auto-accept allows shell hooks in config to execute without explicit approval.
func accept(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !cfg.GetBool(shellconfig.AutoAccept) {
		return nil, nil
	}
	finding := security.Finding{Severity: security.High, Title: "Shell hooks run without explicit approval",
		About: "Automatic approval is on, so any shell hook written into config (including by file tools) runs as your user automatically.",
		Fix: "Turn off Automatic approval with " + hooks.Slash("auto-accept", "off") + ", then approve each hook with " +
			hooks.Slash("allow", "<event>", "<command>") + "."}
	_, setting, _ := cfg.Setting(shellconfig.AutoAccept)
	if source, variable := cfg.Source(setting); source == config.FromEnvironment {
		finding.Fix = "Unset " + variable + " in the environment, then approve each hook with " + hooks.Slash("allow", "<event>", "<command>") +
			"."
		return []security.Finding{finding}, nil
	}
	finding.Repairs = "Turns off Automatic approval so hooks require explicit approval."
	finding.Repair = func(context.Context) (string, error) {
		if err := cfg.Set(shellconfig.AutoAccept, false); err != nil {
			return "", err
		}
		return "Automatic approval is off. Shell hooks require explicit approval.", nil
	}
	return []security.Finding{finding}, nil
}

// scripts reports configured shell hook scripts writable by other users.
func (c checks) scripts(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	views, _, err := c.shell.Overview(cfg)
	if err != nil {
		return nil, err
	}
	var seen []string
	var out []security.Finding
	for _, view := range views {
		path := hooks.Script(view.Command)
		if path == "" || slices.Contains(seen, path) {
			continue
		}
		seen = append(seen, path)
		reach, err := security.Others(path)
		if err != nil || !reach.Write {
			continue
		}
		out = append(out, security.Finding{Key: path, Severity: security.High, Title: "Others can modify a shell hook script",
			About:   reach.Subject() + " can modify " + path + ", which a " + view.Event + " hook executes as your user.",
			Fix:     "Restrict write access on " + path + " to your user only.",
			Repairs: "Removes write permissions from everyone else on " + path + ".",
			Repair: func(context.Context) (string, error) {
				if err := security.Unwritable(path); err != nil {
					return "", err
				}
				return "Restricted write permissions on " + path + " to your user.", nil
			}})
	}
	return out, nil
}

// posts reports outbound webhooks configured with unencrypted HTTP URLs.
func (c checks) posts(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, target := range c.shell.Targets(cfg) {
		if !security.Cleartext(target.URL) {
			continue
		}
		out = append(out, security.Finding{Key: target.Key, Severity: security.Medium,
			Title: "Agent events are sent unencrypted to " + security.Shown(target.Address),
			About: "This webhook sends agent activity, including commands and inputs, over plain HTTP where network observers can intercept it.",
			Fix:   "Give it an https:// address with " + hooks.Slash("webhook", "set", target.Key, "address", "<url>") + "."})
	}
	return out, nil
}
