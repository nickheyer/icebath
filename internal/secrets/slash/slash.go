package slash

import (
	"context"
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	secretsserver "github.com/lotekrelay/icebath/v2/internal/secrets/server"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/internal/status"
	secretsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/secrets/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// usage is how /secrets is called.
const usage = "[@profile] [status [<store>] | reload | on <store> | off <store> | order [<store>...] | set <store> <VARIABLE> <reference> | " +
	"rename <store> <VARIABLE> <NEW_NAME> | remove <store> <VARIABLE> | sync <store> [apply] | forget <store> | <store or words to search>]"

// guide is what /secrets help answers.
const guide = "**/secrets**: the secret stores that load API keys and other variables into a profile.\n" +
	"\n" +
	"  `/secrets`                               The stores that are on and what they loaded\n" +
	"  `status [store]`                         Every store, or one, with its state, its settings and what its last load did\n" +
	"  `reload`                                 Load every store again\n" +
	"  `on <store>`, `off <store>`              Turn a store on, or off while keeping its settings and its token\n" +
	"  `order [store...]`                       The order stores are asked in, or put the stores named first\n" +
	"  `set <store> <VARIABLE> <reference>`     Fill a variable from a mapped store, such as /secrets set onepassword OPENAI_API_KEY " +
	"op://Private/OpenAI/credential\n" +
	"  `rename <store> <VARIABLE> <NEW_NAME>`   Rename a variable a mapped store fills\n" +
	"  `remove <store> <VARIABLE>`              Stop filling a variable from a mapped store\n" +
	"  `sync <store> [apply]`                   Load one store now and say what it does with each variable, and with apply set them now\n" +
	"  `forget <store>`                         Remove the store's token from the keys file\n" +
	"\n" +
	"Start with @profile to act on another profile. Tokens are never typed in chat: set a store up or replace its token from your " +
	"icebath client."

// nothing is what the bare /secrets answers when no store is on.
const nothing = "No secret store is on for this profile. Turn one on with /secrets on <store>, and see every store with /secrets status."

type commands struct {
	verbs *secretsserver.Verbs
	told  status.Registrant
}

// Register adds /secrets to registry. verbs are what SecretService does, and told is this feature's own status, which the bare command
// answers with.
func Register(registry *slash.Registry, verbs *secretsserver.Verbs, told status.Registrant) {
	c := commands{verbs: verbs, told: told}
	registry.Register(slash.Commands{{
		Name:        "secrets",
		Usage:       usage,
		Help:        "Load API keys from a password manager or a command",
		Run:         c.run,
		Values:      c.values,
		LocalOnly:   true,
		Sessionless: true,
		ReadOnly:    true,
		UiAction:    slash.OpenView("secrets"),
		// Loading secrets past the settings, or changing which secret a variable gets, holds the caller as SecretService does.
		Who: []slash.Who{{Verbs: []string{"on", "off", "order *", "set", "rename", "sync"}, Callers: slash.Clients, Grant: server.CanLower,
			Because: "changes the secrets loaded into this profile"}},
	}})
}

// run answers /secrets for the profile an "@profile" prefix names, or the caller's: bare with the stores that are on, after a verb with
// what the verb did, and after anything else with the store it names or the stores that are on.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	cfg, rest := call.Config, strings.TrimSpace(call.Argument)
	if named, after := profile.Split(call.Argument); named != "" {
		reached, err := views.Profile(ctx, cfg, named)
		if err != nil {
			return "", err
		}
		cfg, rest = reached, after
	}
	if away := cfg.Away(); away != nil {
		return "", errors.New(away.Error())
	}
	words, err := strs.Chat(rest)
	if err != nil {
		return slash.Answered("", slash.Wrong("secrets", usage, strs.Sentence(err.Error())))
	}
	if len(words) == 0 {
		call.Open(slash.OpenView("secrets").WithArgument(strings.TrimSpace(call.Argument)))
		return views.Told(nothing, c.told)(ctx, cfg, call, "")
	}
	verb := strings.ToLower(words[0].Text)
	if slash.Helping(verb) || slash.Asked(words[1:], 0) {
		return guide, nil
	}
	given, err := slash.Parse("secrets", verb, usage, slash.Options{}, rest, words[1:])
	if err != nil {
		return slash.Answered("", err)
	}
	return slash.Answered(c.verb(ctx, call, cfg, verb, given, rest))
}

