package server

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// sessionValues returns the values a session saves as its own from the given settings, for a session about to run on them permanently.
// Every key keeps its written value, and an empty key stays empty so a later profile value never shows through. An empty Provider
// resolves to the first provider with credentials, and that search never runs again. The provider's default model from its settings fills
// an unset model, and the provider's account choice comes with its behavior when an account runs out. While no provider can be found,
// the provider, model and account choice are left out and fixed at the first turn that finds a provider. The second result is the
// sentence reporting that a provider found on this computer was added to the profile, or empty when no provider was added.
func (a *Agent) sessionValues(settings *config.Config) (map[string]any, string) {
	values := map[string]any{}
	for _, key := range agentconfig.SessionKeys() {
		values[key] = fixedValue(settings, key)
	}
	// The mixtures as the profile defines them go with the mixture fixed, so a later change of one reaches new sessions alone
	values[agentconfig.MixturePresets] = fixedValue(settings, agentconfig.MixturePresets)
	values[agentconfig.MixtureDefault] = fixedValue(settings, agentconfig.MixtureDefault)
	named, model, said, err := a.firstProvider(settings)
	if err != nil || named == "" {
		delete(values, agentconfig.Provider)
		delete(values, agentconfig.Model)
		return values, ""
	}
	// A model named by one of the profile's shortcuts is kept as the model and provider the shortcut names now, so a later change of the
	// shortcut reaches new sessions alone
	if written, _ := values[agentconfig.Model].(string); written != "" {
		if found, ok := lookupAlias(settings, written); ok {
			if !found.direct {
				values[agentconfig.Model] = cmp.Or(found.writtenModel, found.model)
			}
			named = cmp.Or(found.provider, named)
		}
	}
	values[agentconfig.Provider] = named
	if blank(values[agentconfig.Model]) && model != "" {
		// The provider's default model is kept as its settings write it, ${NAME} and all, as a model named in the settings is
		values[agentconfig.Model] = model
		if instance, ok := a.providers.Instance(settings, named); ok {
			values[agentconfig.Model] = instance.Model.Put(model)
		}
	}
	values[accountKey(named)] = fixedValue(settings, accountKey(named))
	values[exhaustedKey(named)] = fixedValue(settings, exhaustedKey(named))
	return values, said
}

// Value of a key as the settings write it, for a session to keep for good: an empty text for one they hold nothing for, so the key is
// decided by the session and not by what its profile takes later
func fixedValue(settings *config.Config, key string) any {
	if value := settings.Written(key); value != nil {
		return value
	}
	return ""
}

// Whether a value of the settings says nothing: none, empty text or an empty list
func blank(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(v) == ""
	case []string:
		return len(v) == 0
	case []any:
		return len(v) == 0
	case map[string]any:
		return len(v) == 0
	}
	return false
}

// Fixes the session's settings as it first runs: each key a session holds of its own, as its profile gives it now, kept in one change as
// the base under what was chosen for the session, and marked fixed, so the profile's later changes reach new sessions alone and a value
// chosen for the session stays tellable from one it started with. A session fixed while no provider could be found has its provider fixed
// once one is. The record as it stands after, nil when there was nothing to fix, and the sentence that says a provider was added to the
// profile, empty for none
func (a *Agent) fix(ctx context.Context, store sessions.Store, session *sessionsv1.Session) (*sessionsv1.Session, string, error) {
	base, said := a.fixing(session.GetProfile(), sessions.OverridesOf(session))
	if base == nil {
		return nil, "", nil
	}
	if _, err := store.Configure(ctx, session.GetId(), base, nil, true); err != nil {
		return nil, "", err
	}
	read, err := store.Get(ctx, session.GetId())
	if err != nil {
		return nil, "", err
	}
	return read, said, nil
}

// Fixes the provider of a session at its turn when it was fixed while no provider could be found, once one is, with its model and account
// choice. The run takes up what the store keeps. Called outside the run's lock
func (a *Agent) fixLate(ctx context.Context, r *run) {
	r.mu.Lock()
	overrides := r.overrides
	r.mu.Unlock()
	if !overrides.Settled() || overrides.Based(agentconfig.Provider) {
		return
	}
	base, said := a.fixing(r.profileName(), overrides)
	if base == nil {
		return
	}
	store, err := a.store()
	if err != nil {
		return
	}
	stored, err := store.Configure(ctx, r.sessionID(), base, nil, true)
	if err != nil {
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("The session's detected provider could not be saved")
		return
	}
	r.mu.Lock()
	r.overrides = stored
	r.mu.Unlock()
	if said != "" {
		a.tell(r, "✓ "+said)
	}
	a.changed(r)
}

