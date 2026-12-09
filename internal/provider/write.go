package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// SetOutside turns off or on a credential that the provider finds outside its accounts: a variable with a key, or the sign-in that
// another program keeps on this computer. The source is the name of the variable or program, and a list item matches it in its written
// form or in its expanded form. The choice lives in the provider's Ignored list, which nothing else writes. Only that item changes, and
// every other item keeps the form the user wrote. It reports whether the list changed
func (r *Registry) SetOutside(cfg *config.Config, id, source string, on bool) (bool, error) {
	instance, ok := r.Instance(cfg, id)
	source = strings.TrimSpace(source)
	switch {
	case !ok:
		return false, noProvider(id)
	case source == "":
		return false, fmt.Errorf("Give the variable or program with the key or sign-in that %s should use or ignore.", instance.Label())
	}
	settings := instance.Settings
	ignored, named := listed(settings.Written(providerconfig.Ignored), settings.GetStringSlice(providerconfig.Ignored), func(have string) bool {
		return have == source
	})
	if named != on {
		return false, nil
	}
	if !on {
		ignored = append(ignored, source)
	}
	if len(ignored) == 0 {
		return true, takeOut(instance.Settings, providerconfig.Ignored)
	}
	return true, instance.Settings.Set(providerconfig.Ignored, ignored)
}

// listed returns the written list without the items that match. An item matches when named reports true for its written text or for
// the expanded text at the same place in read. A kept item stays in its written form with every ${NAME} in it. It also reports whether
// any item matched
func listed(written any, read []string, named func(item string) bool) ([]string, bool) {
	var left []string
	found := false
	for i, item := range cast.ToStringSlice(written) {
		if named(item) || i < len(read) && named(read[i]) {
			found = true
			continue
		}
		left = append(left, item)
	}
	return left, found
}

// KeepKey keeps the key that an account read from a variable in icebath, in one write, and the account stops reading the variable. The key
// never goes into the settings file: a key the profile's keys file holds under that variable already stays there, the account referring
// to the variable, and any other key is saved in the keys file with Hold, the account referring to where it went. The account keeps the
// limits it ran into because the key does not change
func (r *Registry) KeepKey(cfg *config.Config, id, name, key string) error {
	instance, ok := r.Instance(cfg, id)
	if !ok || !slices.Contains(instance.Accounts, name) {
		return noAccount(instance, id, name)
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return fmt.Errorf("There is no key to keep, so the %s account was not changed.", instance.Label())
	}
	variable := strings.TrimSpace(instance.AccountFields(name).GetString(providerconfig.KeyEnv))
	var kept any = "${" + variable + "}"
	var holds []config.Held
	before := maps.Clone(cfg.Dotenv())
	if !config.EnvName(variable) || strings.TrimSpace(before[variable]) != key || cfg.EnvOrigin(variable) != "" {
		held, err := cfg.Hold(instance.Settings.View(providerconfig.Accounts).View(name).Key(providerconfig.APIKeyField), key)
		if err != nil {
			return err
		}
		kept, holds = held.Kept, []config.Held{held}
	}
	err := r.rewrite(instance, func(stored map[string]any) error {
		entry, _ := table(stored, providerconfig.Accounts)[name].(map[string]any)
		if entry == nil {
			return noAccount(instance, id, name)
		}
		if kept == nil {
			delete(entry, providerconfig.APIKeyField)
		} else {
			entry[providerconfig.APIKeyField] = kept
		}
		delete(entry, providerconfig.KeyEnv)
		return nil
	})
	if err != nil {
		return errors.Join(err, restoreHeld(cfg, before, holds))
	}
	return nil
}

// Takes reports whether the provider uses a credential found outside its accounts. The source is the name of the variable or program that
// gives the credential
func (i Instance) Takes(source string) bool {
	return !slices.Contains(i.Settings.GetStringSlice(providerconfig.Ignored), strings.TrimSpace(source))
}

