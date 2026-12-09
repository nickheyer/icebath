package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Provider a profile has, kept under providers and its name there: a kind of provider with a title, base URL, default model, models and
// accounts of its own. A profile can have any number of the same kind
type Instance struct {
	// Name in the profile
	ID string
	// Kind of the provider, with the title and base URL the provider sets
	Spec Spec
	// Whether a plugin registers its kind
	Known bool
	// Models picked for it, every one it lists when empty
	Models []string
	// The model list offers none of its models, as its Models setting says with NoModels
	Hidden bool
	// Turned off by its Enabled setting: Instances leaves it out, so nothing sends it a request or lists its models, and Every keeps it for
	// the pages that manage providers
	Disabled bool
	// Its address and default model as the user wrote them, every ${NAME} kept, each beside what it reads as for use: the address Spec
	// holds, and in Model.Read the default_model setting, empty when it names none. And the models picked for it as written, item by item
	// with Models, or for a hidden provider NoModels and the models kept for when it is listed again: what is shown of it and what a change
	// of them starts from. Its title is only ever shown, so Spec holds it as written
	Address, Model Written
	Listed         []string
	// Account in use, empty while it has none: the one the profile holds it to, otherwise the first the way it chooses would take. The name
	// of one of its accounts, which what acts on it names it by
	Account string
	// Its accounts in the order they are tried
	Accounts []string
	// Held to the one account named in Account
	Pinned bool
	// Takes turns between its accounts marked for rotation. Neither this nor Pinned takes every account in order
	Rotate bool
	// The address of its server is the user's to give, as its kind says before any address is given: Spec holds the address given, so
	// it no longer tells
	Own bool
	// Settings of the provider, whose writes never make it again once it is removed
	Settings config.View
}

// The program a provider of a kind that runs one starts, and the arguments it starts it with. A variable of the kind counts first, as
// the lookup has it, the arguments one split the way a shell splits words. Then what the provider's own settings say, then the kind
// itself. A program named by a path that starts at the home folder is taken from there
func (i Instance) Launch(lookup func(name string) (string, bool)) (string, []string, error) {
	spec := i.Spec
	command := ""
	for _, name := range spec.ProcessCommandEnvVars {
		if value, ok := lookup(name); ok && strings.TrimSpace(value) != "" {
			command = strings.TrimSpace(value)
			break
		}
	}
	command = fsx.ExpandHome(cmp.Or(command, strings.TrimSpace(i.Settings.GetString(providerconfig.Command)), spec.ProcessCommand))
	if spec.ProcessArgsEnvVar != "" {
		if value, ok := lookup(spec.ProcessArgsEnvVar); ok && strings.TrimSpace(value) != "" {
			words, err := strs.Shell(value)
			if err != nil {
				return command, nil, errors.New("The arguments in " + spec.ProcessArgsEnvVar + " can't be read. " + err.Error() + " Write them in " +
					spec.ProcessArgsEnvVar + " with shell quoting.")
			}
			return command, words, nil
		}
	}
	// The arguments a user lists are handed over as they wrote them, each one whole
	if words := i.Settings.GetStringSlice(providerconfig.Args); len(words) > 0 {
		return command, words, nil
	}
	return command, slices.Clone(spec.ProcessArgs), nil
}

func (i Instance) Label() string {
	return cmp.Or(i.Spec.DisplayName, i.ID)
}

// Fields of one account of the provider, whose writes never make the account again once it is removed
func (i Instance) AccountFields(name string) config.View {
	return i.Settings.View(providerconfig.Accounts).View(name).Within()
}

// Name an account of the provider is shown by: its title as written, otherwise its name
func (i Instance) AccountTitle(name string) string {
	return cmp.Or(strings.TrimSpace(i.AccountFields(name).WrittenString(providerconfig.Title)), name)
}

// Settings of every provider of the profile
func providers(cfg *config.Config) config.View {
	return cfg.View(providerconfig.Key)
}

// Every provider of the profile in use, by title, those turned off left out. Their settings are read in one reading of the profile, the
// sections of its settings made once for all of them, and each keeps the settings it was given to read and write through afterwards
func (r *Registry) Instances(cfg *config.Config) []Instance {
	return slices.DeleteFunc(r.Every(cfg), func(instance Instance) bool { return instance.Disabled })
}

// Every provider of the profile, by title, those turned off among them: what the pages that manage providers list, read as Instances reads
// them
func (r *Registry) Every(cfg *config.Config) []Instance {
	reading := cfg.Reading()
	var instances []Instance
	for _, id := range providers(reading).Names() {
		instances = append(instances, r.instance(cfg, reading, id))
	}
	sortInstances(instances)
	return instances
}

// Providers in the order every list of them takes: by title, then by name
func sortInstances(instances []Instance) {
	slices.SortStableFunc(instances, func(a, b Instance) int {
		return cmp.Or(strings.Compare(strings.ToLower(a.Label()), strings.ToLower(b.Label())), strings.Compare(a.ID, b.ID))
	})
}