// The base a session is fixed with now: every key a session holds of its own as its profile gives it, for one not fixed yet. Its provider,
// model and account choice alone, for one fixed while no provider could be found, once one is. nil for nothing to fix. With the sentence
// that says a provider was added to the profile, told in the session the provider is fixed for
func (a *Agent) fixing(profile string, overrides *sessions.Overrides) (map[string]any, string) {
	if overrides.Settled() && overrides.Based(agentconfig.Provider) {
		return nil, ""
	}
	// Read with what was chosen for the session over its profile's, so a provider chosen without a model takes that provider's default
	// model. A key chosen keeps its choice over the base, and takes the profile's value again once let go of
	base, said := a.sessionValues(a.config.In(profile).With(overrides.Layer()))
	named, found := base[agentconfig.Provider].(string)
	if overrides.Settled() {
		if !found {
			return nil, ""
		}
		base = map[string]any{agentconfig.Provider: named, agentconfig.Model: base[agentconfig.Model], accountKey(named): base[accountKey(named)],
			exhaustedKey(named): base[exhaustedKey(named)]}
	}
	// A provider added while a window without a session read what a new session takes is told in the session it is fixed for
	if found {
		a.mu.Lock()
		if said == "" {
			said = a.life.adopted[profile]
		}
		delete(a.life.adopted, profile)
		a.mu.Unlock()
	}
	return base, said
}

// Settings of the profile a session's base is taken from: the profile's own, or their defaults alone where the session leaves the profile's
// config files out
func (a *Agent) profileSettings(profile string, overrides *sessions.Overrides) *config.Config {
	settings := a.config.In(profile)
	if overrides.Bared() {
		return settings.With(&config.Layer{Bare: true})
	}
	return settings
}

// The base a session takes again for the keys of its own given, as new sessions of its profile take them now, for values chosen for the
// session that were let go of: what the session runs with from then on, kept for good as its profile's later changes are not. With the
// sentence that says a provider was added to the profile, empty for none
func (a *Agent) refixed(profile string, overrides *sessions.Overrides, dropped []string) (map[string]any, string) {
	var keys []string
	for _, key := range dropped {
		if slices.Contains(agentconfig.SessionKeys(), key) || isAccountKey(key) {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return nil, ""
	}
	settings := a.profileSettings(profile, overrides)
	fresh, said := a.sessionValues(settings)
	base := map[string]any{}
	for _, key := range keys {
		value, ok := fresh[key]
		if !ok && isAccountKey(key) {
			value, ok = fixedValue(settings, key), true
		}
		// A provider no longer found is fixed again at the next turn that finds one
		base[key] = value
		if !ok {
			base[key] = nil
		}
	}
	// The provider and its model go together, so a provider taken again takes its model with it. A mixture taken again takes the mixtures
	// as the profile defines them now
	if _, provider := base[agentconfig.Provider]; provider {
		base[agentconfig.Model] = fresh[agentconfig.Model]
	}
	if _, mixture := base[agentconfig.MixtureActive]; mixture {
		base[agentconfig.MixturePresets], base[agentconfig.MixtureDefault] = fresh[agentconfig.MixturePresets], fresh[agentconfig.MixtureDefault]
	}
	return base, said
}

// Takes the mixtures as the session's profile defines them now into the session's base, for a mixture the user picks for it, so the one
// picked runs as it is defined at the pick and a later change of it reaches new sessions alone
func (a *Agent) retakeMixtures(ctx context.Context, r *run) error {
	r.mu.Lock()
	overrides := r.overrides
	r.mu.Unlock()
	if !overrides.Settled() {
		return nil
	}
	settings := a.profileSettings(r.profileName(), overrides)
	store, err := a.store()
	if err != nil {
		return err
	}
	stored, err := store.Configure(ctx, r.sessionID(), map[string]any{agentconfig.MixturePresets: fixedValue(settings, agentconfig.MixturePresets),
		agentconfig.MixtureDefault: fixedValue(settings, agentconfig.MixtureDefault)}, nil, true)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.overrides = stored
	r.mu.Unlock()
	return nil
}

// Whether the key is the account choice of a provider, or what the provider does once an account runs out, which a session keeps of its
// own for the provider it runs on
func isAccountKey(key string) bool {
	return strings.HasPrefix(key, providerconfig.Key+".") && (strings.HasSuffix(key, "."+providerconfig.Account) ||
		strings.HasSuffix(key, "."+providerconfig.OnExhausted))
}
