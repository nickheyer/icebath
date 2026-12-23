package slash

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	relayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/relay/config"
	relayserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/relay/server"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// usage describes the /relay command arguments.
const usage = "[status | on [confirm] | off | add <name> [provider ...] [limit <n>] | renew <name> | remove <name> | limit <name> <n> | " +
	"allow <name> [provider ...] | models]"

// keyed lists the verbs that issue a relay key or widen what a client may do, which a restricted chat and a sender who may not lower a
// protection (tools.GuardOf) are refused.
var keyed = map[string]bool{"add": true, "renew": true, "limit": true, "allow": true}

type commands struct {
	relay     *relayserver.Relay
	providers *provider.Registry
}

func Register(registry *slash.Registry, relay *relayserver.Relay, providers *provider.Registry) {
	registry.Register(commands{relay: relay, providers: providers})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: relayconfig.Name, UiAction: slash.OpenView(relayconfig.Name), Usage: usage,
		Help: "Show the relay, turn it on or off, and manage the application keys it accepts", Run: c.run, Values: c.values}}
}

// values offers the relay's clients for the <name> placeholder and the profile's providers for the [provider ...] placeholder.
func (c commands) values(_ context.Context, ask slash.Ask) []slash.Value {
	if ask.Config == nil {
		return nil
	}
	var out []slash.Value
	switch strings.ToLower(ask.Hole) {
	case "name":
		if len(ask.Words) > 0 && strings.EqualFold(ask.Words[0], "add") || c.relay == nil {
			return nil
		}
		clients, _ := c.relay.Clients(ask.Config)
		for _, client := range clients {
			out = append(out, slash.Value{Text: client.Name, About: strs.Count(int(client.Used.Requests), "request")})
		}
	case "provider":
		if c.providers == nil {
			return nil
		}
		for _, instance := range c.providers.Instances(ask.Config) {
			out = append(out, slash.Value{Text: instance.ID, About: instance.Label()})
		}
	}
	return out
}

// run handles the /relay verbs.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return slash.Answered("", slash.Wrong(relayconfig.Name, usage, strs.Sentence(err.Error())))
	}
	given, err := slash.Parse(relayconfig.Name, "", usage, slash.Options{}, call.Argument, words)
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
		return c.status(call.Config)
	case verb == "on" && (len(rest) == 0 || len(rest) == 1 && strings.EqualFold(rest[0], "confirm")), verb == "off" && len(rest) == 0:
		if limited {
			return "", errors.New("Toggling the relay is not allowed in this chat.")
		}
		// The relay serves the profile's model accounts to the programs holding its keys, so turning it on is refused to a sender who
		// may not lower a protection (tools.GuardOf), as a ConfigService write of its switch needs CanLower. Turning it off is always
		// allowed.
		if why := tools.GuardOf(ctx); verb == "on" && why != "" {
			return "", errors.New("The relay serves this profile's model accounts to other programs, so it was not turned on. " + why)
		}
		if verb == "off" {
			if err := call.Config.Set(relayconfig.Enabled, false); err != nil {
				return "", err
			}
			return "Relay will stop accepting requests within a few seconds.", nil
		}
		switch {
		case call.Config.GetBool(relayconfig.Enabled):
			return "The relay is already on. " + relayconfig.Notice, nil
		case len(rest) == 0:
			// relay.enabled carries this consent, which ConfigService asks for too: the user turns the relay on after reading it.
			return "Enable relay? " + relayconfig.Notice + " Run /relay on confirm to turn it on.", nil
		}
		if err := call.Config.Set(relayconfig.Enabled, true); err != nil {
			return "", err
		}
		return "Relay will begin accepting requests from authorized clients within a few seconds. Create a key for each application with " +
			"/relay add <name>. " + relayconfig.Notice, nil
	case keyed[verb] && limited:
		return "", errors.New("Managing relay keys is not allowed in this chat.")
	case keyed[verb] && tools.GuardOf(ctx) != "":
		return "", errors.New("Relay keys let other programs use this profile's model accounts, so this was not done. " + tools.GuardOf(ctx))
	case (verb == "add" || verb == "renew") && !access.Local(call.Platform):
		return "", errors.New("Relay keys are shown only to a client on this computer.")
	case verb == "add" && len(rest) > 0:
		providers, limit, err := adding(rest[1:], given)
		if err != nil {
			return slash.Answered("", err)
		}
		key, err := c.relay.AddClient(call.Config, rest[0], providers, limit)
		if err != nil {
			return "", err
		}
		return made(c.relay.Standing(call.Config), rest[0], key), nil
	case verb == "renew" && len(rest) == 1:
		key, err := c.relay.RenewClient(call.Config, rest[0])
		if err != nil {
			return "", err
		}
		return made(c.relay.Standing(call.Config), rest[0], key) + "\nIts old key stopped working.", nil
	case verb == "remove" && len(rest) == 1:
		if err := c.relay.RemoveClient(call.Config, rest[0]); err != nil {
			return "", err
		}
		return "Removed " + rest[0] + ". Its key stopped working.", nil
	case verb == "limit" && len(rest) == 2:
		n, err := strconv.Atoi(rest[1])
		if err != nil || n < 0 {
			return slash.Answered("", given.Wrong("The limit is a whole number of requests per minute. 0 removes the limit."))
		}
		updated, err := c.relay.UpdateClient(call.Config, rest[0], nil, false, &n)
		if err != nil {
			return "", err
		}
		return updated.Name + " may send " + limitSaid(updated.Limit) + ".", nil
	case verb == "allow" && len(rest) > 0:
		updated, err := c.relay.UpdateClient(call.Config, rest[0], rest[1:], true, nil)
		if err != nil {
			return "", err
		}
		return updated.Name + " may use " + providersSaid(updated.Providers) + ".", nil
	case verb == "models" && len(rest) == 0:
		offered := c.relay.Models(ctx, call.Config, relayserver.Client{})
		if len(offered) == 0 {
			return "The relay has nothing to offer yet. Check relay.providers and the providers in /providers.", nil
		}
		lines := []string{"Model IDs an application sends through the relay:"}
		for _, model := range offered {
			lines = append(lines, "- "+model.ID)
		}
		return strings.Join(lines, "\n"), nil
	}
	return slash.Answered("", given.Wrong("Unknown /relay command: "+strings.Join(given.Words, " ")+"."))
}

