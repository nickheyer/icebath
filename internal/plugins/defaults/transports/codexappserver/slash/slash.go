package slash

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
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
	return []slash.Command{{Name: "codex", Usage: usage, Help: "Have the Codex program do the work of this provider, or see how it stands",
		Run: c.run}}
}

// Runs the words after /codex for the session they were typed in: alone or with status, how the Codex app stands; on and off, the
// provider of the session runs on the Codex app or on its own request format, for the profile or with here for this session; signin and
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
			return "", errors.New("Turning the Codex app on or off for the whole profile is not offered in this chat. Type /codex " + verb +
				" here for this session alone, or use a terminal of icebath.")
		}
		name := c.provider(call.Config)
		if name == "" {
			return "", errors.New("This session runs on no provider yet. Pick a model with /model first.")
		}
		session := ""
		if here {
			session = call.SessionID
		}
		return codexappserver.Use(ctx, c.codex, c.providers, call.Config, name, session, verb == "on")
	case verb == "signin" && (len(rest) == 0 || len(rest) == 1 && strings.EqualFold(rest[0], "device")):
		if limited {
			return "", errors.New("Signing Codex in is not offered in this chat. Use /codexapp in a terminal of icebath on the computer it runs on.")
		}
		signing, err := c.codex.SignIn(ctx, call.Config, len(rest) == 1)
		if err != nil {
			return "", err
		}
		if signing.Code != "" {
			return fmt.Sprintf("Open %s and type the code %s there. Codex is signed in once you did.", signing.URL, signing.Code), nil
		}
		return "Open " + signing.URL + " in a browser on this computer to sign Codex in. Codex is signed in once you did.", nil
	case verb == "signout" && len(rest) == 0:
		if limited {
			return "", errors.New("Signing Codex out is not offered in this chat. Use /codexapp in a terminal of icebath.")
		}
		if err := c.codex.SignOut(ctx, call.Config); err != nil {
			return "", err
		}
		return "Codex is signed out. Sessions that use Codex's own sign-in can't go on until it is signed in again with /codex signin.", nil
	}
	return slash.Answered("", given.Wrong(strings.Join(given.Words, " ")+" is nothing /codex does."))
}

// Provider the session runs on, by its name in the profile, as the settings the session runs with name it; empty for none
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
		"Says how the Codex app stands: the codex program, whose sign-in Codex uses, the providers that run on it, its app servers.\n" +
		"  on, off: the provider of this session runs on the Codex app, or on icebath's own agent, from the next message; with here, in " +
		"this session alone\n" +
		"  signin: signs Codex's own sign-in in, in a browser on this computer, or with device by a code typed on another device\n" +
		"  signout: signs Codex's own sign-in out\n" +
		"The settings of the Codex app are in /codexapp."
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
		signIn = "Codex's own"
	}
	b.WriteString("Sign-in: " + signIn + "\n")
	b.WriteString("Folder of Codex: " + standing.Folder + "\n")
	mine := c.provider(cfg)
	if len(standing.Providers) == 0 {
		b.WriteString("Providers on it: none. /codex on puts the provider of this session on it.\n")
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
	if len(standing.Live) == 0 {
		b.WriteString("App servers running: none\n")
	} else {
		b.WriteString("App servers running: " + strs.Count(len(standing.Live), "app server") + "\n")
		for _, live := range standing.Live {
			doing := "idle since " + live.Served.Format(time.Kitchen)
			if live.Working {
				doing = "working"
			}
			line := fmt.Sprintf("  - session %s, thread %s, process %d, %s", strs.Head(live.Session, 8), strs.Head(live.Thread, 8), live.PID, doing)
			if live.Window > 0 {
				line += fmt.Sprintf(", %d%% of the window", live.Tokens*100/live.Window)
			}
			b.WriteString(line + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