// verb does what verb says with the words given after it, and answers anything that is no verb with the store it names or the stores
// that are on.
func (c commands) verb(ctx context.Context, call *slash.Call, cfg *config.Config, verb string, given slash.Given, rest string) (string, error) {
	switch verb {
	case "status":
		if len(given.Words) > 1 {
			return "", given.Wrong("Name one store, or none for every store.")
		}
		store := ""
		if len(given.Words) == 1 {
			store = c.verbs.Named(cfg, given.Words[0])
		}
		return stores(c.verbs.Sources(ctx, cfg, false), store)
	case "reload":
		if len(given.Words) > 0 {
			return "", given.Wrong("/secrets reload takes nothing after it.")
		}
		said, err := stores(c.verbs.Reload(ctx, cfg), "")
		if err != nil {
			return "", err
		}
		return "Loaded every store again.\n\n" + said, nil
	case "on", "off":
		name, err := given.One("Name the store to turn " + verb + ", such as /secrets " + verb + " onepassword.")
		if err != nil {
			return "", err
		}
		return c.verbs.Switch(ctx, cfg, c.verbs.Named(cfg, name), verb == "on")
	case "order":
		if len(given.Words) == 0 {
			return "Stores are asked in this order: " + c.verbs.Order(cfg) + ". Mapped stores are asked before bulk stores, and the first " +
				"store with a value wins. Put stores first by sending /secrets order with their names.", nil
		}
		names := make([]string, len(given.Words))
		for i, word := range given.Words {
			names[i] = c.verbs.Named(cfg, word)
		}
		return c.verbs.Reorder(cfg, names)
	case "set":
		if len(given.Words) != 3 {
			return "", given.Wrong("Give the store, the variable and the reference, such as /secrets set onepassword OPENAI_API_KEY " +
				"op://Private/OpenAI/credential.")
		}
		return c.verbs.Bind(cfg, c.verbs.Named(cfg, given.Words[0]), given.Words[1], given.Words[2], false)
	case "rename":
		if len(given.Words) != 3 {
			return "", given.Wrong("Give the store, the variable and its new name, such as /secrets rename onepassword API_KEY OPENAI_API_KEY.")
		}
		return c.verbs.Rename(cfg, c.verbs.Named(cfg, given.Words[0]), given.Words[1], given.Words[2])
	case "remove":
		if len(given.Words) != 2 {
			return "", given.Wrong("Give the store and the variable, such as /secrets remove onepassword OPENAI_API_KEY.")
		}
		return c.verbs.Unbind(cfg, c.verbs.Named(cfg, given.Words[0]), given.Words[1])
	case "sync":
		apply := len(given.Words) == 2 && strings.EqualFold(given.Words[1], "apply")
		if len(given.Words) == 0 || len(given.Words) > 2 || len(given.Words) == 2 && !apply {
			return "", given.Wrong("Name the store, and add apply to set its variables now, such as /secrets sync bitwarden apply.")
		}
		return c.sync(ctx, cfg, c.verbs.Named(cfg, given.Words[0]), apply)
	case "forget":
		name, err := given.One("Name the store whose token to remove, such as /secrets forget bitwarden.")
		if err != nil {
			return "", err
		}
		return c.verbs.Forget(cfg, c.verbs.Named(cfg, name))
	}
	call.Open(slash.OpenView("secrets").WithArgument(strings.TrimSpace(call.Argument)))
	if name := c.verbs.Named(cfg, rest); c.verbs.Has(cfg, name) {
		return stores(c.verbs.Sources(ctx, cfg, false), name)
	}
	return views.Told(nothing, c.told)(ctx, cfg, call, rest)
}

// stores says every store of listed, or the store named store, with its state, what it says about itself and what its last load did,
// and the variables more than one store supplies.
func stores(listed *secretsv1.SourcesResponse, store string) (string, error) {
	var blocks, names []string
	for _, source := range listed.GetSources() {
		names = append(names, source.GetName())
		if store == "" || source.GetName() == store {
			blocks = append(blocks, described(source))
		}
	}
	switch {
	case store != "" && len(blocks) == 0:
		return "", errors.New("icebath has no secret store named " + store + ". Stores: " + strs.And(names) + ".")
	case len(blocks) == 0:
		return "No secret store is installed.", nil
	case store == "":
		for _, conflict := range listed.GetConflicts() {
			blocks = append(blocks, "Conflict: "+strs.Full(conflict))
		}
	}
	return strings.Join(blocks, "\n\n"), nil
}