// SetTurns turns rotation on or off for an account. The same write updates the provider's account choice: when the last account in
// rotation leaves it while the provider rotates its accounts, the choice is cleared, and the provider tries every account in order again
func (r *Registry) SetTurns(cfg *config.Config, id, name string, on bool) error {
	instance, ok := r.Instance(cfg, id)
	if !ok || !slices.Contains(instance.Accounts, name) {
		return noAccount(instance, id, name)
	}
	return r.rewrite(instance, func(kept map[string]any) error {
		accounts := table(kept, providerconfig.Accounts)
		entry, _ := accounts[name].(map[string]any)
		if entry == nil {
			return noAccount(instance, id, name)
		}
		if on {
			entry[providerconfig.InRotation] = true
			return nil
		}
		delete(entry, providerconfig.InRotation)
		turning := slices.ContainsFunc(instance.Accounts, func(other string) bool {
			marked, _ := table(accounts, other)[providerconfig.InRotation].(bool)
			return other != name && marked
		})
		if !turning && kept[providerconfig.Account] == providerconfig.Rotation {
			delete(kept, providerconfig.Account)
		}
		return nil
	})
}

// Moved refuses an address change that takes the provider to another origin while it keeps credentials for the old one, nothing written
type Moved struct {
	// Label is the provider's title, From and To the old and new addresses as the user wrote them
	Label, From, To string
}

func (m *Moved) Error() string {
	return "The saved API key is for " + m.From + ", not " + m.To + ". Enter the API key for the new address to save this change."
}

// Readdressed says what an address change took away with the old address: the fields it dropped by key, the variables it cleared from
// the profile's .env, the accounts it removed for keeping no credential once those fields were gone, and what named those accounts
type Readdressed struct{ Dropped, Variables, Accounts, Named []string }