// First provider of the profile whose kind is the one a plugin gives by the name, in the order Instances gives them, the providers of other
// kinds left unread and those turned off left out. false when the profile has none
func (r *Registry) First(cfg *config.Config, kind string) (Instance, bool) {
	reading := cfg.Reading()
	var found []Instance
	for _, id := range providers(reading).Names() {
		// A provider is of the kind its plugin gives by the name it keeps, which resolving its settings leaves as it is
		if stored, _ := providers(reading).View(id).Stored(providerconfig.Type).(string); stored != kind {
			if resolved, ok := r.Spec(stored); !ok || resolved.Name != kind {
				continue
			}
		}
		if instance := r.instance(cfg, reading, id); instance.Known && instance.Spec.Name == kind && !instance.Disabled {
			found = append(found, instance)
		}
	}
	if len(found) == 0 {
		return Instance{}, false
	}
	sortInstances(found)
	return found[0], true
}

// Provider of the profile with the id. Settings and sessions name a provider by its id alone
func (r *Registry) Instance(cfg *config.Config, id string) (Instance, bool) {
	id = strings.ToLower(strings.TrimSpace(id))
	if !config.Named(id) || !providers(cfg).View(id).Exists() {
		return Instance{}, false
	}
	return r.instance(cfg, cfg.Reading(), id), true
}

// Provider of the profile a user's typed text names: its id, otherwise the first provider of the kind the text names or is an alias of.
// What takes typed text keeps the id this gives, never the text
func (r *Registry) Named(cfg *config.Config, text string) (Instance, bool) {
	if instance, ok := r.Instance(cfg, text); ok {
		return instance, true
	}
	spec, ok := r.Spec(text)
	if !ok {
		return Instance{}, false
	}
	return r.First(cfg, spec.Name)
}

// Provider of the profile with the key, its settings read through the reading of the profile and kept as the settings given
func (r *Registry) instance(cfg, reading *config.Config, id string) Instance {
	settings := providers(cfg).View(id).Within()
	read := providers(reading).View(id).Within()
	kind, _ := read.Stored(providerconfig.Type).(string)
	spec, known := r.named(kind)
	if !known {
		if resolved, ok := r.Spec(kind); ok {
			spec, known, kind = resolved, true, resolved.Name
		} else {
			spec = Spec{Name: kind}
		}
	}
	own := spec.Own()
	spec.DisplayName = read.WrittenString(providerconfig.Title)
	spec.BaseURL = read.GetString(providerconfig.BaseURL)
	address := Written{As: read.WrittenString(providerconfig.BaseURL), Read: spec.BaseURL, Set: read.Configured(providerconfig.BaseURL)}
	model := Written{As: read.WrittenString(providerconfig.DefaultModel), Read: read.GetString(providerconfig.DefaultModel), Set: read.Configured(providerconfig.DefaultModel)}
	if mode := read.GetString(providerconfig.APIMode); KnownMode(mode) {
		spec.Mode = APIMode(mode)
	}
	if spec.Resolve != nil {
		spec = spec.Resolve(spec, read)
	}
	if header := KeyHeader(read.GetString(providerconfig.KeyHeader)); header.Known() {
		spec.KeyHeader = header
		if read.Configured(providerconfig.KeyHeader) {
			// The user's header goes over every API the provider speaks
			spec.KeyHeaders = nil
		}
	}
	spec.Owned = own
	instance := Instance{ID: id, Spec: spec, Known: known, Models: read.GetStringSlice(providerconfig.Models), Address: address, Model: model,
		Listed: cast.ToStringSlice(read.Written(providerconfig.Models)), Own: own, Settings: settings}
	if slices.Contains(instance.Models, providerconfig.NoModels) {
		instance.Models, instance.Hidden = nil, true
	}
	if enabled := read.Get(providerconfig.Enabled); enabled != nil {
		instance.Disabled = !cast.ToBool(enabled)
	}
	accounts := read.View(providerconfig.Accounts)
	instance.Accounts = ordered(accounts)
	instance.Account = read.GetString(providerconfig.Account)
	instance.Rotate = instance.Account == providerconfig.Rotation
	instance.Pinned = slices.Contains(instance.Accounts, instance.Account)
	if !instance.Pinned {
		instance.Account = ""
		for _, name := range instance.Accounts {
			if !instance.Rotate || accounts.View(name).Within().GetBool(providerconfig.InRotation) {
				instance.Account = name
				break
			}
		}
	}
	return instance
}

// Names of the accounts in the order they are tried: by their place, then by name
func ordered(accounts config.View) []string {
	names := accounts.Names()
	slices.SortStableFunc(names, func(a, b string) int {
		return cmp.Compare(accounts.View(a).GetInt(providerconfig.Priority), accounts.View(b).GetInt(providerconfig.Priority))
	})
	return names
}

// Values a setting naming a provider of the profile of cfg may take, read each time they are shown: every provider, one turned off said to
// be off, so a setting that names it stays valid while nothing uses it
func (r *Registry) Options(cfg *config.Config) func() []config.Option {
	return func() []config.Option {
		var options []config.Option
		for _, instance := range r.Every(cfg) {
			about := instance.Spec.Description
			if instance.Disabled {
				about = "Off"
			}
			options = append(options, config.Option{Value: instance.ID, Title: instance.Label(), About: about})
		}
		return options
	}
}

