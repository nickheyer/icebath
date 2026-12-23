package slash

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/internal/vault"
	vaultserver "github.com/lotekrelay/icebath/v2/internal/vault/server"
	vaultv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/vault/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// usage is how /vault is called.
const usage = "[@profile] [list | item <handle> | add <kind> <name> <site> [<field=value>...] | change <handle> <field> <value> | " +
	"remove <handle> | managers | on <manager> | off <manager> | lock [<manager>] | key | key move keychain | key move file | " +
	"<password manager, key or words to search>]"

// guide is what /vault help answers.
const guide = "**/vault**: the autofill vault, which keeps the accounts, cards and addresses the agent fills into web pages without " +
	"seeing a password or a card number.\n" +
	"\n" +
	"  `/vault`                                   The vault key and the password managers\n" +
	"  `list`                                     Every item with its handle\n" +
	"  `item <handle>`                            One item and its fields, a secret field only as set or not\n" +
	"  `add <kind> <name> <site> [field=value...]`  Save an item whose fields hold no secret, such as /vault add address Home " +
	"https://shop.example.com address_line1=\"1 Main St\" city=Springfield postal_code=12345 country=US\n" +
	"  `change <handle> <field> <value>`          Change a field that holds no secret, such as name, site or identifier\n" +
	"  `remove <handle>`                          Remove an item for good\n" +
	"  `managers`                                 The password managers and their state\n" +
	"  `on <manager>`, `off <manager>`            Let the agent use the accounts of a password manager, or stop it\n" +
	"  `lock [manager]`                           Lock one password manager, or every one\n" +
	"  `key`, `key move keychain|file`            Where the vault key is, and move it\n" +
	"\n" +
	"Start with @profile to act on another profile. Passwords, card numbers, security codes, authenticator keys and master passwords " +
	"are never typed in chat: add or change them, and unlock a password manager, from your icebath client."

// nothing is what the bare /vault answers when the vault has nothing to report.
const nothing = "The autofill vault holds nothing for this profile."

// unlocked is what /vault unlock answers, since a master password is never typed in chat.
const unlocked = "A master password is never typed in chat. Unlock the password manager from your icebath client, or let the agent " +
	"ask you for it when it signs in."

type commands struct {
	verbs *vaultserver.Verbs
	told  status.Registrant
}

// Register adds /vault to registry. verbs are what VaultService does, and told is this feature's own status, which the bare command
// answers with.
func Register(registry *slash.Registry, verbs *vaultserver.Verbs, told status.Registrant) {
	c := commands{verbs: verbs, told: told}
	registry.Register(slash.Commands{{
		Name:        "vault",
		Usage:       usage,
		Help:        "Manage accounts, cards and addresses for autofill",
		Run:         c.run,
		Values:      c.values,
		LocalOnly:   true,
		Sessionless: true,
		ReadOnly:    true,
		UiAction:    slash.OpenView("vault"),
		// Changing which passwords the agent may fill or where the vault key is kept holds the caller as VaultService does.
		Who: []slash.Who{{Verbs: []string{"on", "off", "key move"}, Callers: slash.Clients, Grant: server.CanLower,
			Because: "changes what the agent may sign in with"}},
	}})
}

// run answers /vault for the profile an "@profile" prefix names, or the caller's: bare with the vault key and the password managers,
// after a verb with what the verb did, and after anything else with the password manager it names or the vault state.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	cfg, rest := call.Config, strings.TrimSpace(call.Argument)
	if named, after := profile.Split(call.Argument); named != "" {
		reached, err := views.Profile(ctx, cfg, named)
		if err != nil {
			return "", err
		}
		cfg, rest = reached, after
	}
	words, err := strs.Chat(rest)
	if err != nil {
		return slash.Answered("", slash.Wrong("vault", usage, strs.Sentence(err.Error())))
	}
	if len(words) == 0 {
		call.Open(slash.OpenView("vault").WithArgument(strings.TrimSpace(call.Argument)))
		return views.Told(nothing, c.told)(ctx, cfg, call, "")
	}
	verb := strings.ToLower(words[0].Text)
	if slash.Helping(verb) || slash.Asked(words[1:], 0) {
		return guide, nil
	}
	given, err := slash.Parse("vault", verb, usage, slash.Options{}, rest, words[1:])
	if err != nil {
		return slash.Answered("", err)
	}
	return slash.Answered(c.verb(ctx, call, cfg, verb, given, rest))
}