// SetAddress writes the server address for the provider. The address must start with http:// or https:// after its variables are
// expanded, and the written form is kept without a trailing slash. An empty address removes the setting, so the provider uses its kind's
// default address; it is refused when the kind has no default address. A credential belongs to the origin it was entered for: when the
// address requests go to moves to another origin while the provider keeps credentials bound to its address, key nil refuses the change
// with *Moved and writes nothing, "" drops every bound credential and keeps none, and a key drops them and keeps the key in the account in
// use. An address on the same origin, or a first address, keeps every credential. A key given with any change is kept the same way: as
// the API key of the account in use when that account keeps no sign-in, in place of the variable and the command its key came from,
// otherwise of a new account named as Connect names one. Each account left with no credential is removed, and the variables of the
// profile's .env that only the dropped credentials read are cleared. It all lands in one write of the provider
func (r *Registry) SetAddress(ctx context.Context, cfg *config.Config, id, address string, key *string) (Readdressed, error) {
	instance, ok := r.Instance(cfg, id)
	if !ok {
		return Readdressed{}, noProvider(id)
	}
	kind, known := r.named(instance.Spec.Name)
	address = strings.TrimRight(strings.TrimSpace(address), "/")
	if address == "" {
		if !known || kind.BaseURL == "" {
			return Readdressed{}, fmt.Errorf("%s needs its server address.", instance.Label())
		}
	} else if err := WrittenAddress(cfg, address); err != nil {
		return Readdressed{}, err
	}
	stored, _ := clone(instance.Settings.Stored("")).(map[string]any)
	if stored == nil {
		return Readdressed{}, noProvider(id)
	}
	old, next := instance.Spec.BaseURL, r.nextAddress(cfg, instance, kind, address)
	drop := bindings{accounts: map[string]map[string]any{}, own: map[string]any{}}
	if old != "" && !httpx.SameBaseOrigin(old, next) {
		drop = instance.credentialsBound(stored)
	}
	text := ""
	if key != nil {
		text = strings.TrimSpace(*key)
	}
	switch {
	case drop.empty() && text == "" && address == "":
		return Readdressed{}, takeOut(instance.Settings, providerconfig.BaseURL)
	case drop.empty() && text == "":
		return Readdressed{}, instance.Settings.Set(providerconfig.BaseURL, address)
	case !drop.empty() && key == nil:
		return Readdressed{}, &Moved{Label: instance.Label(), From: instance.Address.Put(old), To: cmp.Or(address, next)}
	}
	accounts, _ := stored[providerconfig.Accounts].(map[string]any)
	var removed, left []string
	for _, name := range instance.Accounts {
		entry := maps.Clone(entryOf(accounts, name))
		dropped, touched := drop.accounts[name]
		for field := range dropped {
			delete(entry, field)
		}
		if touched && !instance.credentialHeld(entry) {
			removed = append(removed, name)
		} else {
			left = append(left, name)
		}
	}
	// The account that takes the key: the one in use when it keeps no sign-in, otherwise a new one after those that stay
	target, title, made := "", "", false
	var given map[string]any
	var variables []string
	if text != "" {
		var err error
		if given, err = credentialFields(instance, map[string]any{providerconfig.APIKeyField: text}, true); err != nil {
			return Readdressed{}, err
		}
		if entry := entryOf(accounts, instance.Account); instance.Account != "" && !instance.signedIn(entry) {
			target = instance.Account
			removed = slices.DeleteFunc(removed, func(name string) bool { return name == target })
			if !slices.Contains(left, target) {
				left = append(left, target)
			}
			if variable := keptIn(entry[providerconfig.APIKeyField], false); variable != "" {
				variables = append(variables, variable)
			}
			for _, field := range []string{providerconfig.KeyEnv, providerconfig.KeyCmd} {
				if filledIn(entry[field]) {
					drop.add(target, field, entry[field])
				}
			}
		} else {
			staying := instance
			staying.Accounts = left
			title = freeTitle(staying, wayTitle(instance, given))
			target = providerconfig.KeyOf(title, "account", func(key string) bool { return slices.Contains(instance.Accounts, key) })
			made = true
		}
	}
	before := maps.Clone(cfg.Dotenv())
	var holds []config.Held
	if target != "" {
		var err error
		holds, err = holdKeys(cfg, instance.Settings.View(providerconfig.Accounts).View(target), declaredFields(instance), given)
		if err != nil {
			return Readdressed{}, err
		}
	}
	err := r.rewrite(instance, func(kept map[string]any) error {
		if address == "" {
			delete(kept, providerconfig.BaseURL)
		} else {
			kept[providerconfig.BaseURL] = address
		}
		for field := range drop.own {
			delete(kept, field)
		}
		accounts, _ := kept[providerconfig.Accounts].(map[string]any)
		if target != "" {
			accounts = table(kept, providerconfig.Accounts)
		}
		for name, fields := range drop.accounts {
			if entry, ok := accounts[name].(map[string]any); ok {
				for field := range fields {
					delete(entry, field)
				}
			}
		}
		for _, name := range removed {
			delete(accounts, name)
		}
		if target != "" {
			entry, _ := accounts[target].(map[string]any)
			if entry == nil {
				entry = map[string]any{providerconfig.Title: title}
				if n := len(left); n > 0 {
					entry[providerconfig.Priority] = max(cast.ToInt(entryOf(accounts, left[n-1])[providerconfig.Priority])+1, n)
				}
				accounts[target] = entry
			}
			maps.Copy(entry, given)
		}
		choice, _ := kept[providerconfig.Account].(string)
		switch {
		case target != "" && (slices.Contains(removed, choice) || made && len(left) == 0):
			kept[providerconfig.Account] = target
		case slices.Contains(removed, choice):
			delete(kept, providerconfig.Account)
		}
		rotating := false
		for name := range accounts {
			marked, _ := entryOf(accounts, name)[providerconfig.InRotation].(bool)
			rotating = rotating || marked
		}
		switch {
		case slices.Contains(removed, choice) && kept[providerconfig.Account] == nil && rotating:
			kept[providerconfig.Account] = providerconfig.Rotation
		case kept[providerconfig.Account] == providerconfig.Rotation && !rotating:
			delete(kept, providerconfig.Account)
		}
		return nil
	})
	if err != nil {
		return Readdressed{}, errors.Join(err, restoreHeld(cfg, before, holds))
	}
	readdressed := Readdressed{Dropped: drop.keys(instance), Accounts: removed}
	for _, name := range slices.Sorted(maps.Keys(drop.accounts)) {
		variables = append(variables, instance.keyVariables(drop.accounts[name])...)
	}
	variables = append(variables, instance.boundVariables(drop.own)...)
	var cleared Removed
	if err := r.unlink(cfg, &cleared, variables...); err != nil {
		return readdressed, err
	}
	readdressed.Variables = cleared.Variables
	for _, name := range removed {
		named, err := r.follow(ctx, cfg, Change{Provider: instance.ID, Account: name})
		readdressed.Named = append(readdressed.Named, named...)
		if err != nil {
			return readdressed, err
		}
	}
	return readdressed, nil
}

// Address requests of the provider go to once its address setting holds the address given, "" for its kind's own, as its kind makes the
// address of what the setting holds. The address read now while a variable or the administrator decides the setting, as either wins over
// what the file holds
func (r *Registry) nextAddress(cfg *config.Config, instance Instance, kind Spec, address string) string {
	if _, setting, ok := cfg.Setting(instance.Settings.Key(providerconfig.BaseURL)); ok {
		if source, _ := cfg.Source(setting); source == config.FromManaged || source == config.FromEnvironment {
			return instance.Spec.BaseURL
		}
	}
	base := kind.BaseURL
	if address != "" {
		read, _ := cfg.Expanded(address).(string)
		base = strings.TrimRight(strings.TrimSpace(read), "/")
	}
	if kind.Resolve == nil {
		return base
	}
	kind.BaseURL = base
	if mode := instance.Settings.GetString(providerconfig.APIMode); KnownMode(mode) {
		kind.Mode = APIMode(mode)
	}
	return kind.Resolve(kind, instance.Settings).BaseURL
}

