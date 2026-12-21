package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	relayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/config"
	relayserver "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// usage describes the /relay command arguments.
const usage = "[status | on | off]"

type commands struct {
	relay *relayserver.Relay
}

func Register(registry *slash.Registry, relay *relayserver.Relay) {
	registry.Register(commands{relay: relay})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: relayconfig.Name, UiAction: slash.OpenView(relayconfig.Name), Usage: usage, Help: "Show relay status or toggle the relay on or off",
		Run: c.run}}
}

// run handles /relay status, on, and off subcommands.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return slash.Answered("", slash.Wrong(relayconfig.Name, usage, strs.Sentence(err.Error())))
	}
	given, err := slash.Parse(relayconfig.Name, "", usage, slash.Options{}, call.Argument, words)
	if err != nil {
		return slash.Answered("", err)
	}
	verb := "status"
	if len(given.Words) > 0 {
		verb = strings.ToLower(given.Words[0])
	}
	switch {
	case len(given.Words) > 1:
	case slash.Helping(verb):
		return help(), nil
	case verb == "status":
		return c.status(call.Config)
	case verb == "on" || verb == "off":
		if call.Commands != nil {
			return "", errors.New("Toggling the relay is disabled in this chat. Use the Relay page in icebath.")
		}
		// The relay serves the profile's model accounts to the programs holding its keys, so turning it on is refused to a sender who
		// may not lower a protection (tools.GuardOf), as a ConfigService write of its switch needs CanLower. Turning it off is always
		// allowed.
		if why := tools.GuardOf(ctx); verb == "on" && why != "" {
			return "", errors.New("The relay serves this profile's model accounts to other programs, so it was not turned on. " + why)
		}
		if err := call.Config.Set(relayconfig.Enabled, verb == "on"); err != nil {
			return "", err
		}
		if verb == "off" {
			return "Relay will stop accepting requests within a few seconds.", nil
		}
		return "Relay will begin accepting requests from authorized clients within a few seconds. Create keys on the Relay page in icebath. " +
			relayconfig.Notice, nil
	}
	return slash.Answered("", given.Wrong("Unknown /relay subcommand: "+strings.Join(given.Words, " ")+"."))
}

// help returns usage text for /relay.
func help() string {
	return "/relay " + usage + "\n" +
		"Show relay status, listening address, and client usage.\n" +
		"  on, off: enable or disable the relay for authorized clients\n" +
		"Create client keys on the Relay page in icebath (each key is shown once).\n" + relayconfig.Notice
}

// status formats the profile's relay status and client usage summary.
func (c commands) status(cfg *config.Config) (string, error) {
	standing := c.relay.Standing(cfg)
	var b strings.Builder
	switch {
	case !standing.On:
		b.WriteString("Relay is off.\n")
	case standing.Listening:
		b.WriteString("Relay is listening at http://" + standing.Address + "/v1.\n")
	default:
		b.WriteString("Relay is enabled but not listening. " + standing.Problem + "\n")
	}
	clients, err := c.relay.Clients(cfg)
	if err != nil {
		return "", err
	}
	if len(clients) == 0 {
		b.WriteString("No clients configured.\n")
	}
	for _, client := range clients {
		line := fmt.Sprintf("- %s: %s, %s in, %s out", client.Name, strs.Count(int(client.Used.Requests), "request"),
			strs.Count(int(client.Used.Input+client.Used.CacheRead), "token"), strs.Count(int(client.Used.Output), "token"))
		if client.Used.Cost > 0 {
			line += fmt.Sprintf(", $%.2f", client.Used.Cost)
		}
		if client.Limit > 0 {
			line += fmt.Sprintf(", limit %d/min", client.Limit)
		}
		b.WriteString(line + "\n")
	}
	b.WriteString(relayconfig.Notice)
	return b.String(), nil
}
