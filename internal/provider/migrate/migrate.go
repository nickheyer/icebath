package migrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/config/credential"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// landers lands the providers from another agent's setup through the provider and credential registries
type landers struct {
	providers   *provider.Registry
	credentials *credentials.Registry
}

// Register adds the lander for the providers that another agent's setup used. A provider joins the profile with its kind when the profile
// has no provider with that kind, and each account brings its key or another program's sign-in. A key goes to the profile .env file and
// never into a settings file, and an account with another program's sign-in stays only when that sign-in is on this computer
func Register(host *migrate.Migrate, providers *provider.Registry, creds *credentials.Registry) {
	l := landers{providers: providers, credentials: creds}
	host.Register(migrate.Landers{{Kind: migrate.Provider{}.Kind(), Plan: l.plan, Land: l.land, Undo: l.undo}})
}

// kind returns the provider kind for a provider from another agent's setup, or an empty kind and the reason when no kind fits. The first
// choice is a kind that claims the address host, with that host or a parent domain in Hostnames, with Claims, or with that host in its
// base URL. For a provider without an address, the kind with the provider name comes next. Then comes the kind that reads its key from the
// variable that the setup gives, then the kind with the provider name when the provider has no address or the kind takes an address from
// the user. An address that no kind claims gets the first kind for an endpoint that the user runs. The hosts come from httpx.BaseHost, so
// a bare host[:port][/path] address counts
func (l landers) kind(v migrate.Provider) (provider.Spec, string) {
	host := httpx.BaseHost(v.Address)
	specs := slices.DeleteFunc(l.providers.Specs(), func(s provider.Spec) bool { return s.Hidden })
	if host != "" {
		claims := func(claimed string) bool { return httpx.BaseHostMatches(v.Address, claimed) }
		for _, spec := range specs {
			if slices.ContainsFunc(spec.Hostnames, claims) || spec.Claims != nil && spec.Claims(v.Address) ||
				spec.BaseURL != "" && httpx.BaseHost(spec.BaseURL) == host {
				return spec, ""
			}
		}
	}
	if host == "" {
		// A kind with the provider name wins over the kinds that read the same variable
		if spec, ok := l.providers.Spec(v.Name); ok && !spec.Hidden {
			return spec, ""
		}
	}
	if v.Variable != "" {
		for _, spec := range specs {
			if slices.Contains(spec.KeyEnvNames(), v.Variable) {
				return spec, ""
			}
		}
	}
	if spec, ok := l.providers.Spec(v.Name); ok && !spec.Hidden && (host == "" || spec.Own()) {
		return spec, ""
	}
	if host == "" {
		return provider.Spec{}, "icebath can't identify the provider: it has neither an address nor a known kind."
	}
	for _, spec := range specs {
		if spec.BaseURL == "" && spec.ProcessCommand == "" && spec.Mode != provider.ModeACP {
			return spec, ""
		}
	}
	return provider.Spec{}, "This build has no provider kind with a custom address."
}

// held returns the profile provider that matches the setup provider, one turned off among them: a provider with the same kind at the same
// address, or the first provider with the kind when the kind has a fixed address or the setup provider has no address
func (l landers) held(cfg *config.Config, spec provider.Spec, v migrate.Provider) (provider.Instance, bool) {
	for _, instance := range l.providers.Every(cfg) {
		if instance.Spec.Name != spec.Name {
			continue
		}
		if !spec.Own() || v.Address == "" || strings.TrimRight(instance.Spec.BaseURL, "/") == strings.TrimRight(v.Address, "/") {
			return instance, true
		}
	}
	return provider.Instance{}, false
}

// keyVariable returns the variable for the provider key: the first variable that the kind reads when the kind has a fixed address,
// otherwise the variable that the setup gave when it is a valid variable name, otherwise a variable made from the provider id
func keyVariable(spec provider.Spec, v migrate.Provider, id string) string {
	if names := spec.KeyEnvNames(); len(names) > 0 && !spec.Own() {
		return names[0]
	}
	if v.Variable != "" && config.EnvName(v.Variable) {
		return v.Variable
	}
	return strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(id)) + "_API_KEY"
}

// uses reports whether the profile provider already signs in with the key or the sign-in from the setup: through a variable that the kind
// or an account reads, through a stored account key, or through an account with that program's sign-in
func (l landers) uses(cfg *config.Config, instance provider.Instance, v migrate.Provider) bool {
	if v.SignIn != "" {
		return slices.ContainsFunc(instance.Accounts, func(name string) bool {
			return strings.EqualFold(instance.AccountFields(name).GetString(providerconfig.Program), v.SignIn)
		})
	}
	if v.Key == "" {
		// The setup reads the key from an environment variable, so the kind or an account must read that variable
		if v.Variable == "" || slices.Contains(instance.Spec.KeyEnvNames(), v.Variable) {
			return true
		}
		return slices.ContainsFunc(instance.Accounts, func(name string) bool {
			return instance.AccountFields(name).GetString(providerconfig.KeyEnv) == v.Variable
		})
	}
	// A key kept as a credential has lost the characters a key can't have, and is still the same key
	same := func(name, held string) bool {
		key, _ := credential.EnvValue(name, v.Key, true)
		return held != "" && (held == v.Key || held == key)
	}
	for _, name := range instance.Spec.KeyEnvNames() {
		if same(name, cfg.Getenv(name)) {
			return true
		}
	}
	return slices.ContainsFunc(instance.Accounts, func(name string) bool {
		fields := instance.AccountFields(name)
		if variable := fields.GetString(providerconfig.KeyEnv); variable != "" && same(variable, cfg.Getenv(variable)) {
			return true
		}
		return same(providerconfig.APIKeyField, fields.GetString(providerconfig.APIKeyField))
	})
}