// Credentials a provider keeps for its address, each with the value it holds: the fields of each account by its name, and the provider's
// own settings
type bindings struct {
	accounts map[string]map[string]any
	own      map[string]any
}

func (b bindings) empty() bool {
	return len(b.accounts) == 0 && len(b.own) == 0
}

// Adds a field of an account with the value it holds
func (b bindings) add(account, field string, value any) {
	if b.accounts[account] == nil {
		b.accounts[account] = map[string]any{}
	}
	b.accounts[account][field] = value
}

// Keys of the fields, sorted: the provider's own, then those of each account
func (b bindings) keys(instance Instance) []string {
	var keys []string
	for _, field := range slices.Sorted(maps.Keys(b.own)) {
		keys = append(keys, instance.Settings.Key(field))
	}
	for _, name := range slices.Sorted(maps.Keys(b.accounts)) {
		account := instance.Settings.View(providerconfig.Accounts).View(name)
		for _, field := range slices.Sorted(maps.Keys(b.accounts[name])) {
			keys = append(keys, account.Key(field))
		}
	}
	return keys
}

// Credentials that hold something among what the provider keeps, as a copy of its settings holds them, that are bound to its address:
// every account's API key, the variable and the command its key comes from and each secret of its kind a user gives, which the tokens of a
// sign-in are not; the provider's extra headers and query parameters, and each setting its kind binds to the address
func (i Instance) credentialsBound(kept map[string]any) bindings {
	out := bindings{accounts: map[string]map[string]any{}, own: map[string]any{}}
	fields := []string{providerconfig.APIKeyField, providerconfig.KeyEnv, providerconfig.KeyCmd}
	for _, field := range i.Spec.AccountFields() {
		if field.Secret && !field.Internal && !slices.Contains(fields, field.Key) {
			fields = append(fields, field.Key)
		}
	}
	accounts, _ := kept[providerconfig.Accounts].(map[string]any)
	for _, name := range i.Accounts {
		entry := entryOf(accounts, name)
		for _, field := range fields {
			if filledIn(entry[field]) {
				out.add(name, field, entry[field])
			}
		}
	}
	for _, field := range append([]string{providerconfig.ExtraHeaders, providerconfig.ExtraQuery}, i.Spec.Bound...) {
		if filledIn(kept[field]) {
			out.own[field] = kept[field]
		}
	}
	return out
}

// Whether the account keeps a credential among its fields: a field its kind declares, the variable or the command its key comes from, the
// program whose sign-in it uses, or what an extension keeps of its sign-in
func (i Instance) credentialHeld(entry map[string]any) bool {
	names := []string{providerconfig.KeyEnv, providerconfig.KeyCmd, providerconfig.Program, providerconfig.SignIn, providerconfig.SignInKept}
	for _, field := range i.Spec.AccountFields() {
		names = append(names, field.Key)
	}
	return slices.ContainsFunc(names, func(name string) bool { return filledIn(entry[name]) })
}

// Whether the account keeps a sign-in rather than a key: the program whose sign-in it uses, the sign-in of an extension, or what its kind
// keeps of a sign-in
func (i Instance) signedIn(entry map[string]any) bool {
	names := []string{providerconfig.Program, providerconfig.SignIn, providerconfig.SignInKept}
	for _, field := range i.Spec.AccountFields() {
		if field.Internal {
			names = append(names, field.Key)
		}
	}
	return slices.ContainsFunc(names, func(name string) bool { return filledIn(entry[name]) })
}

// Variables of the profile's .env the fields of an account keep its keys in: the one its key_env names as it reads, and the one each secret
// field refers to as one whole ${NAME}
func (i Instance) keyVariables(fields map[string]any) []string {
	secret := map[string]bool{providerconfig.APIKeyField: true, providerconfig.SignInKept: true}
	for _, field := range i.Spec.AccountFields() {
		if field.Secret {
			secret[field.Key] = true
		}
	}
	var out []string
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		variable := ""
		switch {
		case name == providerconfig.KeyEnv:
			variable = keptIn(i.expandedValue(fields[name]), true)
		case secret[name]:
			variable = keptIn(fields[name], false)
		}
		if variable != "" {
			out = append(out, variable)
		}
	}
	return out
}

