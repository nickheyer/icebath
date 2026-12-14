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

// sessionValues snapshots the session-scoped settings keys for a new session, resolving its initial provider, default model, and account choices.
func (a *Agent) sessionValues(settings *config.Config) (map[string]any, string) {
	values := map[string]any{}
	for _, key := range agentconfig.SessionKeys() {
		values[key] = fixedValue(settings, key)
	}
	// Snapshot mixture presets so later profile edits affect only new sessions.
	values[agentconfig.MixturePresets] = fixedValue(settings, agentconfig.MixturePresets)
	values[agentconfig.MixtureDefault] = fixedValue(settings, agentconfig.MixtureDefault)
	named, model, said, err := a.firstProvider(settings)
	if err != nil || named == "" {
		delete(values, agentconfig.Provider)
		delete(values, agentconfig.Model)
		return values, ""
	}
	// Resolve model aliases to their target model and provider so later alias edits affect only new sessions.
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
		// This preserves the provider's default model string verbatim, including ${VAR} references.
		values[agentconfig.Model] = model
		if instance, ok := a.providers.Instance(settings, named); ok {
			values[agentconfig.Model] = instance.Model.Put(model)
		}
	}
	values[accountKey(named)] = fixedValue(settings, accountKey(named))
	values[exhaustedKey(named)] = fixedValue(settings, exhaustedKey(named))
	return values, said
}

// fixedValue returns the explicitly configured value for key, or an empty string if unset so profile changes do not bleed through.
func fixedValue(settings *config.Config, key string) any {
	if value := settings.Written(key); value != nil {
		return value
	}
	return ""
}

// blank reports whether a setting value is nil, empty text, or an empty collection.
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

// fix writes the initial base settings for an unsettled session (or resolves a missing provider) and returns the updated session.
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

// fixLate resolves and saves the initial provider for a settled session without an available provider.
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
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not save detected session provider")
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

// fixing computes the base settings to persist for an unsettled session, or the provider/model/account keys if a provider was missing.
func (a *Agent) fixing(profile string, overrides *sessions.Overrides) (map[string]any, string) {
	if overrides.Settled() && overrides.Based(agentconfig.Provider) {
		return nil, ""
	}
	// Layer session overrides over profile settings so a chosen provider without a model uses that provider's default.
	base, said := a.sessionValues(a.config.In(profile).With(overrides.Layer()))
	named, found := base[agentconfig.Provider].(string)
	if overrides.Settled() {
		if !found {
			return nil, ""
		}
		base = map[string]any{agentconfig.Provider: named, agentconfig.Model: base[agentconfig.Model], accountKey(named): base[accountKey(named)],
			exhaustedKey(named): base[exhaustedKey(named)]}
	}
	// Surface any adoption notice recorded before a session existed.
	if found {
		a.mu.Lock()
		if a.life != nil {
			if said == "" {
				said = a.life.adopted[profile]
			}
			delete(a.life.adopted, profile)
		}
		a.mu.Unlock()
	}
	return base, said
}

// profileSettings returns the profile config for refixing, stripping profile files when the session is bare.
func (a *Agent) profileSettings(profile string, overrides *sessions.Overrides) *config.Config {
	settings := a.config.In(profile)
	if overrides.Bared() {
		return settings.With(&config.Layer{Bare: true})
	}
	return settings
}

// refixed recomputes base values from profile settings for session-scoped keys after clearing their session overrides.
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
		// Clear missing providers so the next turn re-resolves them once available.
		base[key] = value
		if !ok {
			base[key] = nil
		}
	}
	// Re-snapshotting the provider also refreshes its default model, and re-snapshotting the active mixture refreshes presets.
	if _, provider := base[agentconfig.Provider]; provider {
		base[agentconfig.Model] = fresh[agentconfig.Model]
	}
	if _, mixture := base[agentconfig.MixtureActive]; mixture {
		base[agentconfig.MixturePresets], base[agentconfig.MixtureDefault] = fresh[agentconfig.MixturePresets], fresh[agentconfig.MixtureDefault]
	}
	return base, said
}

// retakeMixtures updates the session's base mixture presets to match the profile's current definitions.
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

// isAccountKey reports whether key is a provider account or exhaustion-handling setting.
func isAccountKey(key string) bool {
	return strings.HasPrefix(key, providerconfig.Key+".") && (strings.HasSuffix(key, "."+providerconfig.Account) ||
		strings.HasSuffix(key, "."+providerconfig.OnExhausted))
}