// verb does what verb says with the words given after it, and answers anything that is no verb with the password manager it names or
// the vault state.
func (c commands) verb(ctx context.Context, call *slash.Call, cfg *config.Config, verb string, given slash.Given, rest string) (string, error) {
	switch verb {
	case "list":
		if len(given.Words) > 0 {
			return "", given.Wrong("/vault list takes nothing after it.")
		}
		listed, err := c.verbs.List(ctx, cfg, false)
		if err != nil {
			return "", err
		}
		return items(listed), nil
	case "item":
		handle, err := given.One("Name the item by its handle, which /vault list shows.")
		if err != nil {
			return "", err
		}
		found, err := c.verbs.Item(ctx, cfg, handle)
		if err != nil {
			return "", err
		}
		return described(found), nil
	case "add":
		return c.add(cfg, given)
	case "change":
		return c.change(ctx, cfg, given)
	case "remove":
		handle, err := given.One("Name the item by its handle, which /vault list shows.")
		if err != nil {
			return "", err
		}
		removed, err := c.verbs.Remove(ctx, cfg, handle)
		if err != nil {
			return "", err
		}
		return removed.GetNote(), nil
	case "managers":
		if len(given.Words) > 0 {
			return "", given.Wrong("/vault managers takes nothing after it.")
		}
		listed, err := c.verbs.List(ctx, cfg, false)
		if err != nil {
			return "", err
		}
		return managers(listed, ""), nil
	case "on", "off":
		name, err := given.One("Name the password manager, such as /vault " + verb + " bitwarden.")
		if err != nil {
			return "", err
		}
		set, err := c.verbs.SetSource(cfg, c.verbs.Named(cfg, name), verb == "on")
		if err != nil {
			return "", err
		}
		return set.GetNote(), nil
	case "lock":
		if len(given.Words) > 1 {
			return "", given.Wrong("Name one password manager, or none to lock every one.")
		}
		name := ""
		if len(given.Words) == 1 {
			name = c.verbs.Named(cfg, given.Words[0])
		}
		locked, err := c.verbs.Lock(cfg, name)
		if err != nil {
			return "", err
		}
		return locked.GetNote(), nil
	case "unlock":
		return "", errors.New(unlocked)
	case "key":
		switch {
		case len(given.Words) == 0:
			return c.verbs.Keyed(cfg)
		case len(given.Words) == 2 && strings.EqualFold(given.Words[0], "move"):
			to := strings.ToLower(given.Words[1])
			if to != "keychain" && to != "file" {
				return "", given.Wrong("The key moves to keychain or file, not " + strs.Typed(given.Words[1]) + ".")
			}
			moved, err := c.verbs.MoveKey(cfg, to)
			if err != nil {
				return "", err
			}
			return moved.GetNote(), nil
		}
		return "", given.Wrong("Send /vault key, /vault key move keychain or /vault key move file.")
	}
	call.Open(slash.OpenView("vault").WithArgument(strings.TrimSpace(call.Argument)))
	if name := c.verbs.Named(cfg, rest); c.manages(ctx, cfg, name) {
		listed, err := c.verbs.List(ctx, cfg, false)
		if err != nil {
			return "", err
		}
		return managers(listed, name), nil
	}
	return views.Told(nothing, c.told)(ctx, cfg, call, rest)
}

// manages reports whether cfg's profile has a password manager named name.
func (c commands) manages(ctx context.Context, cfg *config.Config, name string) bool {
	listed, err := c.verbs.List(ctx, cfg, true)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(listed.GetSources(), func(source *vaultv1.Source) bool { return source.GetName() == name })
}