// adding reads the words after the name of a new client: the providers it may use, then limit and a number of requests per minute.
func adding(words []string, given slash.Given) ([]string, int, error) {
	limit := 0
	if n := len(words); n >= 2 && strings.EqualFold(words[n-2], "limit") {
		parsed, err := strconv.Atoi(words[n-1])
		if err != nil || parsed < 0 {
			return nil, 0, given.Wrong("The limit is a whole number of requests per minute. 0 removes the limit.")
		}
		limit, words = parsed, words[:n-2]
	}
	return words, limit, nil
}

// made words a key just issued for a client and how an application uses it.
func made(standing relayserver.Standing, name, key string) string {
	return "Key for " + name + ", shown this once: " + key + "\n" +
		"Configure the application with the base URL " + standing.URL + ", this key, and model IDs formatted as provider/model " +
		"(/relay models lists them)."
}

// limitSaid words a requests-per-minute limit.
func limitSaid(limit int) string {
	if limit <= 0 {
		return "any number of requests"
	}
	return strs.Count(limit, "request") + " a minute"
}

// providersSaid words the providers a client may use.
func providersSaid(providers []string) string {
	if len(providers) == 0 {
		return "every provider the relay offers"
	}
	return strs.And(providers)
}

// help returns usage text for /relay.
func help() string {
	return "/relay " + usage + "\n" +
		"Show relay status, listening address, and client usage.\n" +
		"  on, off: turn the relay on (after confirming the provider terms with on confirm) or off\n" +
		"  add <name>: create a key for an application, optionally limited to some providers and to a number of requests a minute. " +
		"The key is shown once, only to a client on this computer\n" +
		"  renew <name>: replace a client's key. The old key stops working at once\n" +
		"  remove <name>: delete a client and its key\n" +
		"  limit <name> <n>: set how many requests a minute a client may send. 0 removes the limit\n" +
		"  allow <name> [provider ...]: set the providers a client may use. Naming none allows every provider\n" +
		"  models: list the model IDs an application sends\n" + relayconfig.Notice
}

// status formats the profile's relay status and client usage summary.
func (c commands) status(cfg *config.Config) (string, error) {
	standing := c.relay.Standing(cfg)
	var b strings.Builder
	switch {
	case !standing.On:
		b.WriteString("Relay is off.\n")
	case standing.Listening:
		b.WriteString("Relay is listening at " + standing.URL + ".\n")
	default:
		b.WriteString("Relay is enabled but not listening. " + standing.Problem + "\n")
	}
	clients, err := c.relay.Clients(cfg)
	if err != nil {
		return "", err
	}
	if len(clients) == 0 {
		b.WriteString("No clients configured. Create a key for each application with /relay add <name>.\n")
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
		if len(client.Providers) > 0 {
			line += ", " + strs.And(client.Providers) + " only"
		}
		b.WriteString(line + "\n")
	}
	b.WriteString(relayconfig.Notice)
	return b.String(), nil
}
