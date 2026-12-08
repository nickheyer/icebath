package credentials

import (
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// First chooses which configured provider of the profile a new session uses when settings name none.
// It inspects only providers explicitly added to the profile, in the profile's own order, without preferring any vendor or silently
// adopting unadded providers.
func (r *Registry) First(cfg *config.Config, providers *provider.Registry, wires map[provider.APIMode]provider.Factory) (provider.Instance,
	string, error) {
	instances := providers.Instances(cfg)
	// The credential a provider sends requests with now, false while it is not ready or takes a key only the environment of this process holds
	ready := func(instance provider.Instance) (Credential, bool) {
		if instance.Spec.Local || instance.Spec.Auth == provider.AuthNone {
			return Credential{}, false
		}
		if wires != nil {
			if _, wired := wires[instance.Spec.Mode]; !wired {
				return Credential{}, false
			}
		}
		viewed, err := r.View(instance, "", "", wires)
		credential := viewed.Credential
		return credential, err == nil && (credential.APIKey != "" || credential.Sign != nil) && own(cfg, credential)
	}
	signedIn, found := provider.Instance{}, false
	for _, instance := range instances {
		if credential, ok := ready(instance); ok && (credential.Origin == Saved || credential.Origin == External) {
			signedIn, found = instance, true
			break
		}
	}
	for _, instance := range instances {
		spec := instance.Spec
		if spec.Auth != provider.AuthAPIKey || spec.AmbientCredentials || spec.Local {
			continue
		}
		variable := keyed(cfg, spec)
		if variable == "" {
			continue
		}
		if _, ok := ready(instance); !ok {
			continue
		}
		if found && signedIn.ID != instance.ID {
			log.Warn().Str("variable", variable).Str("provider", instance.ID).Str("signed_in", signedIn.ID).
				Msg("A key in the profile's environment selected the new session's provider over a signed-in provider")
		}
		return instance, "", nil
	}
	if found {
		return signedIn, "", nil
	}
	// Any ready configured provider (including local or custom endpoints) in profile order
	for _, instance := range instances {
		if _, ok := ready(instance); ok {
			return instance, "", nil
		}
	}
	for _, instance := range instances {
		if instance.Spec.Local || instance.Spec.Auth == provider.AuthNone {
			continue
		}
		if _, err := r.View(instance, "", "", wires); err != nil {
			return provider.Instance{}, "", fmt.Errorf("None of your providers is ready. %w", err)
		}
	}
	return provider.Instance{}, "", errors.New("icebath is not connected to any provider yet. Add a provider in /providers.")
}

// Variable of the kind's keys the profile's own environment sets with a usable key, empty when it sets none
func keyed(cfg *config.Config, spec provider.Spec) string {
	if i := slices.IndexFunc(spec.KeyEnvNames(), func(name string) bool { value, ok := profileEnv(cfg, name); return ok && Usable(value) }); i >= 0 {
		return spec.KeyEnvNames()[i]
	}
	return ""
}

// Whether the credential comes from what the profile keeps or from this computer, rather than from the environment of this process alone
func own(cfg *config.Config, credential Credential) bool {
	if credential.Origin != Environment {
		return true
	}
	_, ok := profileEnv(cfg, SourceName(credential.Source))
	return ok
}

// Value of the variable as the profile keeps it: what its secret stores or the administrator supply, its .env, and the files beside them;
// false for a variable only the environment of this process sets
func profileEnv(cfg *config.Config, name string) (string, bool) {
	value, ok := cfg.LookupEnv(name)
	if !ok {
		return "", false
	}
	if cfg.EnvOrigin(name) != "" {
		return value, true
	}
	if held, ok := cfg.Dotenv()[name]; ok && held == value {
		return value, true
	}
	over, fill := cfg.Layers()
	if held, ok := over[name]; ok && held == value {
		return value, true
	}
	if _, set := os.LookupEnv(name); !set {
		if held, ok := fill[name]; ok && held == value {
			return value, true
		}
	}
	return "", false
}