// add saves an item whose fields hold no secret, given as its kind, its name, its site and field=value words. A kind with a secret field
// is refused, since a secret is never typed in chat.
func (c commands) add(cfg *config.Config, given slash.Given) (string, error) {
	if len(given.Words) == 0 {
		return "", given.Wrong("Give the kind, the name and the site, such as /vault add address Home https://shop.example.com city=Springfield.")
	}
	kind := ""
	typed := strings.ToLower(given.Words[0])
	for _, each := range vault.Kinds {
		if typed == each || typed == strings.ToLower(vault.KindOf(each).Noun) {
			kind = each
		}
	}
	if kind == "" {
		return "", given.Wrong("/vault add takes a kind: " + strs.Or(vault.Kinds) + ".")
	}
	fields := vault.KindFields(kind)
	if slices.ContainsFunc(fields, func(f vault.Field) bool { return f.Secret }) {
		return "", errors.New("An item of kind " + kind + " holds a password or a card number, which is never typed in chat. Add it from " +
			"your icebath client, or let the agent ask you for it on the site.")
	}
	if len(given.Words) < 3 {
		return "", given.Wrong("Give the name and the site of the item, then its fields as field=value.")
	}
	keys := make([]string, len(fields))
	for i, f := range fields {
		keys[i] = f.Key
	}
	values := map[string]string{}
	for _, pair := range given.Words[3:] {
		name, value, ok := strings.Cut(pair, "=")
		name = strings.ToLower(strings.TrimSpace(name))
		switch {
		case !ok || name == "":
			return "", given.Wrong(strs.Typed(pair) + " is not field=value.")
		case !slices.Contains(keys, name):
			return "", given.Wrong(strs.Typed(name) + " is not a field of an item of kind " + kind + ". Its fields: " + strs.And(keys) + ".")
		}
		values[name] = value
	}
	added, err := c.verbs.Add(cfg, kind, given.Words[1], given.Words[2], values)
	if err != nil {
		return "", err
	}
	return added.GetNote(), nil
}

// change changes a field of an item of the profile's own vault that holds no secret. name and site stand for label and origin.
func (c commands) change(ctx context.Context, cfg *config.Config, given slash.Given) (string, error) {
	if len(given.Words) < 2 {
		return "", given.Wrong("Give the handle, the field and the new value, such as /vault change vault_0123456789ab site https://github.com.")
	}
	handle, which := given.Words[0], strings.ToLower(given.Words[1])
	switch which {
	case "name":
		which = "label"
	case "site":
		which = "origin"
	}
	found, err := c.verbs.Item(ctx, cfg, handle)
	if err != nil {
		return "", err
	}
	for _, value := range found.GetValues() {
		if field := value.GetField(); field.GetKey() == which && field.GetSecret() {
			return "", errors.New(field.GetTitle() + " is secret, so it is never typed in chat. Change it from your icebath client.")
		}
	}
	changed, err := c.verbs.Change(ctx, cfg, handle, which, given.Rest(2))
	if err != nil {
		return "", err
	}
	return changed.GetNote(), nil
}

// items says every item of listed with its handle, and the password managers that are locked.
func items(listed *vaultv1.ListResponse) string {
	lines := []string{"The vault holds no item. Add one from your icebath client, or let the agent ask you for it on the site."}
	if n := len(listed.GetItems()); n > 0 {
		lines = []string{strs.Count(n, "item") + " in the vault:"}
		for _, it := range listed.GetItems() {
			parts := []string{vault.KindOf(it.GetKind()).Title}
			for _, part := range []string{it.GetIdentifier(), it.GetOrigin()} {
				if part != "" {
					parts = append(parts, part)
				}
			}
			if !it.GetLocal() {
				parts = append(parts, "from "+it.GetSource())
			}
			lines = append(lines, "- `"+it.GetHandle()+"` "+it.GetLabel()+": "+strings.Join(parts, ", "))
		}
		lines = append(lines, "Passwords are never shown. The agent names an item by its handle, and icebath fills in the password.")
	}
	for _, name := range listed.GetLocked() {
		lines = append(lines, name+" is in use but locked. Unlock it from your icebath client when the agent needs it.")
	}
	return strings.Join(lines, "\n")
}