// Variables of the profile's .env the settings of the provider its kind binds to the address keep a key in: the one a setting that names a
// variable names as it reads, and the one a secret setting refers to as one whole ${NAME}
func (i Instance) boundVariables(settings map[string]any) []string {
	var out []string
	for _, key := range i.Spec.Bound {
		value, ok := settings[key]
		if !ok {
			continue
		}
		variable := keptIn(value, false)
		if !slices.ContainsFunc(i.Spec.Settings, func(setting config.Setting) bool { return setting.Key == key && setting.Secret }) {
			variable = keptIn(i.expandedValue(value), true)
		}
		if variable != "" {
			out = append(out, variable)
		}
	}
	return out
}

// Value kept in the provider's settings as it reads, every ${NAME} in its text read from the profile's environment
func (i Instance) expandedValue(value any) any {
	if cfg := i.Settings.Config(); cfg != nil {
		return cfg.Expanded(value)
	}
	return value
}

// Variable of the .env a value keeps a key in: for a field that names a variable, the name it holds, and for a field that holds a key, the
// variable it refers to when it is one whole ${NAME}. Empty for any other value
func keptIn(value any, names bool) string {
	text, _ := value.(string)
	text = strings.TrimSpace(text)
	switch {
	case names && config.EnvName(text):
		return text
	case !names && config.Reference(text):
		return text[2 : len(text)-1]
	}
	return ""
}

// Whether a value kept in the settings holds something: text other than spaces, or any other value that is not empty, zero or false
func filledIn(value any) bool {
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text) != ""
	}
	return config.Truthy(value)
}

// Table of the account under the name in a copy of what a provider keeps, nil when there is none
func entryOf(accounts map[string]any, name string) map[string]any {
	entry, _ := accounts[name].(map[string]any)
	return entry
}

// Keeps the text of each secret field among the fields in the profile's keys file with Hold, and puts what Hold keeps in its place in the
// field, so the account keeps a reference to its key in the settings file and never the key. What Hold saved, for a write that fails to
// put back with restoreHeld
func holdKeys(cfg *config.Config, account config.View, declared map[string]config.Setting, fields map[string]any) ([]config.Held, error) {
	before := maps.Clone(cfg.Dotenv())
	var holds []config.Held
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		text, ok := fields[name].(string)
		if !ok || !declared[name].Secret {
			continue
		}
		held, err := cfg.Hold(account.Key(name), text)
		if err != nil {
			return nil, errors.Join(err, restoreHeld(cfg, before, holds))
		}
		holds = append(holds, held)
		if held.Kept == nil {
			delete(fields, name)
		} else {
			fields[name] = held.Kept
		}
	}
	return holds, nil
}

// Puts each variable Hold saved in the profile's keys file back as the file held it before, for a write of the settings that did not
// happen: the value it held then, or nothing when it held none and nothing reads it
func restoreHeld(cfg *config.Config, before map[string]string, holds []config.Held) error {
	var errs []error
	for _, held := range slices.Backward(holds) {
		if !slices.Contains(held.Profiles, cfg.Profile()) {
			continue
		}
		value, had := before[held.Variable]
		if had || len(cfg.Readers(held.Variable)) == 0 {
			errs = append(errs, cfg.RestoreEnv(held.Variable, value, had))
		}
	}
	return errors.Join(errs...)
}

// Takes the setting under the name out of the settings, so it reads its default
func takeOut(settings config.View, name string) error {
	if err := settings.Set(name, nil); err != nil {
		return err
	}
	return inherited(settings.Config(), settings.Key(name))
}

// Keeps each key with no value where Remote Config still gives it one after the profile's settings let it go, as a level above the
// profile's may: a key held with no value reads its default, so nothing the profile took out comes back from above. Nothing for settings
// kept in files
func inherited(cfg *config.Config, keys ...string) error {
	if cfg == nil || len(keys) == 0 {
		return nil
	}
	if backend, err := cfg.Backend(); err != nil || backend != "remote" {
		return nil
	}
	nulls := map[string]any{}
	for _, key := range keys {
		if cfg.Stored(key) != nil {
			nulls[key] = config.Null
		}
	}
	if len(nulls) == 0 {
		return nil
	}
	return cfg.SetAll(nulls)
}

