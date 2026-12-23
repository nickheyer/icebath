package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Instance represents a configured provider entry in a profile.
type Instance struct {
	// ID is the provider key in the profile.
	ID string
	// Spec is the resolved provider kind with display title and base URL applied.
	Spec Spec
	// Known reports whether a plugin registers this provider's kind.
	Known bool
	// Models lists selected model IDs, or all listed models when empty.
	Models []string
	// Hidden reports whether NoModels hides this provider's models from the model list.
	Hidden bool
	// Disabled reports whether the provider is turned off (Instances skips it, while Every includes it for listing and management).
	Disabled bool
	// Address and Model hold raw user-written values (preserving ${NAME}) alongside their expanded values.
	Address, Model Written
	Listed         []string
	// Account is the active account name, or empty if none is configured.
	Account string
	// Accounts lists account names in priority order.
	Accounts []string
	// Pinned reports whether the provider is pinned to Account.
	Pinned bool
	// Rotate reports whether the provider rotates across accounts marked for rotation.
	Rotate bool
	// Own reports whether the server URL is user-supplied rather than fixed by the spec.
	Own bool
	// Settings is a scoped config view for this provider.
	Settings config.View
}

// Launch returns the command and arguments for a process-backed provider from env vars, provider settings, or spec defaults.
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
				return command, nil, errors.New("Cannot parse arguments in " + spec.ProcessArgsEnvVar + ": " + err.Error() + ". Use shell quoting in " +
					spec.ProcessArgsEnvVar + ".")
			}
			return command, words, nil
		}
	}
	// User-configured argument slices are passed through verbatim.
	if words := i.Settings.GetStringSlice(providerconfig.Args); len(words) > 0 {
		return command, words, nil
	}
	return command, slices.Clone(spec.ProcessArgs), nil
}

func (i Instance) Label() string {
	return cmp.Or(i.Spec.DisplayName, i.ID)
}

// AccountFields returns a scoped config view for the named account.
func (i Instance) AccountFields(name string) config.View {
	return i.Settings.View(providerconfig.Accounts).View(name).Within()
}

// AccountTitle returns the display title for name, falling back to name.
func (i Instance) AccountTitle(name string) string {
	return cmp.Or(strings.TrimSpace(i.AccountFields(name).WrittenString(providerconfig.Title)), name)
}

// providers returns the root config view for all providers.
func providers(cfg *config.Config) config.View {
	return cfg.View(providerconfig.Key)
}

// Instances returns enabled providers in display order.
func (r *Registry) Instances(cfg *config.Config) []Instance {
	return slices.DeleteFunc(r.Every(cfg), func(instance Instance) bool { return instance.Disabled })
}

// Every returns all configured providers in display order, including disabled providers.
func (r *Registry) Every(cfg *config.Config) []Instance {
	reading := cfg.Reading()
	var instances []Instance
	for _, id := range providers(reading).Names() {
		instances = append(instances, r.instance(cfg, reading, id))
	}
	sortInstances(instances)
	return instances
}

// sortInstances sorts providers by display label, then ID.
func sortInstances(instances []Instance) {
	slices.SortStableFunc(instances, func(a, b Instance) int {
		return cmp.Or(strings.Compare(strings.ToLower(a.Label()), strings.ToLower(b.Label())), strings.Compare(a.ID, b.ID))
	})
}