// signs returns a phrase that describes how the provider signs in
func signs(v migrate.Provider) string {
	switch {
	case v.SignIn != "":
		return "the " + v.SignIn + " sign-in"
	case v.Key != "":
		return "the key " + redact.Short(v.Key)
	case v.Variable != "":
		return "the key in " + v.Variable
	}
	return "no key"
}

func (l landers) plan(_ context.Context, cfg *config.Config, thing migrate.Thing) migrate.Fit {
	v, _ := thing.Value.(migrate.Provider)
	spec, why := l.kind(v)
	if why != "" {
		return migrate.Fit{State: migrate.Refused, Why: why}
	}
	label := strs.Filled(spec.DisplayName, spec.Name)
	instance, ok := l.held(cfg, spec, v)
	if !ok {
		does := "Adds the provider " + strs.Filled(v.Title, label)
		if v.Key != "" || v.SignIn != "" || v.Variable != "" {
			does += ", signing in with " + signs(v)
		}
		return migrate.Fit{State: migrate.Fresh, Does: does, To: "Providers › " + label}
	}
	fit := migrate.Fit{To: "Providers › " + instance.Label(), Digest: migrate.Digest(instance.Accounts), Note: turnedOff(instance)}
	if l.uses(cfg, instance, v) {
		fit.State, fit.Does = migrate.Same, instance.Label()+" already signs in this way"
		return fit
	}
	fit.State, fit.Held = migrate.Differs, instance.Label()+" signs in with another key or sign-in"
	fit.Does = "Adds another " + instance.Label() + " account that signs in with " + signs(v)
	fit.Settles = []migrate.Settle{migrate.Merge}
	return fit
}

// mode returns the request format for the API that the setup gives, or an empty mode that leaves the format to the kind
func mode(api string) provider.APIMode {
	switch strings.ToLower(api) {
	case "openai", "chat", "chat_completions", "openai-completions", "completions":
		return provider.ModeChatCompletions
	case "responses", "openai-responses":
		return provider.ModeCodexResponses
	case "anthropic", "anthropic-messages", "messages":
		return provider.ModeAnthropicMessages
	case "gemini", "google-generative-ai":
		return provider.ModeGeminiNative
	}
	return ""
}

// rollback undoes a landing that failed: it removes the provider that the landing added, otherwise the account that the landing added
func (l landers) rollback(ctx context.Context, cfg *config.Config, landed migrate.Landed) {
	if landed.Did == migrate.Added {
		l.providers.Remove(ctx, cfg, landed.Name)
		return
	}
	for _, part := range landed.Parts {
		if name, ok := strings.CutPrefix(part, "account:"); ok {
			l.providers.RemoveAccount(ctx, cfg, landed.Name, name)
		}
	}
}