// Adds a provider of the kind to the profile with the address of its server when one is given, written whole in one write: under the name
// given, otherwise under the key its title makes, otherwise under the kind's name, numbered when one has it already
func (r *Registry) Add(cfg *config.Config, kind, id, title, address string) (Instance, error) {
	spec, ok := r.Spec(kind)
	if !ok || spec.Hidden {
		return Instance{}, fmt.Errorf("There is no kind of provider named %s.", kind)
	}
	id, title = strings.ToLower(strings.TrimSpace(id)), strings.TrimSpace(title)
	taken := func(name string) bool { return providers(cfg).View(name).Exists() }
	switch {
	case id != "" && !config.Named(id):
		return Instance{}, fmt.Errorf("%q is not a valid provider name. Use lower case letters, digits, dashes or underscores.", id)
	case id != "" && taken(id):
		return Instance{}, fmt.Errorf("The profile already has a provider named %s.", id)
	case id == "" && title != "":
		id = providerconfig.KeyOf(title, spec.Name, taken)
	case id == "":
		id = providerconfig.KeyOf(spec.Name, spec.Name, taken)
	}
	entry := map[string]any{providerconfig.Type: spec.Name}
	if title != "" {
		entry[providerconfig.Title] = title
	}
	if address = strings.TrimRight(strings.TrimSpace(address), "/"); address != "" {
		if err := WrittenAddress(cfg, address); err != nil {
			return Instance{}, err
		}
		entry[providerconfig.BaseURL] = address
	}
	if err := providers(cfg).Set(id, entry); err != nil {
		return Instance{}, err
	}
	return r.instance(cfg, cfg.Reading(), id), nil
}

// Fields an account keeps beside its credential, which connecting it again leaves as they are
var standing = []string{providerconfig.Title, providerconfig.Priority, providerconfig.InRotation}

// Keeps a credential in an account of the provider, written whole with the provider in one write so that no account stands without the
// credential that makes it one. The account named takes it in place of the credential it kept and of the limits it ran into, its title,
// place and rotation kept, and the title given when one is. With no account named, an account is made with it after the others, named as
// the user named it, otherwise after who signed in, otherwise for the way it signs in: API key for a key, the program whose sign-in it
// uses; its key made from that name by the one rule. It is the one in use when the provider had none. A variable or program the credential
// comes from is one the provider takes from again. Each secret field's text goes to the profile's keys file with Hold, the account keeping
// a reference to it, so no key is written into the settings file. The identity a sign-in hands over, who it signed in as, is kept in the
// account and never cleared by a connection that hands none, so the principal of a sign-in stays with its account through every renewal.
// The account's name
func (r *Registry) Connect(cfg *config.Config, id, name, title, identity string, fields map[string]any) (string, error) {
	instance, ok := r.Instance(cfg, id)
	if !ok {
		return "", noProvider(id)
	}
	name = strings.ToLower(strings.TrimSpace(name))
	exists := slices.Contains(instance.Accounts, name)
	if name != "" && !exists {
		return "", noAccount(instance, id, name)
	}
	given, err := credentialFields(instance, fields, exists)
	if err != nil {
		return "", err
	}
	title, identity = strings.TrimSpace(title), strings.TrimSpace(identity)
	if !exists {
		title = cmp.Or(title, identity, wayTitle(instance, given))
		title = freeTitle(instance, title)
		name = providerconfig.KeyOf(title, "account", func(key string) bool { return slices.Contains(instance.Accounts, key) })
	}
	// The variables the credential it replaces kept its keys in, cleared once nothing reads them
	var replaced []string
	if exists {
		old, _ := instance.AccountFields(name).Stored("").(map[string]any)
		replaced = instance.keyVariables(old)
	}
	before := maps.Clone(cfg.Dotenv())
	holds, err := holdKeys(cfg, instance.Settings.View(providerconfig.Accounts).View(name), declaredFields(instance), given)
	if err != nil {
		return "", err
	}
	err = r.rewrite(instance, func(kept map[string]any) error {
		accounts := table(kept, providerconfig.Accounts)
		entry := map[string]any{providerconfig.Title: cmp.Or(title, name)}
		if old, _ := accounts[name].(map[string]any); exists {
			for _, field := range standing {
				if value, ok := old[field]; ok && value != nil {
					entry[field] = value
				}
			}
			if principal, ok := old[providerconfig.Identity]; ok && principal != nil {
				entry[providerconfig.Identity] = principal
			}
			if title != "" {
				entry[providerconfig.Title] = title
			}
		} else if n := len(instance.Accounts); n > 0 {
			last := instance.AccountFields(instance.Accounts[n-1]).GetInt(providerconfig.Priority)
			entry[providerconfig.Priority] = max(last+1, n)
		}
		if identity != "" {
			entry[providerconfig.Identity] = identity
		}
		maps.Copy(entry, given)
		accounts[name] = entry
		if len(instance.Accounts) == 0 {
			kept[providerconfig.Account] = name
		}
		for _, field := range []string{providerconfig.KeyEnv, providerconfig.Program} {
			if source, _ := given[field].(string); source != "" {
				unignore(kept, source)
			}
		}
		return nil
	})
	if err != nil {
		return name, errors.Join(err, restoreHeld(cfg, before, holds))
	}
	var cleared Removed
	return name, r.unlink(cfg, &cleared, replaced...)
}

