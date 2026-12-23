package slash

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	codexappserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/server"
	codexapptransport "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Command argument syntax for /codex.
const usage = "[on|off [<provider>] [here] | status | account | extras | install | signin [device] | signout]"

type commands struct {
	codex     *codexapptransport.Codex
	providers *provider.Registry
}

func Register(registry *slash.Registry, codex *codexapptransport.Codex, providers *provider.Registry) {
	registry.Register(commands{codex: codex, providers: providers})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "codex", Usage: usage, Help: "Run a provider through the Codex program, or show and manage the Codex app",
		Run: c.run, Values: c.values}}
}

// values offers the profile's providers for the <provider> placeholder.
func (c commands) values(_ context.Context, ask slash.Ask) []slash.Value {
	if !strings.EqualFold(ask.Hole, "provider") || ask.Config == nil {
		return nil
	}
	var out []slash.Value
	for _, instance := range c.providers.Instances(ask.Config) {
		out = append(out, slash.Value{Text: instance.ID, About: instance.Label()})
	}
	return out
}

// run handles the /codex verbs. A restricted chat may read the status, the account and the extras, and switch the Codex app for the
// session it runs in alone.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return slash.Answered("", slash.Wrong("codex", usage, strs.Sentence(err.Error())))
	}
	given, err := slash.Parse("codex", "", usage, slash.Options{}, call.Argument, words)
	if err != nil {
		return slash.Answered("", err)
	}
	verb, rest := "status", []string(nil)
	if len(given.Words) > 0 {
		verb, rest = strings.ToLower(given.Words[0]), given.Words[1:]
	}
	limited := call.Commands != nil
	local := !limited && access.Local(call.Platform)
	switch {
	case slash.Helping(verb):
		return help(), nil
	case verb == "status" && len(rest) == 0:
		return c.status(ctx, call, local), nil
	case verb == "account" && len(rest) == 0:
		return c.account(ctx, call.Config, local)
	case verb == "extras" && len(rest) == 0:
		extras, problem := c.codex.Extras(ctx, call.Config)
		return "Plugins and MCP servers set up in Codex, separate from icebath's tools:\n" +
			strings.Join(codexappserver.ExtrasLines(extras, problem), "\n"), nil
	case verb == "install" && len(rest) == 0:
		if limited {
			return "", errors.New("Installing Codex is not available in this chat. Run /codex install from a client on this computer.")
		}
		// Installing the Codex program puts a program on this computer that runs for the agent, as CodexAppService.Install, which needs a
		// caller allowed to lower a protection, so guarded senders are refused (tools.GuardOf).
		if why := tools.GuardOf(ctx); why != "" {
			return "", errors.New(why)
		}
		program, err := c.codex.Install(ctx, call.Config)
		if err != nil {
			return "", err
		}
		return "Codex " + strs.Filled(c.codex.Standing(ctx, call.Config, true).Version, "of the pinned release") + " is installed at " +
			program + ".", nil
	case verb == "on" || verb == "off":
		name, here, ok := switching(rest)
		if !ok {
			break
		}
		if !here && limited {
			return "", errors.New("Toggling the Codex app for the entire profile is not available in this chat. Run /codex " + verb +
				" here for this session only, or use a client on this computer.")
		}
		// Enabling the Codex app delegates command execution and approvals to its own sandbox, so guarded senders are rejected
		// (tools.GuardOf). Disabling it to return to icebath approvals is always permitted.
		if why := tools.GuardOf(ctx); verb == "on" && why != "" {
			return "", errors.New(why)
		}
		if name == "" {
			if name = c.provider(call.Config); name == "" {
				return "", errors.New("This session does not have an active provider yet. Select a model with /model first, or give a provider.")
			}
		}
		session := ""
		if here {
			session = call.SessionID
		}
		switched, err := codexappserver.Use(ctx, c.codex, c.providers, call.Config, name, session, verb == "on")
		if err != nil {
			return "", err
		}
		return strings.Join(switched.Lines, "\n"), nil
	case verb == "signin" && (len(rest) == 0 || len(rest) == 1 && strings.EqualFold(rest[0], "device")):
		// Keep interactive login links and codes out of shared or remote chat surfaces.
		if !local {
			return "", errors.New("Codex sign-in is unavailable in this chat. Run /codex signin from a client on this computer.")
		}
		signing, err := c.codex.SignIn(ctx, call.Config, len(rest) == 1 || server.Elsewhere(ctx))
		if err != nil {
			return "", err
		}
		if signing.Code != "" {
			return fmt.Sprintf("Open %s and enter code %s to finish signing Codex in.", signing.URL, signing.Code), nil
		}
		return "Open " + signing.URL + " in a local browser to finish signing Codex in.", nil
	case verb == "signout" && len(rest) == 0:
		if !local {
			return "", errors.New("Codex sign-out is unavailable in this chat. Run /codex signout from a client on this computer.")
		}
		if err := c.codex.SignOut(ctx, call.Config); err != nil {
			return "", err
		}
		return "Codex is signed out. Sessions using Codex's own account cannot continue until signed in again with /codex signin.", nil
	}
	return slash.Answered("", given.Wrong("Unknown /codex command: "+strings.Join(given.Words, " ")+"."))
}

