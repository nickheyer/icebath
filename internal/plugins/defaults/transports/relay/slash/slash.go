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
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What /relay takes
const usage = "[status | on | off]"

type commands struct {
	relay *relayserver.Relay
}

func Register(registry *slash.Registry, relay *relayserver.Relay) {
	registry.Register(commands{relay: relay})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: relayconfig.Name, Usage: usage, Help: "See how the relay of your providers stands, or turn it on or off",
		Run: c.run}}
}

// Runs the words after /relay for the session's profile: alone or with status, how the relay stands; on and off turn it on or off, which a
// chat that limits its commands does not offer, as the relay lends the profile's sign-ins. Keys are made on its page in icebath alone,
// where they are shown once
func (c commands) run(_ context.Context, call *slash.Call) (string, error) {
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
			return "", errors.New("Turning the relay on or off is not offered in this chat, as it lends your sign-ins. Use the page of the relay " +
				"in icebath.")
		}
		if err := call.Config.Set(relayconfig.Enabled, verb == "on"); err != nil {
			return "", err
		}
		if verb == "off" {
			return "The relay stops taking requests within a few seconds.", nil
		}
		return "The relay takes requests within a few seconds, from programs that hold a key of it. Make keys on its page in icebath. " +
			relayconfig.Notice, nil
	}
	return slash.Answered("", given.Wrong(strings.Join(given.Words, " ")+" is nothing /relay does."))
}

// What /relay takes and does
func help() string {
	return "/relay " + usage + "\n" +
		"Says how the relay stands: whether it takes requests, where, and its clients with what each used.\n" +
		"  on, off: the relay takes requests from programs that hold a key of it, or stops\n" +
		"Keys are made on the page of the relay in icebath, where each is shown once.\n" + relayconfig.Notice
}

// How the relay of the profile stands, as text
func (c commands) status(cfg *config.Config) (string, error) {
	standing := c.relay.Standing(cfg)
	var b strings.Builder
	switch {
	case !standing.On:
		b.WriteString("The relay is off.\n")
	case standing.Listening:
		b.WriteString("The relay takes requests at http://" + standing.Address + "/v1.\n")
	default:
		b.WriteString("The relay is on but takes no requests. " + standing.Problem + "\n")
	}
	clients, err := c.relay.Clients(cfg)
	if err != nil {
		return "", err
	}
	if len(clients) == 0 {
		b.WriteString("It has no clients yet. Make one on its page in icebath.\n")
	}
	for _, client := range clients {
		line := fmt.Sprintf("- %s: %s, %s in, %s out", client.Name, strs.Count(int(client.Used.Requests), "request"),
			strs.Count(int(client.Used.Input+client.Used.CacheRead), "token"), strs.Count(int(client.Used.Output), "token"))
		if client.Used.Cost > 0 {
			line += fmt.Sprintf(", $%.2f", client.Used.Cost)
		}
		if client.Limit > 0 {
			line += fmt.Sprintf(", at most %d a minute", client.Limit)
		}
		b.WriteString(line + "\n")
	}
	b.WriteString(relayconfig.Notice)
	return b.String(), nil
}