// Name a new account takes for the way its credential signs in, when the user gave none and nobody signed in: API key for a key, Key
// command for a key a command prints, the program whose sign-in it uses, otherwise the provider's name
func wayTitle(instance Instance, fields map[string]any) string {
	if program, _ := fields[providerconfig.Program].(string); program != "" {
		return program
	}
	switch {
	case fields[providerconfig.APIKeyField] != nil || fields[providerconfig.KeyEnv] != nil:
		return "API key"
	case fields[providerconfig.KeyCmd] != nil:
		return "Key command"
	}
	return instance.Label()
}

// The title, numbered from 2 when another account of the provider has it
func freeTitle(instance Instance, title string) string {
	taken := func(candidate string) bool {
		return slices.ContainsFunc(instance.Accounts, func(name string) bool { return strings.EqualFold(instance.AccountTitle(name), candidate) })
	}
	for n, candidate := 2, title; ; n, candidate = n+1, title+" "+strconv.Itoa(n) {
		if !taken(candidate) {
			return candidate
		}
	}
}

// Fields of the credential an account of the provider keeps, each checked against the field it fills, empty ones left out: those its kind
// declares, the variable a key is read from, the command that prints it, the program whose sign-in it uses and what a sign-in of an
// extension keeps. An error when one is none of those or none is left
func credentialFields(instance Instance, fields map[string]any, exists bool) (map[string]any, error) {
	declared := declaredFields(instance)
	out := map[string]any{}
	for name, value := range fields {
		field, ok := declared[name]
		if !ok {
			return nil, fmt.Errorf("Nothing was saved because a %s account can't store a field from this sign-in.", instance.Label())
		}
		checked, err := field.Check(value)
		if err != nil {
			return nil, err
		}
		if checked, err = field.Located(checked); err != nil {
			return nil, err
		}
		if text, ok := checked.(string); ok {
			checked = strings.TrimSpace(text)
		}
		if name == providerconfig.KeyEnv && checked != "" && !config.EnvName(checked.(string)) {
			return nil, fmt.Errorf("%s is not a valid variable name. A variable name has only letters, digits and underscores, and starts with a letter.",
				checked)
		}
		if config.Truthy(checked) {
			out[name] = checked
		}
	}
	switch {
	case len(out) > 0:
		return out, nil
	case exists:
		return nil, fmt.Errorf("There is no API key or sign-in to save, so the %s account was not changed.", instance.Label())
	}
	return nil, fmt.Errorf("There is no API key or sign-in to save, so no %s account was created.", instance.Label())
}

// Fields a credential of an account of the provider may fill, by name: those its kind declares, the variable a key is read from, the
// command that prints it, the program whose sign-in it uses and what a sign-in of an extension keeps
func declaredFields(instance Instance) map[string]config.Setting {
	declared := map[string]config.Setting{}
	for _, field := range instance.Spec.AccountFields() {
		declared[field.Key] = field
	}
	for _, field := range providerconfig.Kept(instance.Spec.Keyed()) {
		switch field.Key {
		case providerconfig.KeyEnv, providerconfig.KeyCmd, providerconfig.Program, providerconfig.SignIn, providerconfig.SignInKept,
			providerconfig.SignInExpires:
			declared[field.Key] = field
		}
	}
	return declared
}

// What a removal did besides removing the thing: the variables it cleared from the profile's .env, and what named the thing, a phrase each
type Removed struct {
	Variables []string
	Named     []string
}

// Removes a provider from the profile with its accounts, then clears every setting and everything else that named it. The variables of the
// profile's .env its accounts and the settings its kind binds to its address kept keys in are cleared too, unless something else reads them
func (r *Registry) Remove(ctx context.Context, cfg *config.Config, id string) (Removed, error) {
	instance, ok := r.Instance(cfg, id)
	if !ok || instance.ID != strings.ToLower(strings.TrimSpace(id)) {
		return Removed{}, noProvider(id)
	}
	var linked []string
	for _, account := range instance.Accounts {
		entry, _ := instance.AccountFields(account).Stored("").(map[string]any)
		linked = append(linked, instance.keyVariables(entry)...)
	}
	own, _ := instance.Settings.Stored("").(map[string]any)
	linked = append(linked, instance.boundVariables(own)...)
	if err := providers(cfg).View(instance.ID).Remove(); err != nil {
		return Removed{}, err
	}
	if err := inherited(cfg, providers(cfg).Key(instance.ID)); err != nil {
		return Removed{}, err
	}
	var removed Removed
	if err := r.unlink(cfg, &removed, linked...); err != nil {
		return removed, err
	}
	named, err := r.follow(ctx, cfg, Change{Provider: instance.ID})
	removed.Named = named
	return removed, err
}

