package slash

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	ironserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	egressv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/egress/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// name is the key proxy's slash command.
const name = "egress"

// usage describes the /egress arguments.
const usage = "[status [tokens] | on | off | setup [port <n>] [stopped] | rotate [confirm] [port <n>] [stopped] | " +
	"source env|bitwarden [port <n>] [stopped] | start | stop | restart | reload]"

// lowers lists the verbs a sender who may not lower a protection (tools.GuardOf) is refused: those that can leave Docker sandboxes without
// the proxy, or change the keys sandboxes use.
var lowers = map[string]bool{"on": true, "off": true, "setup": true, "rotate": true, "source": true, "stop": true, "restart": true}

type commands struct {
	config   *config.Config
	verbs    *ironserver.Verbs
	sessions *sessions.Registry
}

func Register(registry *slash.Registry, cfg *config.Config, verbs *ironserver.Verbs, stores *sessions.Registry) {
	registry.Register(commands{config: cfg, verbs: verbs, sessions: stores})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: name, Aliases: []string{"proxy"}, Usage: usage,
		Help: "Show the key proxy, turn it on or off, set it up again, or start, stop, restart or reload it", Run: c.run,
		UiAction: slash.OpenView(name)}}
}

// run handles the /egress verbs for the session's profile. A restricted chat may only read the status.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return slash.Answered("", slash.Wrong(name, usage, strs.Sentence(err.Error())))
	}
	given, err := slash.Parse(name, "", usage, slash.Options{}, call.Argument, words)
	if err != nil {
		return slash.Answered("", err)
	}
	verb, rest := "status", []string(nil)
	if len(given.Words) > 0 {
		verb, rest = strings.ToLower(given.Words[0]), given.Words[1:]
	}
	if slash.Helping(verb) {
		return help(), nil
	}
	request, tokens, err := parse(verb, rest, given)
	if err != nil {
		return slash.Answered("", err)
	}
	switch {
	case verb != "status" && call.Commands != nil:
		return "", errors.New("Only /egress status is allowed in this chat.")
	case lowers[verb]:
		if why := tools.GuardOf(ctx); why != "" {
			return "", errors.New(why)
		}
	case tokens && !access.Local(call.Platform):
		return "", errors.New("Whole stand-in tokens are shown only to a client on this computer.")
	}
	cfg, err := c.sessions.Profile(ctx, c.config, call.SessionID)
	if err != nil {
		return "", err
	}
	switch verb {
	case "status":
		return c.verbs.Text(ctx, cfg, tokens), nil
	case "rotate":
		if !request.GetRotate() {
			if warning := c.verbs.Status(ctx, cfg).GetRotateWarning(); warning != "" {
				return warning + " Run /egress rotate confirm to replace them.", nil
			}
			request.Rotate = true
		}
		return turned(c.verbs.Turn(ctx, cfg, request))
	case "on", "off", "setup", "source":
		return turned(c.verbs.Turn(ctx, cfg, request))
	case "start":
		started, err := c.verbs.Start(ctx, cfg)
		if err != nil {
			return "", err
		}
		return startedText(started)
	case "stop":
		stopped, err := c.verbs.Stop(cfg)
		switch {
		case err != nil:
			return "", err
		case stopped:
			return "Stopped the key proxy. While proxy.enforce_on_docker is on, Docker sandboxes cannot start until it runs again.", nil
		}
		return "The key proxy is not running.", nil
	case "restart":
		restarted, err := c.verbs.Restart(ctx, cfg)
		if err != nil {
			return "", err
		}
		said, err := startedText(restarted.GetStarted())
		if restarted.GetStopped() && err == nil {
			said = "Stopped the key proxy.\n" + said
		}
		return said, err
	case "reload":
		if err := c.verbs.Reload(ctx, cfg); err != nil {
			return "", err
		}
		return "Reloaded the key proxy rules without dropping connections. New or changed API keys still need /egress restart, because the " +
			"proxy reads them only when it starts.", nil
	}
	return slash.Answered("", given.Wrong("Unknown /egress command: "+strings.Join(given.Words, " ")+"."))
}