// described says one store: its state, how it loads, what it lacks, its token, what it says about itself, its mappings and what its
// last load did.
func described(source *secretsv1.Source) string {
	lines := []string{"**" + source.GetLabel() + "** (" + source.GetName() + "): " + standing(source)}
	loads := "Every secret in the store, under its own name"
	if source.GetShape() == secrets.Mapped {
		loads = "Each variable mapped to it"
	}
	lines = append(lines, "- Loads: "+loads)
	if lacks := source.GetLacks(); lacks != "" {
		lines = append(lines, "- Missing: "+strs.Full(lacks))
	}
	if env := source.GetTokenEnv(); env != "" {
		set := "not set"
		if source.GetTokenSet() {
			set = "set"
		}
		lines = append(lines, "- Token: "+env+", "+set)
	}
	for _, fact := range source.GetFacts() {
		lines = append(lines, "- "+fact.GetLabel()+": "+fact.GetValue())
	}
	for _, binding := range source.GetBindings() {
		lines = append(lines, "- "+binding.GetVariable()+" from "+binding.GetReference())
	}
	for _, kept := range []struct {
		label string
		names []string
	}{{"Set", source.GetApplied()}, {"Left as you set them", source.GetExisting()}, {"Set by a store before it", source.GetClaimed()},
		{"Hold a store token or kept by icebath", source.GetProtected()}, {"Not variable names", source.GetInvalid()}} {
		if len(kept.names) > 0 {
			lines = append(lines, "- "+kept.label+": "+strings.Join(kept.names, ", "))
		}
	}
	if failure := source.GetError(); failure != "" {
		lines = append(lines, "- Last load failed: "+strs.Full(failure))
		if remedy := source.GetRemedy(); remedy != "" {
			lines = append(lines, "- Fix: "+strs.Full(remedy))
		}
	}
	for _, warning := range source.GetWarnings() {
		lines = append(lines, "- Warning: "+strs.Full(warning))
	}
	return strings.Join(lines, "\n")
}

// standing says in a few words whether a store is on and what it fills or lacks.
func standing(source *secretsv1.Source) string {
	switch {
	case !source.GetEnabled():
		return "Off"
	case source.GetNeeds() != "":
		return "On, " + strs.Lower(source.GetNeeds())
	}
	return "On, fills " + strs.Count(int(source.GetFills()), "variable")
}

// sync loads the store named name now and says what the load does with each variable, and sets them now when apply is set.
func (c commands) sync(ctx context.Context, cfg *config.Config, name string, apply bool) (string, error) {
	previewed, err := c.verbs.Preview(ctx, cfg, name, apply)
	if err != nil {
		return "", err
	}
	label := c.verbs.Label(cfg, name)
	var lines []string
	set := 0
	for _, outcome := range previewed.GetOutcomes() {
		lines = append(lines, "- "+outcome.GetName()+": "+outcome.GetSaid())
		if action := outcome.GetAction(); action == secretsv1.Action_ACTION_EXPORTED || action == secretsv1.Action_ACTION_OVERRODE {
			set++
		}
	}
	for _, warning := range previewed.GetWarnings() {
		lines = append(lines, "Warning: "+strs.Full(warning))
	}
	head := label + " loaded. Nothing changed: icebath loads these on every start, and /secrets sync " + name + " apply sets them now."
	switch {
	case len(previewed.GetOutcomes()) == 0 && c.verbs.Shape(cfg, name) == secrets.Mapped:
		head = label + " fills no variable yet. Map one with /secrets set " + name + " <VARIABLE> <reference>."
	case len(previewed.GetOutcomes()) == 0:
		head = label + " holds no secret."
	case apply:
		head = label + " set " + strs.Count(set, "variable") + " in this profile now."
	}
	return strings.TrimSpace(head + "\n" + strings.Join(lines, "\n")), nil
}

// values offers the stores of the profile for a store and the variables a mapped store fills for a variable.
func (c commands) values(ctx context.Context, ask slash.Ask) []slash.Value {
	cfg, words := ask.Config, ask.Words
	if cfg == nil {
		return nil
	}
	if len(words) > 0 && strings.HasPrefix(words[0], "@") {
		reached, err := views.Profile(ctx, cfg, strings.TrimPrefix(words[0], "@"))
		if err != nil {
			return nil
		}
		cfg, words = reached, words[1:]
	}
	switch ask.Hole {
	case "store":
		var out []slash.Value
		for _, source := range c.verbs.Sources(ctx, cfg, true).GetSources() {
			out = append(out, slash.Value{Text: source.GetName(), About: source.GetLabel()})
		}
		return out
	case "VARIABLE":
		if len(words) < 2 {
			return nil
		}
		var out []slash.Value
		for _, variable := range c.verbs.Variables(cfg, c.verbs.Named(cfg, words[1])) {
			out = append(out, slash.Value{Text: variable})
		}
		return out
	}
	return nil
}
