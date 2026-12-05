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

// Provider a new session of the profile uses when its settings name none, which the session keeps from then on. icebath looks in this
// order: a kind taken first whose credential is found, such as an OpenRouter key. The provider of the profile signed in first, in the
// order the kinds are registered, unless a key of another kind is set in the profile's environment, which wins. The first kind with a key
// in the profile's environment. A provider of the profile ready with a credential found anywhere. A kind taken last whose credential is
// found outside icebath, such as AWS's. Only providers ready by the test the providers page uses are taken, and none on this computer, which
// a user adds themselves. A kind the profile has no provider of yet is added to it, with the sentence that says so. Keys count only from
// the profile's own environment, its .env, its secret stores and the files beside them, never the environment of the process that asks,
// so every terminal on the profile finds the same provider
func (r *Registry) First(cfg *config.Config, providers *provider.Registry, wires map[provider.APIMode]provider.Factory) (provider.Instance,
	string, error) {
	instances := providers.Instances(cfg)
	// The credential a provider sends requests with now, false while it is not ready, runs on this computer, needs none, or takes a key
	// only the environment of this process holds
	ready := func(instance provider.Instance) (Credential, bool) {
		if instance.Spec.Local || instance.Spec.Auth == provider.AuthNone {
			return Credential{}, false
		}
		viewed, err := r.View(instance, "", "", wires)
		credential := viewed.Credential
		return credential, err == nil && (credential.APIKey != "" || credential.Sign != nil) && own(cfg, credential)
	}
	// The profile's provider of the kind when it is ready, otherwise the kind added to the profile when its credential is found and icebath
	// can send its requests
	take := func(spec provider.Spec) (provider.Instance, string, bool) {
		for _, instance := range instances {
			if instance.Spec.Name == spec.Name {
				_, ok := ready(instance)
				return instance, "", ok
			}
		}
		if _, wired := wires[spec.Mode]; spec.Local || spec.Hidden || spec.Auth == provider.AuthNone || wires != nil && !wired {
			return provider.Instance{}, "", false
		}
		if credential, found := r.Detect(cfg, spec); !found || credential.APIKey == "" && credential.Sign == nil || !own(cfg, credential) {
			return provider.Instance{}, "", false
		}
		return r.Adopt(providers, cfg, spec.Name)
	}
	specs := providers.Specs()
	for _, spec := range specs {
		if spec.AutoFirst {
			if instance, said, ok := take(spec); ok {
				return instance, said, nil
			}
		}
	}
	signedIn, found := provider.Instance{}, false
	for _, spec := range specs {
		for _, instance := range instances {
			if instance.Spec.Name != spec.Name {
				continue
			}
			if credential, ok := ready(instance); ok && (credential.Origin == Saved || credential.Origin == External) {
				signedIn, found = instance, true
				break
			}
		}
		if found {
			break
		}
	}
	for _, spec := range specs {
		if spec.Auth != provider.AuthAPIKey || spec.AmbientCredentials || spec.Local {
			continue
		}
		variable := keyed(cfg, spec)
		if variable == "" {
			continue
		}
		instance, said, ok := take(spec)
		if !ok {
			continue
		}
		if found && signedIn.Spec.Name != spec.Name {
			log.Warn().Str("variable", variable).Str("provider", instance.ID).Str("signed_in", signedIn.ID).
				Msg("A key in the profile's environment selected the new session's provider over a signed-in provider")
		}
		return instance, said, nil
	}
	if found {
		return signedIn, "", nil
	}
	// A provider the profile has whose credential comes from somewhere else, such as a key file a variable names
	for _, spec := range specs {
		for _, instance := range instances {
			if instance.Spec.Name != spec.Name {
				continue
			}
			if _, ok := ready(instance); ok {
				return instance, "", nil
			}
		}
	}
	for _, spec := range specs {
		if spec.AutoLast {
			if instance, said, ok := take(spec); ok {
				return instance, said, nil
			}
		}
	}
	for _, spec := range specs {
		for _, instance := range instances {
			if instance.Spec.Name != spec.Name || instance.Spec.Local || instance.Spec.Auth == provider.AuthNone {
				continue
			}
			if _, err := r.View(instance, "", "", wires); err != nil {
				return provider.Instance{}, "", fmt.Errorf("None of your providers is ready. %w", err)
			}
		}
	}
	return provider.Instance{}, "", errors.New("icebath is not connected to any provider yet. Add a provider in /providers, such as a server on this computer.")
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