// First returns the first enabled provider matching kind, or false if none exists.
func (r *Registry) First(cfg *config.Config, kind string) (Instance, bool) {
	reading := cfg.Reading()
	var found []Instance
	for _, id := range providers(reading).Names() {
		// Match stored provider type against kind or its resolved spec name.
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

// Instance returns the configured provider with id, or false if not found.
func (r *Registry) Instance(cfg *config.Config, id string) (Instance, bool) {
	id = strings.ToLower(strings.TrimSpace(id))
	if !config.Named(id) || !providers(cfg).View(id).Exists() {
		return Instance{}, false
	}
	return r.instance(cfg, cfg.Reading(), id), true
}

// Named looks up a provider by id or returns the first enabled provider matching a spec name or alias.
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

// instance builds an Instance from a single config snapshot.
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
			// Explicit key_header overrides per-API spec defaults.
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

// ordered returns account names sorted by priority.
func ordered(accounts config.View) []string {
	names := accounts.Names()
	slices.SortStableFunc(names, func(a, b string) int {
		return cmp.Compare(accounts.View(a).GetInt(providerconfig.Priority), accounts.View(b).GetInt(providerconfig.Priority))
	})
	return names
}

// Options returns dynamic config options for all configured providers, labeling disabled providers as "Off".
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

// Add creates a new provider entry in cfg under id or a generated key from title or kind.
func (r *Registry) Add(cfg *config.Config, kind, id, title, address string) (Instance, error) {
	spec, ok := r.Spec(kind)
	if !ok || spec.Hidden {
		return Instance{}, fmt.Errorf("Unknown provider kind %s.", kind)
	}
	id, title = strings.ToLower(strings.TrimSpace(id)), strings.TrimSpace(title)
	address = strings.TrimRight(strings.TrimSpace(address), "/")
	taken := func(name string) bool { return providers(cfg).View(name).Exists() }
	switch {
	case address == "" && spec.BaseURL == "" && (spec.BaseURLEnv == "" || strings.TrimSpace(cfg.Getenv(spec.BaseURLEnv)) == ""):
		return Instance{}, fmt.Errorf("%s needs the address of its server. Give base_url, such as http://127.0.0.1:8080/v1.", spec.Label())
	case id != "" && !config.Named(id):
		return Instance{}, fmt.Errorf("%q is not a valid provider name. Use lowercase letters, digits, dashes, or underscores.", id)
	case id != "" && taken(id):
		return Instance{}, fmt.Errorf("Profile already contains a provider named %s.", id)
	}
	// A server already added under this kind and address is reused unless a new name is asked for, so adding it again does not leave
	// two providers for one server.
	if spec.Own() && address != "" {
		for _, instance := range r.Every(cfg) {
			same := func(written string) bool { return strings.EqualFold(strings.TrimRight(written, "/"), address) }
			if id == "" && instance.Spec.Name == spec.Name && (same(instance.Address.As) || same(instance.Address.Read)) {
				return instance, nil
			}
		}
		if title == "" {
			title = addressTitle(address)
		}
	}
	switch {
	case id == "" && title != "":
		id = providerconfig.KeyOf(title, spec.Name, taken)
	case id == "":
		id = providerconfig.KeyOf(spec.Name, spec.Name, taken)
	}
	entry := map[string]any{providerconfig.Type: spec.Name}
	if title != "" {
		entry[providerconfig.Title] = title
	}
	if address != "" {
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

// addressTitle names a server by its address: "Local (host:port)" for this machine, otherwise its host and port.
func addressTitle(address string) string {
	shown := address
	if _, rest, cut := strings.Cut(shown, "://"); cut {
		shown = rest
	}
	shown, _, _ = strings.Cut(shown, "/")
	shown = shown[strings.LastIndexByte(shown, '@')+1:]
	if shown == "" {
		return ""
	}
	if httpx.Loopback(httpx.BaseHost(address)) {
		return "Local (" + shown + ")"
	}
	return shown
}

// standing lists account metadata fields preserved across credential updates.
var standing = []string{providerconfig.Title, providerconfig.Priority, providerconfig.InRotation}

// Connect saves credentials into a provider account, creating one if name is empty and storing secrets in the profile keys file.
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
	// Env variables referenced by the replaced credential, cleaned up if unused.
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

// wayTitle returns a default display title for a new account based on its credential source.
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

// freeTitle appends a numeric suffix if title is already taken by another account.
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

// credentialFields validates and normalizes submitted credential fields against declared account settings.
func credentialFields(instance Instance, fields map[string]any, exists bool) (map[string]any, error) {
	declared := declaredFields(instance)
	out := map[string]any{}
	for name, value := range fields {
		field, ok := declared[name]
		if !ok {
			return nil, fmt.Errorf("Cannot save sign-in field for a %s account.", instance.Label())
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
			return nil, fmt.Errorf("%s is not a valid environment variable name. Use letters, digits, and underscores starting with a letter.",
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
		return nil, fmt.Errorf("Missing API key or sign-in, so the %s account was not changed.", instance.Label())
	}
	return nil, fmt.Errorf("Missing API key or sign-in, so no %s account was created.", instance.Label())
}

// declaredFields returns all valid account settings for instance.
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

// Removed summarizes side effects of removing a provider or account.
type Removed struct {
	Variables []string
	Named     []string
}

// Remove deletes a provider, unlinks unused env variables, and clears referencing settings and followers.
func (r *Registry) Remove(ctx context.Context, cfg *config.Config, id string) (Removed, error) {
	instance, ok := r.Instance(cfg, id)
	if !ok || instance.ID != strings.ToLower(strings.TrimSpace(id)) {
		return Removed{}, noProvider(id)
	}
	var linked []string
	var entries []map[string]any
	for _, account := range instance.Accounts {
		entry, _ := instance.AccountFields(account).Stored("").(map[string]any)
		linked = append(linked, instance.keyVariables(entry)...)
		entries = append(entries, entry)
	}
	own, _ := instance.Settings.Stored("").(map[string]any)
	linked = append(linked, instance.boundVariables(own)...)
	if err := providers(cfg).View(instance.ID).Remove(); err != nil {
		return Removed{}, err
	}
	if err := inherited(cfg, providers(cfg).Key(instance.ID)); err != nil {
		return Removed{}, err
	}
	r.forget(cfg, entries...)
	var removed Removed
	if err := r.unlink(cfg, &removed, linked...); err != nil {
		return removed, err
	}
	named, err := r.follow(ctx, cfg, Change{Provider: instance.ID})
	removed.Named = named
	return removed, err
}

// RemoveAccount deletes an account, updates the provider's account selection, unlinks unused env variables, and notifies followers.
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
	r.forget(cfg, entry)
	var removed Removed
	if err := r.unlink(cfg, &removed, linked...); err != nil {
		return removed, err
	}
	named, err := r.follow(ctx, cfg, Change{Provider: instance.ID, Account: name})
	removed.Named = named
	return removed, err
}

// Keys is the folder under a profile's folder that holds the files sign-ins keep for its accounts, such as key files the user handed
// over.
const Keys = "keys"

// KeptKey reports whether path is a file that a sign-in kept in the keys folder of the profile folder dir.
func KeptKey(dir, path string) bool {
	path = strings.TrimSpace(path)
	if dir == "" || path == "" || !filepath.IsAbs(path) {
		return false
	}
	rel, err := filepath.Rel(filepath.Join(dir, Keys), filepath.Clean(path))
	return err == nil && rel != "." && !strings.HasPrefix(rel, "..") && !strings.ContainsRune(rel, filepath.Separator)
}

// forget deletes the key files that sign-ins kept for the removed account entries, unless an account still in the profile names them.
func (r *Registry) forget(cfg *config.Config, entries ...map[string]any) {
	dir := cfg.ProfileDir(cfg.Profile())
	var files []string
	for _, entry := range entries {
		files = append(files, keptFiles(dir, entry)...)
	}
	if len(files) == 0 {
		return
	}
	held := map[string]bool{}
	for _, instance := range r.Every(cfg) {
		for _, account := range instance.Accounts {
			entry, _ := instance.AccountFields(account).Stored("").(map[string]any)
			for _, file := range keptFiles(dir, entry) {
				held[file] = true
			}
		}
	}
	for _, file := range files {
		if held[file] {
			continue
		}
		if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Warn().Str("file", file).Err(err).Msg("Failed to delete the key file of a removed account")
		}
	}
}

// keptFiles returns the files under the keys folder of dir that the values of entry name, nested tables included.
func keptFiles(dir string, entry map[string]any) []string {
	var files []string
	for _, value := range entry {
		switch typed := value.(type) {
		case string:
			if KeptKey(dir, typed) {
				files = append(files, filepath.Clean(strings.TrimSpace(typed)))
			}
		case map[string]any:
			files = append(files, keptFiles(dir, typed)...)
		}
	}
	return files
}

// unlink removes unused environment variables from the profile .env file.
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

// linked reports whether variable is still referenced by any provider, account, or config setting.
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

// UseAccount sets the active account or rotation mode for provider id.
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
			return fmt.Errorf("No %s account is in rotation. Enable rotation on accounts first.", instance.Label())
		}
	case !slices.Contains(instance.Accounts, name):
		return noAccount(instance, id, name)
	}
	return instance.Settings.Set(providerconfig.Account, name)
}

// RenameAccount updates an account's display title and moves it to a derived key in place.
func (r *Registry) RenameAccount(ctx context.Context, cfg *config.Config, id, name, title string) (string, error) {
	instance, ok := r.Instance(cfg, id)
	title = strings.TrimSpace(title)
	switch {
	case !ok || !slices.Contains(instance.Accounts, name):
		return "", noAccount(instance, id, name)
	case title == "":
		return "", errors.New("Account name must contain at least one letter or digit.")
	}
	to := providerconfig.KeyOf(title, "account", func(key string) bool { return key != name && slices.Contains(instance.Accounts, key) })
	return to, r.rekeyAccount(ctx, cfg, instance, name, to, &title)
}

// RekeyAccount moves an account to a new key in place while keeping its title.
func (r *Registry) RekeyAccount(ctx context.Context, cfg *config.Config, id, name, to string) error {
	instance, ok := r.Instance(cfg, id)
	switch {
	case !ok || !slices.Contains(instance.Accounts, name):
		return noAccount(instance, id, name)
	case !config.Named(to):
		return fmt.Errorf("%q is not a valid account name. Use lowercase letters, digits, dashes, or underscores.", to)
	case to != name && slices.Contains(instance.Accounts, to):
		return fmt.Errorf("%s already has an account named %s.", instance.Label(), to)
	}
	return r.rekeyAccount(ctx, cfg, instance, name, to, nil)
}

// rekeyAccount moves an account to key to in place, updating the provider's active selection, title, and followers.
func (r *Registry) rekeyAccount(ctx context.Context, cfg *config.Config, instance Instance, name, to string, title *string) error {
	accounts := instance.Settings.View(providerconfig.Accounts)
	chosen, _ := instance.Settings.Stored(providerconfig.Account).(string)
	follows := to != name && chosen == name
	// Verify writable locks on follow-up keys before moving the account.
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

// Rename updates a provider's display title and moves it to a derived key in place.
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

// Rekey moves a provider to a new key in place while keeping its title.
func (r *Registry) Rekey(ctx context.Context, cfg *config.Config, id, to string) error {
	instance, ok := r.Instance(cfg, id)
	switch {
	case !ok || instance.ID != strings.ToLower(strings.TrimSpace(id)):
		return noProvider(id)
	case !config.Named(to):
		return fmt.Errorf("%q is not a valid provider name. Use lowercase letters, digits, dashes, or underscores.", to)
	case to != instance.ID && providers(cfg).View(to).Exists():
		return fmt.Errorf("Profile already contains a provider named %s.", to)
	}
	return r.rekey(ctx, cfg, instance, to, nil)
}

// rekey moves a provider to key to in place, updating its title and notifying followers.
func (r *Registry) rekey(ctx context.Context, cfg *config.Config, instance Instance, to string, title *string) error {
	all := providers(cfg)
	if title != nil {
		// Verify title lock before moving the provider.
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

// retitle updates or clears a provider or account title.
func retitle(fields config.View, title string) error {
	if held, _ := fields.Stored(providerconfig.Title).(string); held == title {
		return nil
	}
	if title == "" {
		return takeOut(fields, providerconfig.Title)
	}
	return fields.Set(providerconfig.Title, title)
}

// writable returns the first config lock error among keys, or nil.
func writable(cfg *config.Config, keys ...string) error {
	for _, key := range keys {
		if locked := cfg.Lock(key); locked != nil {
			return locked
		}
	}
	return nil
}

// MoveAccount reorders an account to zero-based index place and rewrites account priorities.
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

// rewrite atomically updates a provider's stored map and marks removed keys as null under Remote Config.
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

// takenOut returns dotted keys that were present in before but removed or set to nil in after.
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

// table returns or creates a nested map at name in kept.
func table(kept map[string]any, name string) map[string]any {
	inner, ok := kept[name].(map[string]any)
	if !ok {
		inner = map[string]any{}
		kept[name] = inner
	}
	return inner
}

// clone deep-copies decoded config maps and slices.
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

// unignore removes source from the provider's ignored credentials list.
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

// texts converts a config slice value into a string slice.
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

// noProvider returns a not-found error for provider id.
func noProvider(id string) error {
	return fmt.Errorf("Profile has no provider named %s.", id)
}

// AccountFields returns the account setting definitions for s.
func (s Spec) AccountFields() []config.Setting {
	if s.Account != nil {
		return s.Account
	}
	return []config.Setting{providerconfig.APIKey()}
}

// Keyed reports whether accounts using this spec store an API key.
func (s Spec) Keyed() bool {
	return slices.ContainsFunc(s.AccountFields(), func(field config.Setting) bool { return field.Key == providerconfig.APIKeyField })
}

// Kept holds lightweight stored metadata for a provider without triggering dynamic section resolution.
type Kept struct {
	ID, Kind, Label, Model string
	Spec                   Spec
}

// Kept returns stored provider metadata sorted by display label.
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

// sections registers dynamic config sections for providers and their accounts using only stored values.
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

// shown returns the display label for a provider, falling back to a numbered kind label.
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

// Own reports whether the provider uses a user-configured server address.
func (s Spec) Own() bool {
	return s.Local || s.BaseURL == ""
}

// titled builds dynamic config options for accounts in priority order.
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

// tried sorts account names by priority.
func tried(accounts config.View, names []string) []string {
	place := func(name string) int {
		n, _ := config.Whole(accounts.View(name).Stored(providerconfig.Priority))
		return n
	}
	sorted := slices.Clone(names)
	slices.SortStableFunc(sorted, func(a, b string) int { return cmp.Compare(place(a), place(b)) })
	return sorted
}

// noAccount returns a not-found error for an unknown account.
func noAccount(instance Instance, id, name string) error {
	return fmt.Errorf("%s has no account named %s.", cmp.Or(instance.Label(), id), name)
}

// Clock formats a timestamp as HH:MM if today, otherwise "Jan 2 at 15:04".
func Clock(at time.Time) string {
	local, now := at.Local(), time.Now()
	if local.Year() == now.Year() && local.YearDay() == now.YearDay() {
		return local.Format("15:04")
	}
	return local.Format("Jan 2") + " at " + local.Format("15:04")
}