// Removes an account of the provider, with everything it keeps, in one write with the provider's choice of account: a provider that always
// used it tries every account in order again, or takes turns when some of the accounts left take turns. The variables it kept its keys in,
// the one it read its key from and those its secret fields refer to, are cleared from the profile's .env too, unless something else reads
// them. Then every setting and everything else that named the account is cleared
func (r *Registry) RemoveAccount(ctx context.Context, cfg *config.Config, id, name string) (Removed, error) {
	instance, ok := r.Instance(cfg, id)
	if !ok || !slices.Contains(instance.Accounts, name) {
		return Removed{}, noAccount(instance, id, name)
	}
	entry, _ := instance.AccountFields(name).Stored("").(map[string]any)
	linked := instance.keyVariables(entry)
	err := r.rewrite(instance, func(kept map[string]any) error {
		accounts := table(kept, providerconfig.Accounts)
		delete(accounts, name)
		if kept[providerconfig.Account] != name {
			return nil
		}
		delete(kept, providerconfig.Account)
		for other := range accounts {
			if marked, _ := table(accounts, other)[providerconfig.InRotation].(bool); marked {
				kept[providerconfig.Account] = providerconfig.Rotation
				break
			}
		}
		return nil
	})
	if err != nil {
		return Removed{}, err
	}
	var removed Removed
	if err := r.unlink(cfg, &removed, linked...); err != nil {
		return removed, err
	}
	named, err := r.follow(ctx, cfg, Change{Provider: instance.ID, Account: name})
	removed.Named = named
	return removed, err
}

// Clears the variables from the profile's .env that nothing of the profile reads any more, noting each one cleared
func (r *Registry) unlink(cfg *config.Config, removed *Removed, variables ...string) error {
	for _, variable := range variables {
		if variable == "" || slices.Contains(removed.Variables, variable) || r.linked(cfg, variable) {
			continue
		}
		cleared, err := cfg.RemoveEnv(variable)
		if err != nil {
			return err
		}
		if cleared {
			removed.Variables = append(removed.Variables, variable)
		}
	}
	return nil
}

// Whether anything of the profile reads the variable: an account of any provider, turned off or not, that reads its key from it, a
// provider whose kind takes its key from the variable outside its accounts and that has not left the variable out, or any setting that
// refers to it as ${NAME}
func (r *Registry) linked(cfg *config.Config, variable string) bool {
	for _, instance := range r.Every(cfg) {
		if slices.Contains(instance.Spec.KeyEnvNames(), variable) && instance.Takes(variable) {
			return true
		}
		for _, account := range instance.Accounts {
			if strings.TrimSpace(instance.AccountFields(account).GetString(providerconfig.KeyEnv)) == variable {
				return true
			}
		}
	}
	return len(cfg.Readers(variable)) > 0
}

// Uses the account for the provider from now on: one by name, Rotation for the accounts that take turns, RoundRobin or Random for every
// account in turn or at random, or Sequential or none for every account in order, which is the default and so is written as no value.
// Taking turns is refused while no account takes turns
func (r *Registry) UseAccount(cfg *config.Config, id, name string) error {
	instance, ok := r.Instance(cfg, id)
	switch {
	case !ok:
		return noProvider(id)
	case name == "" || name == providerconfig.Sequential:
		return takeOut(instance.Settings, providerconfig.Account)
	case name == providerconfig.RoundRobin || name == providerconfig.Random:
	case name == providerconfig.Rotation:
		if !slices.ContainsFunc(instance.Accounts, func(account string) bool { return instance.AccountFields(account).GetBool(providerconfig.InRotation) }) {
			return fmt.Errorf("No %s account is in rotation yet. Turn on Takes turns for the accounts to rotate.", instance.Label())
		}
	case !slices.Contains(instance.Accounts, name):
		return noAccount(instance, id, name)
	}
	return instance.Settings.Set(providerconfig.Account, name)
}

// Gives an account the name a user typed, the one rule of every rename: the name shown changes, and the key the account is kept under
// follows it to a free key made from the name. The account is renamed in place, keeping its place, its comments and every reference in the
// settings file. The provider's choice of account follows it when it named it, and its title is written alone. Every setting and everything
// otherwise that named the account by its key carries over to the new one. The key it is kept under
func (r *Registry) RenameAccount(ctx context.Context, cfg *config.Config, id, name, title string) (string, error) {
	instance, ok := r.Instance(cfg, id)
	title = strings.TrimSpace(title)
	switch {
	case !ok || !slices.Contains(instance.Accounts, name):
		return "", noAccount(instance, id, name)
	case title == "":
		return "", errors.New("Give the account a name with at least one letter or digit.")
	}
	to := providerconfig.KeyOf(title, "account", func(key string) bool { return key != name && slices.Contains(instance.Accounts, key) })
	return to, r.rekeyAccount(ctx, cfg, instance, name, to, &title)
}

// Keeps an account of the provider under the key a user gave in place of its own, its title as it is, in place as RenameAccount keeps it.
// Every setting and everything else that named the account carries over
func (r *Registry) RekeyAccount(ctx context.Context, cfg *config.Config, id, name, to string) error {
	instance, ok := r.Instance(cfg, id)
	switch {
	case !ok || !slices.Contains(instance.Accounts, name):
		return noAccount(instance, id, name)
	case !config.Named(to):
		return fmt.Errorf("%q is not a valid account name. Use lower case letters, digits, dashes or underscores.", to)
	case to != name && slices.Contains(instance.Accounts, to):
		return fmt.Errorf("%s has an account named %s already.", instance.Label(), to)
	}
	return r.rekeyAccount(ctx, cfg, instance, name, to, nil)
}

