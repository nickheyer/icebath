// Package slash implements /chatapps: each chat app with its status and what needs attention, turning one on or off, reconnecting it
// and fixing it, the catalog chat apps an install would add, and installing one.
package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	gatewayserver "github.com/lotekrelay/icebath/v2/internal/gateway/server"
	gatewaysetup "github.com/lotekrelay/icebath/v2/internal/gateway/setup"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// usage is the /chatapps argument syntax summary.
const usage = "[list|catalog|install <name>|on <app>|off <app> [confirm]|reconnect <app>|fix <app> [confirm]]"

// guide is the /chatapps help text.
const guide = "/chatapps shows each chat app with its status, and what needs attention. /chatapps on <app> turns an app on, and " +
	"/chatapps off <app> confirm turns it off and keeps its settings. /chatapps reconnect <app> connects an app again now. /chatapps " +
	"fix <app> installs the program an app needs or turns on the setting that lets it connect, then reconnects it: it says what it " +
	"would do, and does it with confirm. /chatapps catalog lists chat apps you can add from the extension catalog, and /chatapps install " +
	"<name> installs one and turns it on. Turning apps on or off, fixing and installing work only in an icebath client. Configure an " +
	"app with /settings gateway.<app>."

type commands struct {
	apps *gatewaysetup.Apps
	// verbs are the chat app verbs /chatapps shares with GatewayService.
	verbs *gatewayserver.Verbs
}

// Register registers /chatapps over chat app setup and the chat app verbs GatewayService serves.
func Register(registry *slash.Slash, apps *gatewaysetup.Apps, verbs *gatewayserver.Verbs) {
	registry.Register(commands{apps: apps, verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "chatapps", UiAction: slash.OpenView("chatapps"), Usage: usage,
		Help: "Show chat apps, turn them on or off, reconnect or fix them, and add new ones", Run: c.run, Values: c.values,
		// An installed extension runs with the person's own authority, so the install is held to what /extensions install and
		// ChatAppsService.Install allow.
		Who: []slash.Who{{Verbs: []string{"install"}, Callers: slash.Clients, Grant: server.CanLower,
			Because: "installs and turns on an extension on the server's computer"}}}}
}

func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.answer(ctx, call))
}

// from describes who sent call: a person at an icebath client with no chat sender behind the command, why the sender may not lower
// a protection, and whether the sender's chat app allows only some commands.
func from(ctx context.Context, call *slash.Call) gatewayserver.From {
	return gatewayserver.From{Own: access.Local(call.Platform) && tools.AuthorOf(ctx) == (tools.Author{}), Guard: tools.GuardOf(ctx),
		Restricted: call.Commands != nil}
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
		return c.list(ctx, cfg, from(ctx, call)), nil
	case "catalog", "add":
		return c.catalog(ctx, cfg), nil
	case "on", "off", "reconnect", "fix":
		said, section, err := c.verbs.Run(ctx, cfg, from(ctx, call), verb, given.Words)
		if err != nil {
			return "", err
		}
		// Turning on an app that misses settings answers with them, and a client that shows settings opens that section.
		if section != "" {
			call.Open(slash.OpenArea(section))
		}
		return said, nil
	case "install":
		// Who may install is the command's rule (Who): an icebath client holding what ChatAppsService.Install asks for.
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
			lines = append(lines, "It added "+strs.And(installed.Apps)+". Configure it with /settings gateway.<app>, then turn it on with "+
				"/chatapps on <app>.")
		}
		return strings.Join(append(lines, installed.Warnings...), "\n"), nil
	}
	return "", slash.Wrong("chatapps", usage, fmt.Sprintf("Unknown /chatapps subcommand %s. ", strs.Typed(verb))+guide)
}

// list describes each chat app with its status in the order a person reads them, then, for a person at an icebath client, the setup
// notices that need attention. A chat sender is never shown a notice, which may hold a code that links an account or say who may
// message the agent.
func (c commands) list(ctx context.Context, cfg *config.Config, who gatewayserver.From) string {
	lines := []string{c.verbs.Said(cfg, who)}
	if who.Own {
		if notices := c.apps.Notices(ctx, cfg); len(notices) > 0 {
			lines = append(lines, "", "**Needs attention**")
			for _, notice := range notices {
				lines = append(lines, "- "+notice)
			}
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

// values offers the chat apps of the profile with their status where the usage names an app, and the catalog chat apps where it
// names one to install.
func (c commands) values(ctx context.Context, ask slash.Ask) []slash.Value {
	if ask.Config == nil {
		return nil
	}
	var out []slash.Value
	switch strings.ToLower(ask.Hole) {
	case "app":
		for _, app := range c.verbs.Apps(ask.Config).GetApps() {
			out = append(out, slash.Value{Text: app.GetName(), About: app.GetTitle() + ", " + strings.ToLower(app.GetStanding())})
		}
	case "name":
		for _, offer := range c.apps.Offered(ctx, ask.Config) {
			out = append(out, slash.Value{Text: offer.Name, About: offer.Title + ", " + offer.Summary})
		}
	}
	return out
}
