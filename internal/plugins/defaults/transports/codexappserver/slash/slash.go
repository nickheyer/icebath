package slash

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	codexappserver "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/server"
	codexapptransport "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Command argument syntax for /codex.
const usage = "[on|off [here] | status | signin [device] | signout]"

type commands struct {
	codex     *codexapptransport.Codex
	providers *provider.Registry
}

func Register(registry *slash.Registry, codex *codexapptransport.Codex, providers *provider.Registry) {
	registry.Register(commands{codex: codex, providers: providers})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "codex", Usage: usage, Help: "Run this provider through the Codex program, or show Codex app status",
		Run: c.run}}
}

// run handles /codex subcommands; restricted chat sessions only allow status and session-scoped on/off.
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
	switch {
	case slash.Helping(verb):
		return help(), nil
	case verb == "status" && len(rest) == 0:
		return c.status(ctx, call), nil
	case (verb == "on" || verb == "off") && (len(rest) == 0 || len(rest) == 1 && strings.EqualFold(rest[0], "here")):
		here := len(rest) == 1
		if !here && limited {
			return "", errors.New("Toggling the Codex app for the entire profile is not available in this chat. Run /codex " + verb +
				" here for this session only, or use an icebath terminal.")
		}
		// Enabling the Codex app delegates command execution and approvals to its own sandbox, so guarded senders are rejected
		// (tools.GuardOf). Disabling it to return to icebath approvals is always permitted.
		if why := tools.GuardOf(ctx); verb == "on" && why != "" {
			return "", errors.New(why)
		}
		name := c.provider(call.Config)
		if name == "" {
			return "", errors.New("This session does not have an active provider yet. Select a model with /model first.")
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
		if limited || !access.Local(call.Platform) {
			return "", errors.New("Codex sign-in is unavailable in this chat. Use Codex app settings in /providers from a local icebath terminal.")
		}
		signing, err := c.codex.SignIn(ctx, call.Config, len(rest) == 1 || codexappserver.Elsewhere(ctx))
		if err != nil {
			return "", err
		}
		if signing.Code != "" {
			return fmt.Sprintf("Open %s and enter code %s to finish signing Codex in.", signing.URL, signing.Code), nil
		}
		return "Open " + signing.URL + " in a local browser to finish signing Codex in.", nil
	case verb == "signout" && len(rest) == 0:
		if limited || !access.Local(call.Platform) {
			return "", errors.New("Codex sign-out is unavailable in this chat. Use Codex app settings in /providers from an icebath terminal.")
		}
		if err := c.codex.SignOut(ctx, call.Config); err != nil {
			return "", err
		}
		return "Codex is signed out. Sessions using Codex's own account cannot continue until signed in again with /codex signin.", nil
	}
	return slash.Answered("", given.Wrong("Unknown /codex command: "+strings.Join(given.Words, " ")+"."))
}

// provider returns the active provider ID configured for the session, or empty if unset.
func (c commands) provider(cfg *config.Config) string {
	key, _, ok := c.providers.Primary()
	if !ok {
		return ""
	}
	return strings.TrimSpace(cfg.GetString(key))
}

// help returns the detailed /codex usage text.
func help() string {
	return "/codex " + usage + "\n" +
		"Without arguments, /codex displays Codex app status: binary version, sign-in account, enabled providers, " +
		"MCP server and plugin handover, and running app servers.\n" +
		"  on, off: route the current provider through the Codex app or the built-in icebath agent starting next message (add 'here' for this session only)\n" +
		"  signin: sign in to Codex's own account via local browser, or pass 'device' for a device code\n" +
		"  signout: sign out of Codex's own account\n" +
		"Configure Codex app settings in /providers under Codex app settings (including whether Codex or icebath runs profile MCP servers)."
}

// status formats the Codex app status summary for the current session and profile.
func (c commands) status(ctx context.Context, call *slash.Call) string {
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
			b.WriteString(line + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
