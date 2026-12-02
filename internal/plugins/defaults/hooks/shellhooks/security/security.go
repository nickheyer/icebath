package security

import (
	"context"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type checks struct {
	shell *hooks.Registrant
}

// What makes the shell hooks of a profile unsafe: hooks that run with nobody allowing them, scripts others can change, and events posted
// where others read them
func Register(registry *security.Registry, shell *hooks.Registrant) {
	registry.Register(checks{shell: shell})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "hooks.accept", Title: "Hooks nobody allowed", Run: accept},
		{Name: "hooks.scripts", Title: "Scripts of shell hooks", Run: c.scripts},
		{Name: "hooks.posts", Title: "Where events are posted", Run: c.posts},
		{Name: "hooks.folders", Title: "Hook folders others can change", Run: c.folders},
	}
}

// Hooks folders, hook folders and the files they run that others can change: whoever may write there drops in a folder or changes a command
// that runs as the person once it is allowed, or at once while Run without asking is on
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
		out = append(out, security.Finding{Key: path, Severity: security.High, Title: "Others can change " + path + ", which hook folders run from",
			About: reach.Subject() + " may change " + path + ". Whoever writes there can drop in a hook folder or change what one runs, and it " +
				"runs as you on the agent's events once it is allowed, or at once while Run without asking is on.",
			Fix: "Let only you change " + path + ".", Repairs: "Takes the right to change " + path + " away from everyone but you.",
			Repair: func(context.Context) (string, error) {
				if err := security.Unwritable(path); err != nil {
					return "", err
				}
				return "Only you may change " + path + " now.", nil
			}})
	}
	return out, nil
}

// Whether every shell hook the settings name runs without being allowed: whatever writes a hook into the settings, a tricked agent's file
// tool or a settings file copied in among them, runs its command as the person on every event
func accept(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !cfg.GetBool(shellconfig.AutoAccept) {
		return nil, nil
	}
	finding := security.Finding{Severity: security.High, Title: "Shell hooks run without anyone allowing them",
		About: "Run without asking is on, so a hook that anything writes into the settings, the agent's own file tools among them, runs its " +
			"command as you on every event it names.",
		Fix: "Turn Run without asking off in /hooks, and allow each hook yourself."}
	_, setting, _ := cfg.Setting(shellconfig.AutoAccept)
	if source, variable := cfg.Source(setting); source == config.FromEnvironment {
		finding.Fix = "Take " + variable + " out of the environment icebath starts in, and allow each hook yourself in /hooks."
		return []security.Finding{finding}, nil
	}
	finding.Repairs = "Turns Run without asking off, so hooks run once you allow each."
	finding.Repair = func(context.Context) (string, error) {
		if err := cfg.Set(shellconfig.AutoAccept, false); err != nil {
			return "", err
		}
		return "Each shell hook waits for you to allow it now.", nil
	}
	return []security.Finding{finding}, nil
}

// Scripts of the shell hooks of the profile that others can change: the hook runs what such a script holds as the person on every event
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
		out = append(out, security.Finding{Key: path, Severity: security.High, Title: "Others can change the script a shell hook runs",
			About: reach.Subject() + " may change " + path + ", which a hook of " + view.Event + " runs as you each time it fires.",
			Fix:   "Let only you change " + path + ".", Repairs: "Takes the right to change " + path + " away from everyone but you.",
			Repair: func(context.Context) (string, error) {
				if err := security.Unwritable(path); err != nil {
					return "", err
				}
				return "Only you may change " + path + " now.", nil
			}})
	}
	return out, nil
}

// Addresses agent events are posted to over plain HTTP on another computer: what the events tell of the work, and the signature of each,
// cross the network where others read them
func (c checks) posts(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, target := range c.shell.Targets(cfg) {
		if !security.Cleartext(target.URL) {
			continue
		}
		out = append(out, security.Finding{Key: target.Key, Severity: security.Medium,
			Title: "Agent events are posted unencrypted to " + security.Shown(target.Address),
			About: "The webhook posts what the agent does, the commands it runs and the text it reads among it, over plain HTTP to another " +
				"computer, where others on the network read it.",
			Fix: "Post to an address that starts with https in the webhooks of /hooks."})
	}
	return out, nil
}