func (l landers) land(ctx context.Context, cfg *config.Config, thing migrate.Thing, _ migrate.Settle) (migrate.Landed, error) {
	v, _ := thing.Value.(migrate.Provider)
	spec, why := l.kind(v)
	if why != "" {
		return migrate.Landed{}, errors.New(why)
	}
	instance, held := l.held(cfg, spec, v)
	landed := migrate.Landed{Did: migrate.Merged}
	if !held {
		id, title, address := "", "", ""
		if spec.Own() {
			id, title, address = migrate.Slug(v.Name, ""), v.Title, v.Address
		}
		added, err := l.providers.Add(cfg, spec.Name, id, title, address)
		if err != nil {
			return migrate.Landed{}, err
		}
		instance, landed.Did = added, migrate.Added
		base := providerconfig.Key + "." + instance.ID + "."
		if m := mode(v.API); m != "" && spec.Own() {
			if err := cfg.Change(base+providerconfig.APIMode, string(m)); err != nil {
				return migrate.Landed{}, err
			}
		}
		// The key goes in the header the program sent it in, which worked there
		if header := provider.KeyHeader(v.KeyHeader); header.Known() && header != instance.Spec.KeyHeader {
			if err := cfg.Change(base+providerconfig.KeyHeader, v.KeyHeader); err != nil {
				return migrate.Landed{}, err
			}
		}
		if len(v.Models) > 0 {
			if err := cfg.Change(base+providerconfig.Models, v.Models); err != nil {
				return migrate.Landed{}, err
			}
		}
	}
	landed.Name = instance.ID
	fields := map[string]any{}
	switch {
	case v.SignIn != "":
		fields[providerconfig.Program] = v.SignIn
	case v.Key != "":
		variable := keyVariable(spec, v, instance.ID)
		// The key is a credential whatever its variable is named, so the .env keeps it as one
		key, warning := credential.EnvValue(variable, v.Key, true)
		if held := cfg.Dotenv()[variable]; held != "" && held != key {
			// Another key is in the variable that the kind reads, so this key goes to a separate variable beside that variable
			variable = keyVariable(provider.Spec{}, migrate.Provider{}, instance.ID+"-"+migrate.Slug(v.Name, "imported"))
			key, warning = credential.EnvValue(variable, v.Key, true)
		}
		if err := credential.EnvRefusal(variable, v.Key, true, cfg.Dotenv()[variable], cfg.Getenv(variable)); err != nil {
			return landed, err
		}
		if warning != "" {
			log.Warn().Msg(strings.TrimSpace(warning))
		}
		if err := cfg.SaveEnv(variable, key); err != nil {
			return landed, err
		}
		if err := (credentials.Lifecycle{Providers: l.providers, Credentials: l.credentials}).Saved(cfg, variable, "", key); err != nil {
			return landed, err
		}
		landed.Parts = append(landed.Parts, "env:"+variable)
		if !slices.Contains(instance.Spec.KeyEnvNames(), variable) {
			fields[providerconfig.KeyEnv] = variable
		}
	case v.Variable != "" && config.EnvName(v.Variable) && !slices.Contains(instance.Spec.KeyEnvNames(), v.Variable):
		// The program read the key from an environment variable, so the account reads the key from that variable too
		fields[providerconfig.KeyEnv] = v.Variable
	}
	if len(fields) > 0 {
		name, err := l.providers.Connect(cfg, instance.ID, "", strs.Filled(v.Title, v.Name), "", fields)
		if err != nil {
			return landed, err
		}
		landed.Parts = append(landed.Parts, "account:"+name)
		if v.SignIn != "" {
			// The account reads another program's sign-in where that program keeps it, so an account with a missing sign-in goes away
			if current, ok := l.providers.Instance(cfg, instance.ID); ok {
				if missing := l.credentials.Missing(credentials.Of(current, name)); missing != "" {
					l.rollback(ctx, cfg, landed)
					return migrate.Landed{}, errors.New(missing)
				}
			}
		}
	}
	if current, ok := l.providers.Instance(cfg, instance.ID); ok {
		landed.Digest = migrate.Digest(current.Accounts)
	}
	switch {
	case held && len(landed.Parts) == 0:
		// Another item in the same import added the provider a moment ago, or the provider existed without a key or a sign-in
		landed.Said = instance.Label() + " already exists and was not changed."
	case landed.Did == migrate.Added:
		landed.Said = fmt.Sprintf("Added the provider %s, signing in with %s.", instance.Label(), signs(v))
	default:
		landed.Said = fmt.Sprintf("Added another %s account that signs in with %s.", instance.Label(), signs(v))
	}
	if off := turnedOff(instance); off != "" {
		landed.Said += " " + off
	}
	return landed, nil
}

// turnedOff says that the profile provider is turned off, so nothing the import brings to it is used until it is turned on. Empty for a
// provider that is on
func turnedOff(instance provider.Instance) string {
	if !instance.Disabled {
		return ""
	}
	return instance.Label() + " is turned off, so it is used only once it is turned on in /providers."
}

// undo removes a provider that the import added, or the account and the key that the import added to an existing provider, unless the
// provider accounts changed after the import
func (l landers) undo(ctx context.Context, cfg *config.Config, landed migrate.Landed, _ migrate.Earlier) (string, error) {
	if landed.Did != migrate.Added && len(landed.Parts) == 0 {
		return "The import did not change the provider " + landed.Name + ".", nil
	}
	instance, ok := l.providers.Instance(cfg, landed.Name)
	if !ok {
		return "The provider " + landed.Name + " was gone already.", nil
	}
	if migrate.Digest(instance.Accounts) != landed.Digest {
		return "The " + instance.Label() + " accounts changed after the import, so it was left alone.", nil
	}
	if landed.Did == migrate.Added {
		if _, err := l.providers.Remove(ctx, cfg, landed.Name); err != nil {
			return "", err
		}
	} else {
		for _, part := range landed.Parts {
			if name, ok := strings.CutPrefix(part, "account:"); ok {
				if _, err := l.providers.RemoveAccount(ctx, cfg, landed.Name, name); err != nil {
					return "", err
				}
			}
		}
	}
	for _, part := range landed.Parts {
		if variable, ok := strings.CutPrefix(part, "env:"); ok {
			old := cfg.Dotenv()[variable]
			if _, err := cfg.RemoveEnv(variable); err != nil {
				return "", err
			}
			if _, err := (credentials.Lifecycle{Providers: l.providers, Credentials: l.credentials}).Removed(cfg, variable, old); err != nil {
				return "", err
			}
		}
	}
	if landed.Did == migrate.Added {
		return "Removed the provider " + instance.Label() + ".", nil
	}
	return "Removed the account the import added to " + instance.Label() + ".", nil
}
