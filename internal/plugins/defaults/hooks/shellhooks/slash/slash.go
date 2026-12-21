package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	shellhooks "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/slash/views"
	"github.com/nickheyer/icebath/v2/internal/surface"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/display"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type commands struct {
	shell *shellhooks.Registrant
}

// Register adds /hooks (alias /hook) to registry.
func Register(registry *slash.Registry, shell *shellhooks.Registrant) {
	registry.Register(commands{shell: shell})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{
			Name:        "hooks",
			Aliases:     []string{"hook"},
			Usage:       "[@profile] [status | list | auto-accept [on|off|status] | folders [on|off|status] | add | add-webhook | test | check]",
			Help:        "Inspect shell hooks, hook folders, and webhooks, or toggle hook settings",
			Run:         c.hooks,
			Values:      c.values,
			LocalOnly:   true,
			Sessionless: true,
			UiAction:    slash.OpenView("hooks"),
		},
	}
}

func (c commands) hooks(ctx context.Context, call *slash.Call) (string, error) {
	named, rest := profile.Split(call.Argument)
	cfg := call.Config
	if named != "" {
		reached, err := views.Profile(ctx, cfg, named)
		if err != nil {
			return "", err
		}
		cfg = reached
	}
	trimmed := strings.TrimSpace(rest)
	head, tail, _ := strings.Cut(trimmed, " ")
	verb := strings.ToLower(strings.TrimSpace(head))
	tail = strings.TrimSpace(tail)
	switch verb {
	case "":
		call.Open(slash.OpenView("hooks").WithArgument(strings.TrimSpace(call.Argument)))
		return c.summary(cfg)
	case "status", "list":
		return c.summary(cfg)
	case "auto-accept", "auto_accept":
		return c.toggleAutoAccept(ctx, call, cfg, tail)
	case "folders":
		return c.toggleFolders(ctx, call, cfg, tail)
	case "add", "add-webhook", "test", "check":
		call.Open(slash.OpenView("hooks").WithArgument(strings.TrimSpace(call.Argument)))
		return c.summary(cfg)
	default:
		return "", errors.New("Usage: /hooks [@profile] [status | list | auto-accept [on|off|status] | folders [on|off|status]].")
	}
}

func (c commands) toggleAutoAccept(ctx context.Context, call *slash.Call, cfg *config.Config, arg string) (string, error) {
	now := cfg.GetBool(shellconfig.AutoAccept)
	if strings.EqualFold(arg, "status") || strings.EqualFold(arg, "show") {
		return "Automatic hook approval is " + onOff(now) + ".", nil
	}
	next, ok := display.Flag(arg, now)
	if !ok {
		return "", errors.New("Usage: /hooks auto-accept [on|off|toggle|status].")
	}
	if next {
		if !surface.IsLocal(call.Platform) {
			return "", errors.New("Only an icebath client or the command line can turn automatic hook approval on.")
		}
		if why := tools.GuardOf(ctx); why != "" {
			return "", errors.New("Cannot enable automatic hook approval here. " + strs.Full(why))
		}
	}
	if err := cfg.Change(shellconfig.AutoAccept, next); err != nil {
		return "", fmt.Errorf("Could not update automatic hook approval: %s", strs.Full(err.Error()))
	}
	return "Automatic hook approval is " + onOff(next) + ".", nil
}

func (c commands) toggleFolders(ctx context.Context, call *slash.Call, cfg *config.Config, arg string) (string, error) {
	now := cfg.GetBool(shellconfig.Folders)
	if strings.EqualFold(arg, "status") || strings.EqualFold(arg, "show") {
		return "Hook folders are " + onOff(now) + ".", nil
	}
	next, ok := display.Flag(arg, now)
	if !ok {
		return "", errors.New("Usage: /hooks folders [on|off|toggle|status].")
	}
	if next {
		if !surface.IsLocal(call.Platform) {
			return "", errors.New("Only an icebath client or the command line can turn hook folders on.")
		}
		if why := tools.GuardOf(ctx); why != "" {
			return "", errors.New("Cannot enable hook folders here. " + strs.Full(why))
		}
	}
	if err := cfg.Change(shellconfig.Folders, next); err != nil {
		return "", fmt.Errorf("Could not update hook folders: %s", strs.Full(err.Error()))
	}
	return "Hook folders are " + onOff(next) + ".", nil
}

func (c commands) summary(cfg *config.Config) (string, error) {
	accept := cfg.GetBool(shellconfig.AutoAccept)
	foldersOn := cfg.GetBool(shellconfig.Folders)
	views, targets, err := c.shell.Overview(cfg)
	if err != nil {
		return "", fmt.Errorf("Could not inspect hooks: %s", strs.Full(err.Error()))
	}
	folders := c.shell.Folders(cfg)
	var out strings.Builder
	fmt.Fprintf(&out, "Hooks for profile %s: %s, %s, %s (auto-accept %s, folders %s).\n",
		cfg.Profile(),
		strs.Count(len(views), "shell hook"),
		strs.Count(len(folders), "hook folder"),
		strs.Count(len(targets), "webhook"),
		onOff(accept),
		onOff(foldersOn),
	)
	for _, view := range views {
		fmt.Fprintf(&out, "- [%s] %s: %s\n", view.State(accept), view.Event, view.Written)
	}
	for _, folder := range folders {
		title := folder.Folder.Name
		if title == "" {
			title = folder.Base
		}
		fmt.Fprintf(&out, "- [folder: %s] %s\n", folder.State(), title)
	}
	for _, target := range targets {
		fmt.Fprintf(&out, "- [webhook: %s] %s\n", target.State(), target.Label())
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

func (c commands) values(_ context.Context, ask slash.Ask) []slash.Value {
	if len(ask.Words) == 1 && (strings.EqualFold(ask.Words[0], "auto-accept") || strings.EqualFold(ask.Words[0], "folders")) {
		return []slash.Value{
			{Text: "on", About: "Enable setting"},
			{Text: "off", About: "Disable setting"},
			{Text: "toggle", About: "Toggle setting"},
			{Text: "status", About: "Show current setting"},
		}
	}
	if len(ask.Words) > 0 {
		return nil
	}
	return []slash.Value{
		{Text: "status", About: "Show configured hooks and settings"},
		{Text: "list", About: "List hooks, hook folders, and webhooks"},
		{Text: "auto-accept", About: "Toggle automatic hook approval"},
		{Text: "folders", About: "Toggle HOOK.yaml hook folders"},
		{Text: "add", About: "Add a hook in the hooks view"},
		{Text: "add-webhook", About: "Add a webhook in the hooks view"},
		{Text: "test", About: "Test a hook with a sample event in the hooks view"},
		{Text: "check", About: "Check a hook's permissions and output in the hooks view"},
	}
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}
