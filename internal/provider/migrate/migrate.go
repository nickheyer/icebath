package migrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/config/credential"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// landers imports providers and credentials from external agent configurations.
type landers struct {
	providers   *provider.Registry
	credentials *credentials.Registry
}

// Register adds the provider migration lander for external agent configurations.
// Keys are written to the profile .env file (never config.yaml), and external sign-ins are retained only if present locally.
func Register(host *migrate.Migrate, providers *provider.Registry, creds *credentials.Registry) {
	l := landers{providers: providers, credentials: creds}
	host.Register(migrate.Landers{{Kind: migrate.Provider{}.Kind(), Plan: l.plan, Land: l.land, Undo: l.undo}})
}

// kind matches an imported provider to a registered Spec by hostname, provider name, or env var, falling back to a custom endpoint spec.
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
		// Exact provider name takes precedence over shared env var matches.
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
		return provider.Spec{}, "Cannot identify provider: it has neither an address nor a known kind."
	}
	for _, spec := range specs {
		if spec.BaseURL == "" && spec.ProcessCommand == "" && spec.Mode != provider.ModeACP {
			return spec, ""
		}
	}
	return provider.Spec{}, "This build has no provider kind supporting a custom address."
}

// moved returns the address a provider of spec keeps to serve address: address itself for a kind that takes any address, and for a
// fixed-address kind an address it owns on a host other than its default address's, such as a regional host or another of the vendor's
// services, which the default address does not reach. It is empty when the kind's default address serves address.
func moved(spec provider.Spec, address string) string {
	address = strings.TrimRight(strings.TrimSpace(address), "/")
	switch {
	case spec.Own():
		return address
	case address == "" || !spec.Owns(address) || httpx.BaseHost(address) == httpx.BaseHost(spec.BaseURL):
		return ""
	case !strings.Contains(address, "://"):
		return "https://" + address
	}
	return address
}

// held finds an existing profile provider of spec serving v's address, including disabled providers. A provider of a kind that takes any
// address serves the same address, and a provider of a fixed-address kind serves v when both keep the same address or both use the kind's
// default address. An import without an address is served by any provider of its kind.
func (l landers) held(cfg *config.Config, spec provider.Spec, v migrate.Provider) (provider.Instance, bool) {
	at := moved(spec, v.Address)
	for _, instance := range l.providers.Every(cfg) {
		if instance.Spec.Name == spec.Name && (strings.TrimSpace(v.Address) == "" || moved(spec, instance.Spec.BaseURL) == at) {
			return instance, true
		}
	}
	return provider.Instance{}, false
}

// keyVariable picks the env var name for an imported provider key: the kind's own variable for a provider at the kind's default address,
// otherwise the source's variable or one named after the provider.
func keyVariable(spec provider.Spec, v migrate.Provider, id string) string {
	if names := spec.KeyEnvNames(); len(names) > 0 && moved(spec, v.Address) == "" && !spec.Own() {
		return names[0]
	}
	if v.Variable != "" && config.EnvName(v.Variable) {
		return v.Variable
	}
	return strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(id)) + "_API_KEY"
}

// uses reports whether instance already authenticates with the same key or external sign-in as v.
func (l landers) uses(cfg *config.Config, instance provider.Instance, v migrate.Provider) bool {
	if v.SignIn != "" {
		return slices.ContainsFunc(instance.Accounts, func(name string) bool {
			return strings.EqualFold(instance.AccountFields(name).GetString(providerconfig.Program), v.SignIn)
		})
	}
	if v.Key == "" {
		// Setup references an env var, so the kind or an account must read that variable.
		if v.Variable == "" || slices.Contains(instance.Spec.KeyEnvNames(), v.Variable) {
			return true
		}
		return slices.ContainsFunc(instance.Accounts, func(name string) bool {
			return instance.AccountFields(name).GetString(providerconfig.KeyEnv) == v.Variable
		})
	}
	// Sanitized stored keys remain equivalent to the original key.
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

// signs returns a short description of how the imported provider authenticates.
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
		does := "Adds provider " + strs.Filled(v.Title, label)
		if v.Key != "" || v.SignIn != "" || v.Variable != "" {
			does += ", authenticating with " + signs(v)
		}
		return migrate.Fit{State: migrate.Fresh, Does: does, To: "Providers › " + label}
	}
	fit := migrate.Fit{To: "Providers › " + instance.Label(), Digest: migrate.Digest(instance.Accounts), Note: turnedOff(instance)}
	if l.uses(cfg, instance, v) {
		fit.State, fit.Does = migrate.Same, instance.Label()+" already authenticates this way"
		return fit
	}
	fit.State, fit.Held = migrate.Differs, instance.Label()+" uses a different key or sign-in"
	fit.Does = "Adds another " + instance.Label() + " account authenticating with " + signs(v)
	fit.Settles = []migrate.Settle{migrate.Merge}
	return fit
}