// switching reads the words after on or off: an optional provider name, then an optional here. Any other words make it report false.
func switching(rest []string) (name string, here bool, ok bool) {
	if len(rest) > 0 && strings.EqualFold(rest[len(rest)-1], "here") {
		here, rest = true, rest[:len(rest)-1]
	}
	switch len(rest) {
	case 0:
		return "", here, true
	case 1:
		return rest[0], here, true
	}
	return "", false, false
}

// provider returns the active provider ID configured for the session, or empty if unset.
func (c commands) provider(cfg *config.Config) string {
	key, _, ok := c.providers.Primary()
	if !ok {
		return ""
	}
	return strings.TrimSpace(cfg.GetString(key))
}

// account words Codex's own account, with the email only for a client on this computer.
func (c commands) account(ctx context.Context, cfg *config.Config, local bool) (string, error) {
	if cfg.GetString(codexappconfig.SignIn) != codexappconfig.ByCodex {
		return "Codex uses the provider account icebath manages, so Codex itself is not signed in here. Set /settings codex_app.signin to " +
			"Codex account to sign Codex in itself.", nil
	}
	account, err := c.codex.Account(ctx, cfg)
	if err != nil {
		return "", err
	}
	if !local {
		account.Email = ""
	}
	return "Codex account\n" + strings.Join(codexappserver.AccountLines(account), "\n"), nil
}

// help returns the detailed /codex usage text.
func help() string {
	return "/codex " + usage + "\n" +
		"Without arguments, /codex displays Codex app status: binary version, sign-in account, enabled providers, " +
		"MCP server and plugin handover, and running app servers.\n" +
		"  on, off: route a provider through the Codex app or the built-in icebath agent starting next message. Give one of the profile's " +
		"providers, or leave it out for this session's provider, and add here for this session only\n" +
		"  account: how Codex itself is signed in, with its plan's rate limits\n" +
		"  extras: plugins and MCP servers set up in Codex itself\n" +
		"  install: install or update the Codex program to the pinned release\n" +
		"  signin: sign in to Codex's own account via local browser, or pass device for a device code\n" +
		"  signout: sign out of Codex's own account\n" +
		"Settings live in the codex_app section of /settings: codex_app.signin, codex_app.sandbox, codex_app.asks, codex_app.tools and " +
		"codex_app.servers (whether Codex or icebath runs profile MCP servers) among them."
}

// status formats the Codex app status summary for the current session and profile. The account email is shown only to a client on this
// computer.
func (c commands) status(ctx context.Context, call *slash.Call, local bool) string {
	cfg := call.Config
	standing := c.codex.Standing(ctx, cfg, true)
	var b strings.Builder
	b.WriteString("Codex app\n")
	switch {
	case standing.Problem != "":
		b.WriteString("Program: " + strs.Full(standing.Problem) + "\n")
	default:
		b.WriteString(fmt.Sprintf("Program: Codex %s at %s\n", standing.Version, standing.Program))
	}
	b.WriteString("Minimum supported release: " + appserver.Least.String() + "\n")
	signIn := "Provider account (managed by icebath)"
	if standing.SignIn == codexappconfig.ByCodex {
		signIn = "Codex account"
	}
	b.WriteString("Sign-in: " + signIn + "\n")
	if standing.SignIn == codexappconfig.ByCodex && standing.Problem == "" {
		account, err := c.codex.Account(ctx, cfg)
		switch {
		case err != nil:
			b.WriteString("Account: not read. " + strs.Full(err.Error()) + "\n")
		case !account.Signed:
			b.WriteString("Account: signed out (run /codex signin)\n")
		default:
			if !local {
				account.Email = ""
			}
			b.WriteString("Account: " + strs.Filled(account.Said(), "no separate sign-in needed") + "\n")
		}
	}
	b.WriteString("Codex directory: " + standing.Folder + "\n")
	mine := c.provider(cfg)
	if len(standing.Providers) == 0 {
		b.WriteString("Enabled providers: none (run /codex on to enable this session's provider)\n")
	} else {
		b.WriteString("Enabled providers: " + strs.And(standing.Providers) + "\n")
	}
	if mine != "" {
		if slices.Contains(standing.Providers, mine) {
			b.WriteString("Current session uses Codex app via " + mine + ".\n")
		} else {
			b.WriteString("Current session uses built-in icebath agent via " + mine + ".\n")
		}
	}
	for _, line := range codexappserver.HandoverLines(cfg, codexappserver.Handover(ctx, c.codex, cfg, call.SessionID, call.Cwd)) {
		b.WriteString(line + "\n")
	}
	if len(standing.Live) == 0 {
		b.WriteString("Running app servers: none\n")
	} else {
		b.WriteString("Running app servers: " + strs.Count(len(standing.Live), "app server") + "\n")
		for _, live := range standing.Live {
			doing := "idle since " + live.Served.Format(time.Kitchen)
			if live.Working {
				doing = "working"
			}
			line := fmt.Sprintf("  - session %s, thread %s, process %d, %s", live.Session, live.Thread, live.PID, doing)
			if live.Window > 0 {
				line += fmt.Sprintf(", %d%% of context window", live.Tokens*100/live.Window)
			}
			if live.Compactions > 0 {
				line += ", compacted " + strs.Count(live.Compactions, "time")
			}
			b.WriteString(line + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
