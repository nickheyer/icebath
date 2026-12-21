// Package slash implements /chatapps for clients without a chat apps screen: each chat app's setup status, the catalog chat apps an
// install would add, and installing one.
package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewaysetup "github.com/nickheyer/icebath/v2/internal/gateway/setup"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// usage is the /chatapps argument syntax summary.
const usage = "[list|catalog|install <name>]"

// guide is the /chatapps help text.
const guide = "/chatapps shows each chat app with its setup status, and what needs attention. /chatapps catalog lists chat apps you " +
	"can add from the extension catalog, and /chatapps install <name> installs one and turns it on. Configure an app in its settings."

type commands struct {
	apps *gatewaysetup.Apps
}

// Register registers /chatapps over chat app setup.
func Register(registry *slash.Slash, apps *gatewaysetup.Apps) {
	registry.Register(commands{apps: apps})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "chatapps", UiAction: slash.OpenView("chatapps"), Usage: usage, Help: "Show chat app setup and add chat apps", Run: c.run}}
}

func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.answer(ctx, call))
}

func (c commands) answer(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return "", err
	}
	if len(words) > 0 && slash.Helping(words[0].Text) || slash.Asked(words, 0) {
		return guide, nil
	}
	if call.Config == nil {
		return "", errors.New("/chatapps needs a session.")
	}
	cfg := call.Config
	verb := ""
	if len(words) > 0 {
		verb, words = strings.ToLower(words[0].Text), words[1:]
	}
	given, err := slash.Parse("chatapps", verb, usage, slash.Options{}, call.Argument, words)
	if err != nil {
		return "", err
	}
	switch verb {
	case "", "list", "status":
		return c.list(ctx, cfg), nil
	case "catalog", "add":
		return c.catalog(ctx, cfg), nil
	case "install":
		// An installed extension runs with the person's own authority, so the install is held to what /extensions install and
		// ChatAppsService.Install allow: no chat sender, also not one whose loop or job runs it later in a local session, and no caller
		// that may not lower a protection, such as a client icebath cannot verify.
		switch {
		case call.Commands != nil:
			return "", errors.New("Only command admins can run /chatapps install here.")
		case !access.Local(call.Platform) || tools.AuthorOf(ctx) != (tools.Author{}):
			return "", errors.New("/chatapps install installs an extension on the computer running icebath, so it runs only in icebath " +
				"itself, not from a chat app.")
		}
		if why := tools.GuardOf(ctx); why != "" {
			return "", errors.New("/chatapps install installs and turns on an extension, so it was not run. " + why)
		}
		name, err := given.One("Name the catalog chat app to install.")
		if err != nil {
			return "", err
		}
		installed, err := c.apps.Install(ctx, cfg, name)
		if err != nil {
			return "", err
		}
		lines := []string{installed.Extension + " is installed and turned on."}
		if installed.Already {
			lines[0] = installed.Extension + " was already installed and is turned on."
		}
		if len(installed.Apps) > 0 {
			lines = append(lines, "It added "+strs.And(installed.Apps)+". Configure it in its settings, then turn it on.")
		}
		return strings.Join(append(lines, installed.Warnings...), "\n"), nil
	}
	return "", slash.Wrong("chatapps", usage, fmt.Sprintf("Unknown /chatapps subcommand %s. ", strs.Typed(verb))+guide)
}

// list describes each chat app's setup status and connection, then the notices.
func (c commands) list(ctx context.Context, cfg *config.Config) string {
	apps := c.apps.List(cfg)
	if len(apps) == 0 {
		return "No chat apps are available. /chatapps catalog lists the ones you can add."
	}
	lines := []string{"**Chat apps**"}
	for _, app := range apps {
		line := "- " + app.Title + " (`" + app.Name + "`): " + map[string]string{gatewaysetup.Configured: "configured",
			gatewaysetup.Incomplete: "turned on but missing credentials", gatewaysetup.Off: "not set up"}[app.Status]
		if app.Connection != "" {
			line += ", " + app.Connection
		}
		if app.Problem != "" {
			line += ". " + strings.TrimSuffix(app.Problem, ".")
		}
		lines = append(lines, line+".")
	}
	if notices := c.apps.Notices(ctx, cfg); len(notices) > 0 {
		lines = append(lines, "", "**Needs attention**")
		for _, notice := range notices {
			lines = append(lines, "- "+notice)
		}
	}
	return strings.Join(append(lines, "", "/chatapps catalog lists chat apps you can add."), "\n")
}

// catalog lists the catalog chat apps the profile can add, with why setup cannot install one when it cannot.
func (c commands) catalog(ctx context.Context, cfg *config.Config) string {
	offers := c.apps.Offered(ctx, cfg)
	if len(offers) == 0 {
		return "The extension catalog offers no chat apps this profile does not have."
	}
	lines := []string{"**Chat apps in the catalog**"}
	for _, offer := range offers {
		line := "- " + offer.Title + " (`" + offer.Name + "`, " + offer.Badge + "): " + offer.Summary
		if offer.Disclosure != "" {
			line += " " + offer.Disclosure
		}
		if offer.Installed {
			line += " It is installed but turned off, and installing it turns it on."
		}
		if offer.Blocked != "" {
			line += " " + offer.Blocked + " Install it with " + offer.Install + "."
		}
		lines = append(lines, line)
	}
	return strings.Join(append(lines, "", "/chatapps install <name> installs one and turns it on."), "\n")
}