// Keeps the account under the key to, in place: its place among the accounts, its comments and every reference in it stay as the user
// wrote them. The provider's choice of account is written alone after it when it named the account, then the title when one is given.
// Whatever can't be written puts the account back under its key. Every setting and everything else that named the account carries over
func (r *Registry) rekeyAccount(ctx context.Context, cfg *config.Config, instance Instance, name, to string, title *string) error {
	accounts := instance.Settings.View(providerconfig.Accounts)
	chosen, _ := instance.Settings.Stored(providerconfig.Account).(string)
	follows := to != name && chosen == name
	// What is written after the move is checked before it, so that no refusal leaves the account moved without it
	var after []string
	if follows {
		after = append(after, instance.Settings.Key(providerconfig.Account))
	}
	if title != nil {
		after = append(after, accounts.View(to).Key(providerconfig.Title))
	}
	if err := writable(cfg, after...); err != nil {
		return err
	}
	if to != name {
		if err := accounts.Move(name, to); err != nil {
			return err
		}
	}
	back := func(err error) error {
		if to == name {
			return err
		}
		if follows {
			if undone := instance.Settings.Set(providerconfig.Account, name); undone != nil {
				return errors.Join(err, undone)
			}
		}
		if undone := accounts.Move(to, name); undone != nil {
			return errors.Join(err, undone)
		}
		return err
	}
	if follows {
		if err := instance.Settings.Set(providerconfig.Account, to); err != nil {
			return back(err)
		}
	}
	if title != nil {
		if err := retitle(instance.AccountFields(to), *title); err != nil {
			return back(err)
		}
	}
	if to == name {
		return nil
	}
	if err := inherited(cfg, accounts.Key(name)); err != nil {
		return err
	}
	_, err := r.follow(ctx, cfg, Change{Provider: instance.ID, Account: name, To: to})
	return err
}

// Gives a provider the name a user typed, by the same rule: the name shown changes and the key the provider is kept under follows it,
// the kind's name for no name. The provider is renamed in place, keeping its place, its comments and every reference in the settings file,
// and its title is written alone. Every setting and everything else that named the provider carries over. Its key
func (r *Registry) Rename(ctx context.Context, cfg *config.Config, id, title string) (string, error) {
	instance, ok := r.Instance(cfg, id)
	if !ok || instance.ID != strings.ToLower(strings.TrimSpace(id)) {
		return "", noProvider(id)
	}
	title = strings.TrimSpace(title)
	taken := func(key string) bool { return key != instance.ID && providers(cfg).View(key).Exists() }
	to := providerconfig.KeyOf(cmp.Or(title, instance.Spec.Name), instance.Spec.Name, taken)
	return to, r.rekey(ctx, cfg, instance, to, &title)
}

// Keeps a provider under the key a user gave in place of its own, its title as it is, in place as Rename keeps it. Every setting and
// everything else that named the provider carries over
func (r *Registry) Rekey(ctx context.Context, cfg *config.Config, id, to string) error {
	instance, ok := r.Instance(cfg, id)
	switch {
	case !ok || instance.ID != strings.ToLower(strings.TrimSpace(id)):
		return noProvider(id)
	case !config.Named(to):
		return fmt.Errorf("%q is not a valid provider name. Use lower case letters, digits, dashes or underscores.", to)
	case to != instance.ID && providers(cfg).View(to).Exists():
		return fmt.Errorf("The profile already has a provider named %s.", to)
	}
	return r.rekey(ctx, cfg, instance, to, nil)
}

// Keeps the provider under the key to, in place: its place among the providers, its comments, its anchor and every reference in it stay as
// the user wrote them. The title given is written alone after it, empty taking it away. One that can't be written puts the provider back
// under its key. Every setting and everything else that named the provider carries over
func (r *Registry) rekey(ctx context.Context, cfg *config.Config, instance Instance, to string, title *string) error {
	all := providers(cfg)
	if title != nil {
		// The title is checked before the move, so that no refusal leaves the provider moved without it
		if err := writable(cfg, all.View(to).Key(providerconfig.Title)); err != nil {
			return err
		}
	}
	if to != instance.ID {
		if err := all.Move(instance.ID, to); err != nil {
			return err
		}
	}
	if title != nil {
		if err := retitle(all.View(to).Within(), *title); err != nil {
			if to == instance.ID {
				return err
			}
			if undone := all.Move(to, instance.ID); undone != nil {
				return errors.Join(err, undone)
			}
			return err
		}
	}
	if to == instance.ID {
		return nil
	}
	if err := inherited(cfg, all.Key(instance.ID)); err != nil {
		return err
	}
	_, err := r.follow(ctx, cfg, Change{Provider: instance.ID, To: to})
	return err
}