// Address returns the reason that text can't be a server address, or nil when the text is a usable address
func Address(address string) error {
	return addressOf(address, address)
}

// WrittenAddress returns the reason that an address in the user's written form can't be a server address, or nil when it is usable. The
// check reads each ${NAME} from the profile's environment, and the refusal shows the written form. A refusal also lists each variable
// in the address that is not set, and never shows the value of a variable that is set
func WrittenAddress(cfg *config.Config, address string) error {
	read, _ := cfg.Expanded(address).(string)
	err := addressOf(strings.TrimRight(strings.TrimSpace(read), "/"), address)
	if err == nil {
		return nil
	}
	if unset := cfg.Unset(config.Setting{}, address); unset != "" {
		return errors.New(err.Error() + " " + unset)
	}
	return err
}

// addressOf returns the reason that the expanded address read can't be a server address, and shows the written form in the refusal. A
// usable address starts with http:// or https://, has an origin with a host and a valid port (BaseOrigin), and parses as a URL for
// Go's HTTP client
func addressOf(read, written string) error {
	if !strings.HasPrefix(read, "http://") && !strings.HasPrefix(read, "https://") {
		return fmt.Errorf("%q can't be an address. Start it with http:// or https://.", written)
	}
	if _, err := url.Parse(read); err != nil || httpx.BaseOrigin(read).Host == "" {
		return fmt.Errorf("%q is not a server address. Write it as http://host:port/path.", written)
	}
	return nil
}

// Owns reports whether the address is the provider's own, the provider named by its id in the profile or by its kind. Owned: the address of
// the provider's own server when the user gave it one, an address its kind serves, any address for a kind whose address is the user's to
// give, and any address for a name nothing knows. Not owned: another address than the one the user gave the provider, and the address
// another kind serves. known is false when nothing can say whose the address is, such as a proxy or a server on the local network
func (r *Registry) Owns(cfg *config.Config, id, address string) (owned, known bool) {
	read, _ := cfg.Expanded(strings.TrimSpace(address)).(string)
	host := httpx.BaseHost(read)
	if host == "" {
		return false, false
	}
	var kind Spec
	found := false
	if instance, ok := r.Instance(cfg, id); ok {
		if instance.Address.Set && instance.Spec.BaseURL != "" {
			return httpx.BaseHost(instance.Spec.BaseURL) == host, true
		}
		kind, found = r.named(instance.Spec.Name)
	} else {
		kind, found = r.Spec(id)
	}
	switch {
	case !found:
		return true, true
	case kind.Owns(read):
		return true, true
	}
	for _, other := range r.Specs() {
		if !other.Own() && other.Owns(read) {
			return other.Name == kind.Name, true
		}
	}
	return false, false
}

// SetEnabled turns the provider on or off, in one write and none when it is so already. A provider turned off keeps its settings and
// accounts, and nothing uses it until it is turned on again
func (r *Registry) SetEnabled(cfg *config.Config, id string, on bool) error {
	instance, ok := r.Instance(cfg, id)
	switch {
	case !ok:
		return noProvider(id)
	case instance.Disabled != on:
		return nil
	case on:
		return takeOut(instance.Settings, providerconfig.Enabled)
	}
	return instance.Settings.Set(providerconfig.Enabled, false)
}

// Disabled refuses a request to a provider the user turned off
type Disabled struct{ ID, Label string }

func (d *Disabled) Error() string {
	return cmp.Or(d.Label, d.ID) + " is turned off. Turn it on in /providers, or pick another model with /model."
}

// SetOffered shows or hides the provider's models in the model list. The provider's Models setting starts with NoModels while the models
// are hidden, and the picked models after that entry stay unchanged, so the same models come back when they are shown again
func (r *Registry) SetOffered(cfg *config.Config, id string, on bool) error {
	instance, ok := r.Instance(cfg, id)
	if !ok {
		return noProvider(id)
	}
	if instance.Hidden != on {
		return nil
	}
	picked := slices.DeleteFunc(slices.Clone(instance.Listed), func(model string) bool { return model == providerconfig.NoModels })
	if !on {
		return instance.Settings.Set(providerconfig.Models, append([]string{providerconfig.NoModels}, picked...))
	}
	if len(picked) == 0 {
		return takeOut(instance.Settings, providerconfig.Models)
	}
	return instance.Settings.Set(providerconfig.Models, picked)
}

// Offered reports whether the model list offers the provider's models
func (i Instance) Offered() bool {
	return !i.Hidden
}