// described says one item and each of its fields, a secret field only as set or not.
func described(found *vaultv1.ItemResponse) string {
	it := found.GetItem()
	lines := []string{"**" + it.GetLabel() + "** (" + it.GetHandle() + "): " + vault.KindOf(it.GetKind()).Title + " in " + it.GetSource(),
		"- Site: " + it.GetOrigin()}
	if it.GetIdentifier() != "" {
		lines = append(lines, "- Signs in as: "+it.GetIdentifier())
	}
	if it.GetOtp() {
		lines = append(lines, "- Authenticator codes: filled too")
	}
	for _, value := range found.GetValues() {
		field := value.GetField()
		shown := value.GetValue()
		switch {
		case !value.GetSet():
			shown = "not set"
		case field.GetSecret():
			shown = "set"
		}
		for _, choice := range field.GetChoices() {
			if value.GetSet() && choice.GetValue() == value.GetValue() {
				shown = choice.GetTitle()
			}
		}
		lines = append(lines, "- "+field.GetTitle()+" ("+field.GetKey()+"): "+shown)
	}
	if !it.GetLocal() {
		lines = append(lines, "Change it in "+it.GetSource()+".")
	}
	return strings.Join(lines, "\n")
}

// managers says every password manager of listed, or the one named, with its state.
func managers(listed *vaultv1.ListResponse, name string) string {
	var lines []string
	for _, source := range listed.GetSources() {
		if name != "" && source.GetName() != name {
			continue
		}
		var state string
		switch {
		case source.GetState() == "on" && source.GetLocked():
			state = "In use, locked. Unlock it from your icebath client when the agent needs it."
		case source.GetState() == "on" && source.GetReady():
			state = "In use, no unlock needed."
		case source.GetState() == "on":
			state = "In use, unlocked until icebath stops or the unlock times out."
		case source.GetState() == "off":
			state = "Off."
		default:
			state = "Not installed. " + strs.Full(source.GetMissing())
		}
		lines = append(lines, "- "+source.GetDisplayName()+" ("+source.GetName()+"): "+strings.TrimSpace(state))
	}
	if len(lines) == 0 {
		return "No password manager can be read by the vault."
	}
	return strings.Join(append(lines, "Turn one on or off with /vault on <manager> or /vault off <manager>."), "\n")
}

// values offers the items of the profile's own vault for a handle, the password managers for a manager, and the fields of the item named
// before for a field.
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
	var out []slash.Value
	switch ask.Hole {
	case "handle":
		listed, err := c.verbs.List(ctx, cfg, true)
		if err != nil {
			return nil
		}
		for _, it := range listed.GetItems() {
			out = append(out, slash.Value{Text: it.GetHandle(), About: it.GetLabel()})
		}
	case "manager":
		listed, err := c.verbs.List(ctx, cfg, true)
		if err != nil {
			return nil
		}
		for _, source := range listed.GetSources() {
			out = append(out, slash.Value{Text: source.GetName(), About: source.GetDisplayName()})
		}
	case "field":
		if len(words) < 2 {
			return nil
		}
		found, err := c.verbs.Item(ctx, cfg, words[1])
		if err != nil {
			return nil
		}
		out = append(out, slash.Value{Text: "name", About: "Name"}, slash.Value{Text: "site", About: "Site"})
		for _, value := range found.GetValues() {
			if field := value.GetField(); !field.GetSecret() {
				out = append(out, slash.Value{Text: field.GetKey(), About: field.GetTitle()})
			}
		}
	case "kind":
		for _, kind := range vault.Kinds {
			out = append(out, slash.Value{Text: kind, About: vault.KindOf(kind).About})
		}
	}
	return out
}