// Writes the title of a provider or an account alone, empty text taking it away. Nothing when it is written so already
func retitle(fields config.View, title string) error {
	if held, _ := fields.Stored(providerconfig.Title).(string); held == title {
		return nil
	}
	if title == "" {
		return takeOut(fields, providerconfig.Title)
	}
	return fields.Set(providerconfig.Title, title)
}

// Refusal of the first of the keys that can't be changed here, nil when every one can
func writable(cfg *config.Config, keys ...string) error {
	for _, key := range keys {
		if locked := cfg.Lock(key); locked != nil {
			return locked
		}
	}
	return nil
}

// Moves an account of the provider to the place given from 0, the first tried, clamped to the places there are, every account's place
// written in one write. The place it took
func (r *Registry) MoveAccount(cfg *config.Config, id, name string, place int) (int, error) {
	instance, ok := r.Instance(cfg, id)
	if !ok || !slices.Contains(instance.Accounts, name) {
		return 0, noAccount(instance, id, name)
	}
	others := slices.DeleteFunc(slices.Clone(instance.Accounts), func(other string) bool { return other == name })
	place = min(max(place, 0), len(others))
	return place, r.rewrite(instance, func(kept map[string]any) error {
		accounts := table(kept, providerconfig.Accounts)
		for i, account := range slices.Insert(others, place, name) {
			if entry, ok := accounts[account].(map[string]any); ok {
				entry[providerconfig.Priority] = i
			}
		}
		return nil
	})
}

// Writes the provider's settings in one write, as the edit leaves a copy of what is kept, so that no reader sees half of a change; nothing
// once the provider is gone. What the edit took out is kept with no value where Remote Config would still give it from above
func (r *Registry) rewrite(instance Instance, edit func(kept map[string]any) error) error {
	stored := instance.Settings.Stored("")
	kept, _ := clone(stored).(map[string]any)
	if kept == nil {
		return noProvider(instance.ID)
	}
	if err := edit(kept); err != nil {
		return err
	}
	if err := instance.Settings.Replace(kept); err != nil {
		return err
	}
	return inherited(instance.Settings.Config(), takenOut(instance.Settings.Prefix(), stored, kept)...)
}

// Keys under the prefix of the parts the table held before and holds no more, the outermost of each part taken out
func takenOut(prefix string, before, after any) []string {
	was, _ := before.(map[string]any)
	now, _ := after.(map[string]any)
	var keys []string
	for _, name := range slices.Sorted(maps.Keys(was)) {
		if was[name] == nil {
			continue
		}
		key := prefix + "." + config.Escape(name)
		switch inner, kept := now[name]; {
		case !kept || inner == nil:
			keys = append(keys, key)
		default:
			keys = append(keys, takenOut(key, was[name], inner)...)
		}
	}
	return keys
}

// Table under the name in a copy of what is kept, made when there is none
func table(kept map[string]any, name string) map[string]any {
	inner, ok := kept[name].(map[string]any)
	if !ok {
		inner = map[string]any{}
		kept[name] = inner
	}
	return inner
}

// Copy of a value decoded from the settings, its tables and lists copied all the way down
func clone(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, inner := range typed {
			out[key] = clone(inner)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, inner := range typed {
			out[i] = clone(inner)
		}
		return out
	case []string:
		return slices.Clone(typed)
	}
	return value
}

// Takes the source out of the places a copy of a provider's settings leaves out
func unignore(kept map[string]any, source string) {
	var left []any
	for _, have := range texts(kept[providerconfig.Ignored]) {
		if have != source {
			left = append(left, have)
		}
	}
	if left == nil {
		delete(kept, providerconfig.Ignored)
		return
	}
	kept[providerconfig.Ignored] = left
}

// Texts of a list decoded from the settings
func texts(value any) []string {
	switch typed := value.(type) {
	case []string:
		return slices.Clone(typed)
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if text, ok := item.(string); ok {
				out = append(out, text)
			}
		}
		return out
	}
	return nil
}

// Refusal of a provider the profile does not have
func noProvider(id string) error {
	return fmt.Errorf("The profile has no provider named %s.", id)
}

// Fields an account of the kind keeps
func (s Spec) AccountFields() []config.Setting {
	if s.Account != nil {
		return s.Account
	}
	return []config.Setting{providerconfig.APIKey()}
}

// Whether accounts of the kind keep an API key
func (s Spec) Keyed() bool {
	return slices.ContainsFunc(s.AccountFields(), func(field config.Setting) bool { return field.Key == providerconfig.APIKeyField })
}

// A provider of the profile as the settings file keeps it, read without looking through any section, as sections made of the profile's
// providers are: its key, the kind it is of with that kind's spec, the name it is shown by, and the model its default_model setting names,
// empty when it names none
type Kept struct {
	ID, Kind, Label, Model string
	Spec                   Spec
}

