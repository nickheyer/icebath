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
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What /codex takes
const usage = "[on|off [here] | status | signin [device] | signout]"

type commands struct {
	codex     *codexapptransport.Codex
	providers *provider.Registry
}

func Register(registry *slash.Registry, codex *codexapptransport.Codex, providers *provider.Registry) {
	registry.Register(commands{codex: codex, providers: providers})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "codex", Usage: usage, Help: "Run this provider through the Codex program, or show the Codex app status",
		Run: c.run}}
}

// Runs the words after /codex for the session they were typed in: alone or with status, how the Codex app stands. On and off, the
// provider of the session runs on the Codex app or on its own request format, for the profile or with here for this session. Signin and
// signout, Codex's own sign-in. A person a chat app limits to some of its commands changes nothing beyond this session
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
			return "", errors.New("Turning the Codex app on or off for the full profile is not available in this chat. Type /codex " + verb +
				" here for only this session, or use an icebath terminal.")
		}
		name := c.provider(call.Config)
		if name == "" {
			return "", errors.New("This session runs on no provider yet. Pick a model with /model first.")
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
		// The address and the code of a sign-in sign in whoever uses them first, so they go to no chat, where others may read them
		if limited || !access.Local(call.Platform) {
			return "", errors.New("Signing Codex in is not available in this chat. Use Codex app settings in /providers in an icebath terminal on the computer it runs on.")
		}
		signing, err := c.codex.SignIn(ctx, call.Config, len(rest) == 1 || codexappserver.Elsewhere(ctx))
		if err != nil {
			return "", err
		}
		if signing.Code != "" {
			return fmt.Sprintf("Open %s and type the code %s there. Codex is signed in after that.", signing.URL, signing.Code), nil
		}
		return "Open " + signing.URL + " in a browser on this computer to sign Codex in. Codex is signed in after that.", nil
	case verb == "signout" && len(rest) == 0:
		if limited || !access.Local(call.Platform) {
			return "", errors.New("Signing Codex out is not available in this chat. Use Codex app settings in /providers in an icebath terminal.")
		}
		if err := c.codex.SignOut(ctx, call.Config); err != nil {
			return "", err
		}
		return "Codex is signed out. Sessions that use Codex's own account can't continue until it is signed in again with /codex signin.", nil
	}
	return slash.Answered("", given.Wrong(strings.Join(given.Words, " ")+" is nothing /codex does."))
}

// Provider the session runs on, by its name in the profile, as the settings the session runs with name it. Empty for none
func (c commands) provider(cfg *config.Config) string {
	key, _, ok := c.providers.Primary()
	if !ok {
		return ""
	}
	return strings.TrimSpace(cfg.GetString(key))
}

// What /codex takes and does
func help() string {
	return "/codex " + usage + "\n" +
		"Without arguments, /codex shows the Codex app status: the codex program, the account Codex signs in with, the providers that run " +
		"on it, what this session's Codex thread is handed of the MCP servers and Codex's plugins, and its app servers.\n" +
		"  on, off: this session's provider runs on the Codex app, or on icebath's built-in agent, starting with the next message (with " +
		"here, in only this session), and says what Codex is handed\n" +
		"  signin: signs in Codex's own account, in a browser on this computer, or with device by a code typed on another device\n" +
		"  signout: signs out Codex's own account\n" +
		"The Codex app settings are in Codex app settings in /providers. MCP servers there picks whether Codex runs the profile's MCP " +
		"servers itself, icebath runs them, or Codex gets none of them."
}

// How the Codex app stands for the session's profile, as text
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
	b.WriteString("Oldest release taken: " + appserver.Least.String() + "\n")
	signIn := "The provider's account, renewed by icebath"
	if standing.SignIn == codexappconfig.ByCodex {
		signIn = "Codex's own account"
	}
	b.WriteString("Sign-in: " + signIn + "\n")
	b.WriteString("Codex folder: " + standing.Folder + "\n")
	mine := c.provider(cfg)
	if len(standing.Providers) == 0 {
		b.WriteString("Providers on it: none. /codex on puts this session's provider on it.\n")
	} else {
		b.WriteString("Providers on it: " + strs.And(standing.Providers) + "\n")
	}
	if mine != "" {
		if slices.Contains(standing.Providers, mine) {
			b.WriteString("This session runs on it, through " + mine + ".\n")
		} else {
			b.WriteString("This session runs on icebath's own agent, through " + mine + ".\n")
		}
	}
	for _, line := range codexappserver.HandoverLines(cfg, codexappserver.Handover(ctx, c.codex, cfg, call.SessionID, call.Cwd)) {
		b.WriteString(line + "\n")
	}
	if len(standing.Live) == 0 {
		b.WriteString("App servers running: none\n")
	} else {
		b.WriteString("App servers running: " + strs.Count(len(standing.Live), "app server") + "\n")
		for _, live := range standing.Live {
			doing := "idle since " + live.Served.Format(time.Kitchen)
			if live.Working {
				doing = "working"
			}
			line := fmt.Sprintf("  - session %s, thread %s, process %d, %s", live.Session, live.Thread, live.PID, doing)
			if live.Window > 0 {
				line += fmt.Sprintf(", %d%% of the window", live.Tokens*100/live.Window)
			}
			b.WriteString(line + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