// parse reads the words after verb: the turn request a turning verb sends, and for status whether the tokens are shown whole. A verb
// that takes nothing after it refuses any words.
func parse(verb string, rest []string, given slash.Given) (*egressv1.TurnRequest, bool, error) {
	request := &egressv1.TurnRequest{On: true}
	switch verb {
	case "status":
		switch {
		case len(rest) == 0:
			return nil, false, nil
		case len(rest) == 1 && strings.EqualFold(rest[0], "tokens"):
			return nil, true, nil
		}
		return nil, false, given.Wrong("/egress status takes only the word tokens.")
	case "on":
	case "off":
		request.On = false
	case "setup":
		request.Again = true
	case "rotate":
		request.Again = true
		if len(rest) > 0 && strings.EqualFold(rest[0], "confirm") {
			request.Rotate, rest = true, rest[1:]
		}
	case "source":
		request.Again = true
		if len(rest) == 0 {
			return nil, false, given.Wrong("Give the source: env or bitwarden.")
		}
		switch strings.ToLower(rest[0]) {
		case "env", "environment":
			request.NoBitwarden = true
		case "bitwarden":
			request.FromBitwarden = true
		default:
			return nil, false, given.Wrong("The source is env or bitwarden, not " + strs.Typed(rest[0]) + ".")
		}
		rest = rest[1:]
	case "start", "stop", "restart", "reload":
		if len(rest) > 0 {
			return nil, false, given.Wrong("/egress " + verb + " takes nothing after it.")
		}
		return nil, false, nil
	default:
		return nil, false, given.Wrong("Unknown /egress command: " + strings.Join(given.Words, " ") + ".")
	}
	if (verb == "on" || verb == "off") && len(rest) > 0 {
		return nil, false, given.Wrong("/egress " + verb + " takes nothing after it.")
	}
	for len(rest) > 0 {
		switch word := strings.ToLower(rest[0]); {
		case word == "stopped":
			request.Stopped, rest = true, rest[1:]
		case word == "port" && len(rest) > 1:
			port, err := strconv.Atoi(rest[1])
			if err != nil || port < 1 || port > 65533 {
				return nil, false, given.Wrong("The port is a number from 1 to 65,533, because the proxy also listens on the two ports after it.")
			}
			request.TunnelPort, rest = int32(port), rest[2:]
		default:
			return nil, false, given.Wrong("/egress " + verb + " does not take " + strs.Typed(rest[0]) + ".")
		}
	}
	return request, false, nil
}

// turned words what a turn said, one line each, ending with its outcome. A turn that failed is an error carrying the same lines.
func turned(turn ironserver.Turned) (string, error) {
	lines := make([]string, 0, len(turn.Lines)+1)
	for _, line := range turn.Lines {
		switch line.GetTone() {
		case egressv1.Tone_TONE_STEP:
			lines = append(lines, line.GetText()+":")
		case egressv1.Tone_TONE_WARN:
			lines = append(lines, "  Warning: "+line.GetText())
		case egressv1.Tone_TONE_BAD:
			lines = append(lines, "  Failed: "+line.GetText())
		default:
			lines = append(lines, "  "+line.GetText())
		}
	}
	done := turn.Done
	if done == nil {
		return "", errors.New(strings.Join(append(lines, "The key proxy stopped before it said how the change ended."), "\n"))
	}
	lines = append(lines, done.GetNote())
	if !done.GetOk() {
		return "", errors.New(strings.Join(lines, "\n"))
	}
	return strings.Join(lines, "\n"), nil
}

// startedText words how a start went: the notes from the credential source, then the running proxy or the refusal and its hint.
func startedText(started *egressv1.StartResponse) (string, error) {
	lines := append([]string{}, started.GetNotes()...)
	if refusal := started.GetRefusal(); refusal != "" {
		return "", errors.New(strings.TrimSpace(strings.Join(append(lines, "The key proxy did not start. "+refusal+" "+started.GetHint()), "\n")))
	}
	state := "listening"
	if !started.GetListening() {
		state = "not listening yet"
	}
	lines = append(lines, fmt.Sprintf("The key proxy is running as process %d on port %d and is %s.", started.GetPid(), started.GetPort(), state))
	return strings.Join(lines, "\n"), nil
}

// help is the detailed /egress usage.
func help() string {
	return "/egress " + usage + "\n" +
		"The key proxy keeps your API keys out of Docker sandboxes: they get stand-in tokens, and the proxy puts the real keys on " +
		"their outbound requests.\n" +
		"  status: the proxy, its files, its process and its stand-in tokens, masked (tokens shows them whole, only to a client on this computer)\n" +
		"  on, off: turn key hiding on (setting the proxy up first when needed) or off (stopping the proxy)\n" +
		"  setup: find provider keys again and mint tokens for new providers, keeping the existing tokens\n" +
		"  rotate: replace every stand-in token. Running sandboxes are refused until they restart, so it asks for confirm first\n" +
		"  source env, source bitwarden: set the proxy up again reading the real keys from the environment or from Bitwarden\n" +
		"  port <n> sets the port sandboxes reach the proxy on, and stopped leaves the proxy stopped after setup\n" +
		"  start, stop, restart: run the proxy with its saved setup. Restart after changing API keys, because it reads them only when it starts\n" +
		"  reload: read edited rules from proxy.yaml without dropping connections"
}