// Every provider of the profile as the settings file keeps it, by the name it is shown by
func (r *Registry) Kept(values *config.Config) []Kept {
	all := providers(values)
	var kept []Kept
	for _, id := range all.Names() {
		settings := all.View(id)
		kind, _ := settings.Stored(providerconfig.Type).(string)
		spec, known := r.named(kind)
		if !known {
			if resolved, ok := r.Spec(kind); ok {
				spec, kind = resolved, resolved.Name
			}
		}
		title, _ := settings.Stored(providerconfig.Title).(string)
		model, _ := settings.Stored(providerconfig.DefaultModel).(string)
		kept = append(kept, Kept{ID: id, Kind: kind, Label: shown(spec, id, title), Model: strings.TrimSpace(model), Spec: spec})
	}
	slices.SortStableFunc(kept, func(a, b Kept) int {
		return cmp.Or(strings.Compare(strings.ToLower(a.Label), strings.ToLower(b.Label)), strings.Compare(a.ID, b.ID))
	})
	return kept
}

// One settings section for each provider of the profile, with a section of its accounts holding one for each of them. Made only from what
// is kept in the file, since reading any setting looks through these sections
type sections struct {
	registry *Registry
}

func (sections) Prefixes() []string {
	return []string{providerconfig.Key}
}

func (s sections) Sections(values *config.Config) []config.Section {
	all := providers(values)
	var out []config.Section
	for place, p := range s.registry.Kept(values) {
		settings := all.View(p.ID)
		accounts := settings.View(providerconfig.Accounts)
		names := accounts.Names()
		instance := providerconfig.Instance(p.Kind, shown(p.Spec, p.ID, ""), p.Spec.BaseURL, p.Spec.BaseURLEnv, string(p.Spec.KeyHeader), p.Spec.Own(),
			titled(accounts, names))
		out = append(out,
			config.Section{Key: settings.Prefix(), Parent: providerconfig.Key, Title: p.Label, About: "This provider's models, accounts and limits",
				Order:    (place + 1) * 10,
				Settings: providerconfig.Under(settings.Prefix(), providerconfig.Arranged(slices.Concat(instance, providerconfig.Rotations(), p.Spec.Settings)))},
			config.Section{Key: accounts.Prefix(), Parent: settings.Prefix(), Title: "Accounts", About: "This provider's accounts", Order: 10},
		)
		for place, name := range tried(accounts, names) {
			fields := accounts.View(name)
			title, _ := fields.Stored(providerconfig.Title).(string)
			out = append(out, config.Section{Key: fields.Prefix(), Parent: accounts.Prefix(), Title: cmp.Or(title, name), About: "Credentials for this account.",
				Order: (place + 1) * 10,
				Settings: providerconfig.Under(fields.Prefix(), providerconfig.Arranged(slices.Concat([]config.Setting{providerconfig.AccountTitle(name)},
					p.Spec.AccountFields(), providerconfig.Kept(p.Spec.Keyed()))))})
		}
	}
	return out
}

// Name a provider is shown by: the one the user gave it, otherwise the name of its kind, numbered as its key is when another of the kind
// came first, so two of one kind tell apart
func shown(kind Spec, id, own string) string {
	if own = strings.TrimSpace(own); own != "" {
		return own
	}
	label := kind.Label()
	if label == "" || id == kind.Name {
		return cmp.Or(label, id)
	}
	if n, ok := strings.CutPrefix(id, kind.Name+"-"); ok {
		if _, err := strconv.Atoi(n); err == nil {
			return label + " " + n
		}
	}
	return label + " (" + id + ")"
}

// Whether the address of a provider of the kind is the user's to give, as a server of their own's is
func (s Spec) Own() bool {
	return s.Local || s.BaseURL == ""
}

// Accounts by name with the titles they are shown by, in the order they are tried, read from what is kept each time they are asked for
func titled(accounts config.View, names []string) func() []config.Option {
	return func() []config.Option {
		var options []config.Option
		for _, name := range tried(accounts, names) {
			title, _ := accounts.View(name).Stored(providerconfig.Title).(string)
			options = append(options, config.Option{Value: name, Title: cmp.Or(strings.TrimSpace(title), name)})
		}
		return options
	}
}

// Names of the accounts in the order they are tried, read from what is kept alone: by their place, then by name
func tried(accounts config.View, names []string) []string {
	place := func(name string) int {
		n, _ := config.Whole(accounts.View(name).Stored(providerconfig.Priority))
		return n
	}
	sorted := slices.Clone(names)
	slices.SortStableFunc(sorted, func(a, b string) int { return cmp.Compare(place(a), place(b)) })
	return sorted
}

// Refusal of an account the provider does not have, named by the provider's title when the profile has it
func noAccount(instance Instance, id, name string) error {
	return fmt.Errorf("%s has no account named %s.", cmp.Or(instance.Label(), id), name)
}

// Name the account of a listed provider with the name is shown by, its name when the provider lists no such account
func AccountTitle(entry *providerv1.Provider, name string) string {
	for _, account := range entry.GetAccounts() {
		if account.GetName() == name {
			return account.GetTitle()
		}
	}
	return name
}

// Moment a limit lifts or a sign-in ends as a user reads it: the time alone today, otherwise the day and the time
func Clock(at time.Time) string {
	local, now := at.Local(), time.Now()
	if local.Year() == now.Year() && local.YearDay() == now.YearDay() {
		return local.Format("15:04")
	}
	return local.Format("Jan 2") + " at " + local.Format("15:04")
}