// mode maps an external API identifier to an icebath APIMode.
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

// rollback removes a newly added provider or account if post-landing validation fails.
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
		id, title, address := "", "", moved(spec, v.Address)
		switch {
		case spec.Own():
			id, title, address = migrate.Slug(v.Name, ""), v.Title, v.Address
		case address != "":
			// A provider kept at another of the kind's addresses takes the imported provider's name, which tells it apart from the kind's
			// provider at its default address.
			title = strs.Filled(v.Title, v.Name)
		}
		taken := func(key string) bool { return cfg.View(providerconfig.Key).View(key).Exists() }
		if id != "" && taken(id) {
			// Another provider already holds the imported provider's name, so the import takes the next free one after it.
			id = providerconfig.KeyOf(id, spec.Name, taken)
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
		// Preserve the key header that worked in the source setup.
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
		// Sanitize and store the key in .env regardless of variable name.
		key, warning := credential.EnvValue(variable, v.Key, true)
		if held := cfg.Dotenv()[variable]; held != "" && held != key {
			// Use a separate variable name when the kind's default variable already stores another key.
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
		// Link the account to the source environment variable.
		fields[providerconfig.KeyEnv] = v.Variable
	}
	if len(fields) > 0 {
		name, err := l.providers.Connect(cfg, instance.ID, "", strs.Filled(v.Title, v.Name), "", fields)
		if err != nil {
			return landed, err
		}
		landed.Parts = append(landed.Parts, "account:"+name)
		if v.SignIn != "" {
			// Remove the account if its external sign-in is missing on this machine.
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
		// Either another item in the import added the provider, or no credentials were present.
		landed.Said = instance.Label() + " already exists and was not changed."
	case landed.Did == migrate.Added:
		landed.Said = fmt.Sprintf("Added provider %s, authenticating with %s.", instance.Label(), signs(v))
	default:
		landed.Said = fmt.Sprintf("Added another %s account authenticating with %s.", instance.Label(), signs(v))
	}
	if off := turnedOff(instance); off != "" {
		landed.Said += " " + off
	}
	return landed, nil
}

// turnedOff returns a note if instance is disabled.
func turnedOff(instance provider.Instance) string {
	if !instance.Disabled {
		return ""
	}
	return instance.Label() + " is disabled. Enable it in /providers before use."
}

// undo reverts an imported provider or account unless accounts changed since the import.
func (l landers) undo(ctx context.Context, cfg *config.Config, landed migrate.Landed, _ migrate.Earlier) (string, error) {
	if landed.Did != migrate.Added && len(landed.Parts) == 0 {
		return "The import did not modify provider " + landed.Name + ".", nil
	}
	instance, ok := l.providers.Instance(cfg, landed.Name)
	if !ok {
		return "Provider " + landed.Name + " was already removed.", nil
	}
	if migrate.Digest(instance.Accounts) != landed.Digest {
		return "Accounts for " + instance.Label() + " changed after the import, so it was left unchanged.", nil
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
		return "Removed provider " + instance.Label() + ".", nil
	}
	return "Removed the imported account from " + instance.Label() + ".", nil
}
