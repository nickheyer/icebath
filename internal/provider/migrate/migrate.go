package migrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type landers struct {
	providers   *provider.Registry
	credentials *credentials.Registry
}

// Providers another agent's setup used: the kind each is, added to the profile when it has none of it, and the key or the sign-in of
// another program each account uses, the key kept in the profile's .env and never in a settings file, a sign-in kept only once it is
// found on this computer
func Register(host *migrate.Migrate, providers *provider.Registry, creds *credentials.Registry) {
	l := landers{providers: providers, credentials: creds}
	host.Register(migrate.Landers{{Kind: migrate.Provider{}.Kind(), Plan: l.plan, Land: l.land, Undo: l.undo}})
}

// Tells which kind a provider of the setup is: the one whose hosts its address is on, otherwise for one with no address the kind of its
// name, otherwise the one that reads its key from the variable it names, otherwise the one of its name. For an address no kind is on, the
// kind of an endpoint of one's own. Why for none
func (l landers) kind(v migrate.Provider) (provider.Spec, string) {
	host := provider.Hostname(v.Address)
	specs := slices.DeleteFunc(l.providers.Specs(), func(s provider.Spec) bool { return s.Hidden })
	if host != "" {
		for _, spec := range specs {
			if slices.Contains(spec.Hostnames, host) || spec.BaseURL != "" && provider.Hostname(spec.BaseURL) == host {
				return spec, ""
			}
		}
	}
	if host == "" {
		// A kind named outright wins over the kinds that read the same variable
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

// The provider of the profile it is: one of its kind at the same address, the first of a kind with an address of its own being none
func (l landers) held(cfg *config.Config, spec provider.Spec, v migrate.Provider) (provider.Instance, bool) {
	for _, instance := range l.providers.Instances(cfg) {
		if instance.Spec.Name != spec.Name {
			continue
		}
		if !spec.Own() || v.Address == "" || strings.TrimRight(instance.Spec.BaseURL, "/") == strings.TrimRight(v.Address, "/") {
			return instance, true
		}
	}
	return provider.Instance{}, false
}

// Variable the key of the provider is kept in: the one its kind reads, otherwise the one the source named, otherwise one made of its name
func keyVariable(spec provider.Spec, v migrate.Provider, id string) string {
	if names := spec.KeyEnvNames(); len(names) > 0 && !spec.Own() {
		return names[0]
	}
	if v.Variable != "" && config.EnvName(v.Variable) {
		return v.Variable
	}
	return strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(id)) + "_API_KEY"
}

// Whether the provider uses the key or the sign-in the thing carries already: an account that reads the variable holding that key, or
// one that uses that program's sign-in
func (l landers) uses(cfg *config.Config, instance provider.Instance, v migrate.Provider) bool {
	if v.SignIn != "" {
		return slices.ContainsFunc(instance.Accounts, func(name string) bool {
			return strings.EqualFold(instance.AccountFields(name).GetString(providerconfig.Program), v.SignIn)
		})
	}
	if v.Key == "" {
		// A key read from a variable of the environment: the kind reads it, or an account does
		if v.Variable == "" || slices.Contains(instance.Spec.KeyEnvNames(), v.Variable) {
			return true
		}
		return slices.ContainsFunc(instance.Accounts, func(name string) bool {
			return instance.AccountFields(name).GetString(providerconfig.KeyEnv) == v.Variable
		})
	}
	for _, name := range instance.Spec.KeyEnvNames() {
		if cfg.Getenv(name) == v.Key {
			return true
		}
	}
	return slices.ContainsFunc(instance.Accounts, func(name string) bool {
		fields := instance.AccountFields(name)
		if variable := fields.GetString(providerconfig.KeyEnv); variable != "" && cfg.Getenv(variable) == v.Key {
			return true
		}
		return fields.GetString(providerconfig.APIKeyField) == v.Key
	})
}

// How the provider signs in, a phrase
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
	fit := migrate.Fit{To: "Providers › " + instance.Label(), Digest: migrate.Digest(instance.Accounts)}
	if l.uses(cfg, instance, v) {
		fit.State, fit.Does = migrate.Same, instance.Label()+" signs in so already"
		return fit
	}
	fit.State, fit.Held = migrate.Differs, instance.Label()+" signs in with another key or sign-in"
	fit.Does = "Adds another " + instance.Label() + " account that signs in with " + signs(v)
	fit.Settles = []migrate.Settle{migrate.Merge}
	return fit
}

// API mode of the API the source names, empty to leave it to the kind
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

// Takes back what landing did before it failed: the provider it added, otherwise the account it added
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
		if held := cfg.Dotenv()[variable]; held != "" && held != v.Key {
			// Another key is in the variable the kind reads: this one is kept under a name of its own beside it
			variable = keyVariable(provider.Spec{}, migrate.Provider{}, instance.ID+"-"+migrate.Slug(v.Name, "imported"))
		}
		if err := cfg.SaveEnv(variable, v.Key); err != nil {
			return landed, err
		}
		if err := (credentials.Lifecycle{Providers: l.providers, Credentials: l.credentials}).Saved(cfg, variable, "", v.Key); err != nil {
			return landed, err
		}
		landed.Parts = append(landed.Parts, "env:"+variable)
		if !slices.Contains(instance.Spec.KeyEnvNames(), variable) {
			fields[providerconfig.KeyEnv] = variable
		}
	case v.Variable != "" && config.EnvName(v.Variable) && !slices.Contains(instance.Spec.KeyEnvNames(), v.Variable):
		// The program read the key from a variable of the environment: the account reads it from there too
		fields[providerconfig.KeyEnv] = v.Variable
	}
	if len(fields) > 0 {
		name, err := l.providers.Connect(cfg, instance.ID, "", strs.Filled(v.Title, v.Name), "", fields)
		if err != nil {
			return landed, err
		}
		landed.Parts = append(landed.Parts, "account:"+name)
		if v.SignIn != "" {
			// The sign-in of another program is read where it keeps it: an account that would use one not found is not kept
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
		// Another thing of the same import added it a moment ago, or it was there with nothing to sign in with
		landed.Said = instance.Label() + " already exists and was not changed."
	case landed.Did == migrate.Added:
		landed.Said = fmt.Sprintf("Added the provider %s, signing in with %s.", instance.Label(), signs(v))
	default:
		landed.Said = fmt.Sprintf("Added another %s account that signs in with %s.", instance.Label(), signs(v))
	}
	return landed, nil
}

// Removes a provider the import added, or the account and the key it added to one, unless it changed since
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
