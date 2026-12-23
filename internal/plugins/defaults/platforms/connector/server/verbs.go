package server

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	connectorgateway "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/gateway"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Command is the /connector slash command name.
const Command = "connector"

// guide is the /connector help text.
const guide = "/connector: link chat accounts to this agent through the relay connector's shared bots\n" +
	"\n" +
	"  status                   Show the link, its chat apps and the accounts linked to this agent\n" +
	"  link [app]               Get a one-time code that links the account which sends it to the shared bot\n" +
	"  code <code>              Check whether a link code is still waiting\n" +
	"  unlink <app> <user ID>   Remove a linked account\n" +
	"\n" +
	"A person links an account by sending /link <code> to the shared bot in a direct message, from the account to link."

// Verbs handles /connector subcommands for sessions, chats and ConnectorService.
type Verbs struct {
	config *config.Config
	apps   *connectorgateway.Apps
}

// verb is one /connector subcommand.
type verb struct {
	name, usage string
	run         func(ctx context.Context, cfg *config.Config, given slash.Given) (string, error)
}

// verbs returns the /connector subcommands.
func (v *Verbs) verbs() []verb {
	return []verb{
		{name: "status", usage: "status", run: v.status},
		{name: "link", usage: "link [app]", run: v.link},
		{name: "code", usage: "code <code>", run: v.code},
		{name: "unlink", usage: "unlink <app> <user ID>", run: v.unlink},
	}
}

// Run executes one /connector command line for cfg's profile.
func (v *Verbs) Run(ctx context.Context, cfg *config.Config, line string) (string, error) {
	words, err := strs.Chat(line)
	if err != nil {
		return "", err
	}
	if len(words) > 0 && slash.Helping(words[0].Text) {
		return guide, nil
	}
	name, rest := "status", words
	if len(words) > 0 {
		name, rest = strings.ToLower(words[0].Text), words[1:]
	}
	for _, found := range v.verbs() {
		if found.name != name {
			continue
		}
		given, err := slash.Parse(Command, found.name, found.usage, slash.Options{}, line, rest)
		if err != nil {
			return "", err
		}
		return found.run(ctx, cfg, given)
	}
	return "", slash.Wrong(Command, "status|link|code|unlink", "There is no /connector "+name+" subcommand.")
}

// status describes the link and the accounts linked through it.
func (v *Verbs) status(ctx context.Context, cfg *config.Config, _ slash.Given) (string, error) {
	linked := v.apps.Linking(ctx, cfg)
	if !linked.Configured {
		return "No connector is set up for this agent. Set Relay URL in the connector chat app settings.", nil
	}
	var out strings.Builder
	if linked.Connected {
		out.WriteString("The connector link is connected.")
	} else {
		out.WriteString("The connector link is not connected.")
	}
	if linked.Pending {
		out.WriteString(" It holds no connector credentials yet.")
	}
	if linked.Problem != "" {
		out.WriteString(" " + strs.Full(linked.Problem))
	}
	if linked.Exclusive {
		out.WriteString(" The connector carries every chat for this agent, so chat apps it would connect itself stay off.")
	}
	if linked.ManagedBy != "connector" && linked.ManagedBy != "unknown" {
		out.WriteString(" Accounts for this agent are linked through " + linked.ManagedBy + ".")
	}
	if len(linked.Apps) == 0 {
		out.WriteString("\n\nNo chat apps are listed, so the connector chooses which one carries each chat.")
	}
	for _, app := range linked.Apps {
		d := app.Descriptor
		fmt.Fprintf(&out, "\n\n%s", strs.Filled(d.Label, app.Platform))
		if d.Limit > 0 {
			unit := "characters"
			if d.Unit == "utf16" {
				unit = "UTF-16 units"
			}
			fmt.Fprintf(&out, ": messages up to %d %s", d.Limit, unit)
		}
		if app.Bot != "" {
			out.WriteString("\nShared bot: " + app.Bot)
		}
		if len(app.Accounts) == 0 {
			out.WriteString("\nNo linked accounts.")
			continue
		}
		for _, account := range app.Accounts {
			out.WriteString("\n- " + strs.Filled(account.Name, account.ID))
			if account.Name != "" && account.ID != "" {
				out.WriteString(" (" + account.ID + ")")
			}
		}
	}
	return out.String(), nil
}

// link mints a link code for a fronted chat app, the only one when the agent fronts one.
func (v *Verbs) link(ctx context.Context, cfg *config.Config, given slash.Given) (string, error) {
	// A link code admits whichever account sends it to the shared bot to the agent, so it is refused to a sender who may not lower a
	// protection (tools.GuardOf), and held for a client run through ConnectorService.Command as RequestLink holds it.
	if why := tools.GuardOf(ctx); why != "" {
		return "", errors.New("A link code lets a chat account reach this agent, so none was made. " + why)
	}
	if err := server.Demand(ctx, server.CanLower, "/connector link"); err != nil {
		return "", err
	}
	platform := strings.ToLower(word(given, 0))
	if platform == "" {
		fronted := connectorgateway.Fronted(cfg)
		switch len(fronted) {
		case 0:
			return "", errors.New("This agent fronts no chat apps through the connector, so there is no account to link. Add one under " +
				"Fronted apps in /settings connector.")
		case 1:
			platform = fronted[0]
		default:
			return "", given.Wrong("Name the chat app to link an account on: " + strs.Or(fronted) + ".")
		}
	}
	code, err := v.apps.RequestLink(ctx, cfg, platform)
	if err != nil {
		return "", err
	}
	text := fmt.Sprintf("Send %s to the shared %s bot in a direct message, from the account to link.", code.Command, code.Platform)
	if code.Bot != "" {
		text += " Open the bot: " + code.Bot
	}
	if code.Expires != "" {
		text += "\nThe code expires at " + code.Expires + "."
	}
	return text, nil
}

// code reports a link code's state.
func (v *Verbs) code(ctx context.Context, cfg *config.Config, given slash.Given) (string, error) {
	code, err := given.One("Name the link code to check.")
	if err != nil {
		return "", err
	}
	state, reason, err := v.apps.LinkState(ctx, cfg, code)
	if err != nil {
		return "", err
	}
	switch state {
	case "pending":
		return "The code is still waiting to be sent to the shared bot.", nil
	case "refused":
		return "The connector refused the code: " + strs.Full(strs.Filled(reason, "it gave no reason")), nil
	}
	return "The code is no longer active: it was used or it expired.", nil
}

// unlink removes a linked account.
func (v *Verbs) unlink(ctx context.Context, cfg *config.Config, given slash.Given) (string, error) {
	platform, user := strings.ToLower(word(given, 0)), word(given, 1)
	if platform == "" || user == "" {
		return "", given.Wrong("Name the chat app and the user ID of the account to unlink.")
	}
	if err := v.apps.Unlink(ctx, cfg, platform, user); err != nil {
		return "", err
	}
	return fmt.Sprintf("Unlinked %s account %s from this agent.", platform, user), nil
}

// word returns positional word i, or "".
func word(given slash.Given, i int) string {
	if i < len(given.Words) {
		return strings.TrimSpace(given.Words[i])
	}
	return ""
}
