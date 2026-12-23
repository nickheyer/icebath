package slash

import (
	"context"
	"strconv"
	"strings"

	providerserver "github.com/lotekrelay/icebath/v2/internal/provider/server"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Usage of /providers: the view and its search words, then each change the command makes.
const usage = "[@profile] [words to search] | [@profile] add <kind> [address] | [@profile] connect <provider or kind> key <key> | " +
	"[@profile] connect <provider or kind> env <variable> | [@profile] address <provider> <address> [<key>] | " +
	"[@profile] enable <provider> | [@profile] disable <provider> | " +
	"[@profile] timeouts <provider> <model> <seconds> [<idle seconds>] | [@profile] timeouts <provider> <model> off | " +
	"[@profile] limits <provider> [<model>] <field=value>... | [@profile] limits <provider> [<model>] off"

// Register adds /providers to registry. told is this feature's own status, which the command answers with for a client that has no
// providers view, and verbs are the provider changes the command makes.
func Register(registry *slash.Registry, told status.Registrant, verbs *providerserver.Verbs) {
	view := views.Status("providers", usage, "Add providers and connect your accounts",
		"This profile has no model provider yet. /setup walks through adding one.", told)
	command := view
	command.Aliases = []string{"connect", "logins"}
	// A change of the providers holds the caller as ProviderService holds the same change.
	command.Who = []slash.Who{{Verbs: []string{"add", "connect", "address", "enable", "disable", "timeouts", "limits"}, Callers: slash.Clients,
		Grant: server.CanLower, Because: "changes the providers of the profile"}}
	command.Run = func(ctx context.Context, call *slash.Call) (string, error) {
		said, changed, err := change(ctx, call, verbs)
		if changed {
			return slash.Answered(said, err)
		}
		return view.Run(ctx, call)
	}
	registry.Register(slash.Commands{command})
}

// change makes the change call asks for and reports whether the call asks for one at all: a call that names none opens the view.
func change(ctx context.Context, call *slash.Call, verbs *providerserver.Verbs) (string, bool, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return "", true, slash.Wrong("providers", usage, strs.Sentence(err.Error()))
	}
	cfg := call.Config
	if len(words) > 0 && strings.HasPrefix(words[0].Text, "@") {
		named := strings.TrimPrefix(words[0].Text, "@")
		if len(words) < 2 || !isChange(words[1].Text) {
			return "", false, nil
		}
		if cfg, err = views.Profile(ctx, cfg, named); err != nil {
			return "", true, err
		}
		words = words[1:]
	}
	if len(words) == 0 || !isChange(words[0].Text) {
		return "", false, nil
	}
	verb := strings.ToLower(words[0].Text)
	given, err := slash.Parse("providers", verb, usage, slash.Options{}, call.Argument, words)
	if err != nil {
		return "", true, err
	}
	profile, args := cfg.Profile(), given.Words[1:]
	switch verb {
	case "add":
		if len(args) < 1 || len(args) > 2 {
			return "", true, given.Wrong("/providers add takes a provider kind and, for a kind that needs one, the address of its server.")
		}
		address := ""
		if len(args) == 2 {
			address = args[1]
		}
		said, err := verbs.Add(ctx, profile, args[0], address)
		return said, true, err
	case "connect":
		if len(args) != 3 {
			return "", true, given.Wrong("/providers connect takes a provider or kind, then key <key> or env <variable>.")
		}
		said, err := verbs.Connect(ctx, profile, args[0], args[1], args[2])
		return said, true, err
	case "address":
		if len(args) < 2 || len(args) > 3 {
			return "", true, given.Wrong("/providers address takes a provider, its new address, and the API key for that address when it " +
				"needs one.")
		}
		var key *string
		if len(args) == 3 {
			key = &args[2]
		}
		said, err := verbs.Address(ctx, profile, args[0], args[1], key)
		return said, true, err
	case "enable", "disable":
		if len(args) != 1 {
			return "", true, given.Wrong("/providers " + verb + " takes the provider to " + verb + ".")
		}
		said, err := verbs.Enable(ctx, profile, args[0], verb == "enable")
		return said, true, err
	case "timeouts":
		return timeouts(ctx, given, verbs, profile, args)
	}
	return limits(ctx, given, verbs, profile, args)
}

// isChange reports whether word asks /providers to change something rather than open the view.
func isChange(word string) bool {
	switch strings.ToLower(word) {
	case "add", "connect", "address", "enable", "disable", "timeouts", "limits":
		return true
	}
	return false
}

// timeouts sets or clears the timeouts of one model of a provider.
func timeouts(ctx context.Context, given slash.Given, verbs *providerserver.Verbs, profile string, args []string) (string, bool, error) {
	if len(args) < 3 || len(args) > 4 {
		return "", true, given.Wrong("/providers timeouts takes a provider, a model, and the seconds a request may take, then the seconds " +
			"its stream may stay silent, or off.")
	}
	if strings.EqualFold(args[2], "off") && len(args) == 3 {
		said, err := verbs.ClearTimeouts(ctx, profile, args[0], args[1])
		return said, true, err
	}
	seconds, err := strconv.ParseFloat(args[2], 64)
	if err != nil || seconds <= 0 {
		return "", true, given.Wrong(strs.Typed(args[2]) + " is not a number of seconds above zero.")
	}
	idle := 0.0
	if len(args) == 4 {
		if idle, err = strconv.ParseFloat(args[3], 64); err != nil || idle <= 0 {
			return "", true, given.Wrong(strs.Typed(args[3]) + " is not a number of seconds above zero.")
		}
	}
	said, err := verbs.Timeouts(ctx, profile, args[0], args[1], seconds, idle)
	return said, true, err
}

// limits changes or clears the limit and ability overrides of a provider, or of one of its models.
func limits(ctx context.Context, given slash.Given, verbs *providerserver.Verbs, profile string, args []string) (string, bool, error) {
	if len(args) < 2 {
		return "", true, given.Wrong("/providers limits takes a provider, a model when the change is for one model, then field=value " +
			"words or off.")
	}
	name, model, rest := args[0], "", args[1:]
	if !strings.Contains(rest[0], "=") && !strings.EqualFold(rest[0], "off") {
		model, rest = rest[0], rest[1:]
	}
	if len(rest) == 1 && strings.EqualFold(rest[0], "off") {
		said, err := verbs.ClearLimits(ctx, profile, name, model)
		return said, true, err
	}
	asked := map[string]string{}
	for _, word := range rest {
		field, value, ok := strings.Cut(word, "=")
		if !ok || strings.TrimSpace(field) == "" {
			return "", true, given.Wrong(strs.Typed(word) + " is not a field=value word, such as tools=on.")
		}
		asked[strings.ToLower(strings.TrimSpace(field))] = value
	}
	said, err := verbs.Limits(ctx, profile, name, model, asked)
	return said, true, err
}
