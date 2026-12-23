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

	"github.com/lotekrelay/icebath/v2/internal/config"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// SetOutside enables or disables an external credential source (env var or another program's sign-in) in the provider's Ignored list,
// preserving raw references on other items. It reports whether the list changed.
func (r *Registry) SetOutside(cfg *config.Config, id, source string, on bool) (bool, error) {
	instance, ok := r.Instance(cfg, id)
	source = strings.TrimSpace(source)
	switch {
	case !ok:
		return false, noProvider(id)
	case source == "":
		return false, fmt.Errorf("Specify the environment variable or program providing the credential for %s.", instance.Label())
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

// listed filters written items matching named on either their raw or expanded values, preserving raw ${NAME} references on kept items.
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

// KeepKey copies an account's env-var API key into the profile keys file and clears key_env atomically.
func (r *Registry) KeepKey(cfg *config.Config, id, name, key string) error {
	instance, ok := r.Instance(cfg, id)
	if !ok || !slices.Contains(instance.Accounts, name) {
		return noAccount(instance, id, name)
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return fmt.Errorf("Missing key; the %s account was not changed.", instance.Label())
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

// Takes reports whether the provider accepts an external credential source (env var or program name).
func (i Instance) Takes(source string) bool {
	return !slices.Contains(i.Settings.GetStringSlice(providerconfig.Ignored), strings.TrimSpace(source))
}

// SetTurns toggles rotation for account name and clears rotation mode if no rotating accounts remain.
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

// Moved indicates an origin change was blocked because credentials are bound to the previous origin.
type Moved struct {
	// Label is the provider display title; From and To are the raw old and new addresses.
	Label, From, To string
}

func (m *Moved) Error() string {
	return "The saved API key is for " + m.From + ", not " + m.To + ". Enter an API key for the new address to save this change."
}

// Readdressed summarizes credentials, variables, accounts, and references dropped during an address change.
type Readdressed struct{ Dropped, Variables, Accounts, Named []string }

// SetAddress updates the provider's server address (or clears it to use the spec default when available).
// When moving to a new origin with bound credentials, key nil returns *Moved, "" drops bound credentials, and a non-empty key replaces them.
func (r *Registry) SetAddress(ctx context.Context, cfg *config.Config, id, address string, key *string) (Readdressed, error) {
	instance, ok := r.Instance(cfg, id)
	if !ok {
		return Readdressed{}, noProvider(id)
	}
	kind, known := r.named(instance.Spec.Name)
	address = strings.TrimRight(strings.TrimSpace(address), "/")
	if address == "" {
		if !known || kind.BaseURL == "" {
			return Readdressed{}, fmt.Errorf("%s requires a server address.", instance.Label())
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
	// Target the active non-sign-in account, or create a new account if none is eligible.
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

// nextAddress resolves the effective endpoint URL after setting base_url to address.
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

// bindings collects origin-bound credential fields per account and on the provider itself.
type bindings struct {
	accounts map[string]map[string]any
	own      map[string]any
}

func (b bindings) empty() bool {
	return len(b.accounts) == 0 && len(b.own) == 0
}

// add records a bound account field.
func (b bindings) add(account, field string, value any) {
	if b.accounts[account] == nil {
		b.accounts[account] = map[string]any{}
	}
	b.accounts[account][field] = value
}

// keys returns sorted dotted config keys for all recorded bindings.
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

// credentialsBound collects populated origin-bound fields (keys, headers, query params, and Bound settings, excluding OAuth tokens).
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

// credentialHeld reports whether an account map contains any credential field.
func (i Instance) credentialHeld(entry map[string]any) bool {
	names := []string{providerconfig.KeyEnv, providerconfig.KeyCmd, providerconfig.Program, providerconfig.SignIn, providerconfig.SignInKept}
	for _, field := range i.Spec.AccountFields() {
		names = append(names, field.Key)
	}
	return slices.ContainsFunc(names, func(name string) bool { return filledIn(entry[name]) })
}

// signedIn reports whether an account uses an interactive or external program sign-in rather than an API key.
func (i Instance) signedIn(entry map[string]any) bool {
	names := []string{providerconfig.Program, providerconfig.SignIn, providerconfig.SignInKept}
	for _, field := range i.Spec.AccountFields() {
		if field.Internal {
			names = append(names, field.Key)
		}
	}
	return slices.ContainsFunc(names, func(name string) bool { return filledIn(entry[name]) })
}

// keyVariables returns profile .env variable names referenced by account fields.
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

// boundVariables returns profile .env variable names referenced by Bound provider settings.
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

// expandedValue expands ${NAME} references in value using the provider config environment.
func (i Instance) expandedValue(value any) any {
	if cfg := i.Settings.Config(); cfg != nil {
		return cfg.Expanded(value)
	}
	return value
}

// keptIn extracts an env variable name from a raw name string (names=true) or ${NAME} reference (names=false).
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

// filledIn reports whether value is non-empty (trimmed non-empty string or truthy non-string).
func filledIn(value any) bool {
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text) != ""
	}
	return config.Truthy(value)
}

// entryOf returns the account map for name, or nil if absent.
func entryOf(accounts map[string]any, name string) map[string]any {
	entry, _ := accounts[name].(map[string]any)
	return entry
}

// holdKeys moves secret field values into the profile keys file via Hold and replaces them with ${VAR} references.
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

// restoreHeld rolls back Hold env-var writes if the accompanying config write fails.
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

// takeOut clears setting name and marks it null under Remote Config if inherited.
func takeOut(settings config.View, name string) error {
	if err := settings.Set(name, nil); err != nil {
		return err
	}
	return inherited(settings.Config(), settings.Key(name))
}

// inherited writes config.Null for cleared keys under Remote Config so parent-level defaults do not reappear.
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

// Address validates a literal server URL.
func Address(address string) error {
	return addressOf(address, address)
}

// WrittenAddress validates a server URL after expanding ${NAME} references, reporting unset variables without leaking set values.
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

// addressOf validates an expanded URL while displaying written in any error message.
func addressOf(read, written string) error {
	if !strings.HasPrefix(read, "http://") && !strings.HasPrefix(read, "https://") {
		return fmt.Errorf("%q is not a valid address. Start with http:// or https://.", written)
	}
	if _, err := url.Parse(read); err != nil || httpx.BaseOrigin(read).Host == "" {
		return fmt.Errorf("%q is not a valid server address. Use http://host:port/path.", written)
	}
	return nil
}

// Owns reports whether address belongs to provider id or its kind, and whether ownership could be determined.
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

// SetEnabled enables or disables provider id while preserving its settings and accounts.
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

// Disabled indicates a request targeted a disabled provider.
type Disabled struct{ ID, Label string }

func (d *Disabled) Error() string {
	return cmp.Or(d.Label, d.ID) + " is disabled. Enable it in /providers, or pick another model with /model."
}

// SetOffered shows or hides provider models in the model list while preserving configured model entries after NoModels.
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

// Offered reports whether i's models are shown in the model list.
func (i Instance) Offered() bool {
	return !i.Hidden
}
