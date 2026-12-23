package credentials

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// NotConfigured reports that no provider in the profile can run a session.
// Profile is set when non-default, and Broken is the settings file path that failed to load.
type NotConfigured struct {
	Text, Profile, Broken string
	// Underlying errors explaining why the first provider is unready or why settings failed to load.
	causes []error
}

func (e *NotConfigured) Error() string { return e.Text }

func (e *NotConfigured) Unwrap() []error { return e.causes }

// First selects the first ready provider in the profile when settings do not specify one.
// It inspects explicitly configured providers in profile order without silently adopting unadded providers.
func (r *Registry) First(cfg *config.Config, providers *provider.Registry, wires map[provider.APIMode]provider.Factory) (provider.Instance,
	string, error) {
	instances := providers.Instances(cfg)
	views, failures := make([]Viewed, len(instances)), make([]error, len(instances))
	for i, instance := range instances {
		views[i], failures[i] = r.View(instance, "", "", wires)
	}
	// Ready when the provider needs no credential or has a credential not solely from process env.
	ready := func(i int) bool {
		if failures[i] != nil {
			return false
		}
		if unkeyed(instances[i]) {
			return true
		}
		credential := views[i].Credential
		return credential.held() && own(cfg, credential)
	}
	signedIn := -1
	for i, instance := range instances {
		if origin := views[i].Credential.Origin; !unkeyed(instance) && ready(i) && (origin == Saved || origin == External || origin == Command) {
			signedIn = i
			break
		}
	}
	for i, instance := range instances {
		spec := instance.Spec
		if spec.Auth != provider.AuthAPIKey || spec.AmbientCredentials || spec.Local {
			continue
		}
		variable := keyed(cfg, spec)
		if variable == "" || !ready(i) {
			continue
		}
		if signedIn >= 0 && instances[signedIn].ID != instance.ID {
			log.Warn().Str("variable", variable).Str("provider", instance.ID).Str("signed_in", instances[signedIn].ID).
				Msg("Selected session provider from profile environment key over signed-in provider")
		}
		return instance, "", nil
	}
	if signedIn >= 0 {
		// Warn when settings specify a model without a provider so using the signed-in provider is explicit.
		if providerKey, modelKey, ok := providers.Primary(); ok && modelKey != "" && strings.TrimSpace(cfg.GetString(modelKey)) != "" &&
			(providerKey == "" || strings.TrimSpace(cfg.GetString(providerKey)) == "") {
			log.Warn().Str("provider", instances[signedIn].ID).Str("setting", modelKey).
				Msg("New sessions use the signed-in provider because settings specify a model without a provider")
		}
		return instances[signedIn], "", nil
	}
	// Fall back to any ready configured provider (including local or custom endpoints) in profile order.
	for i, instance := range instances {
		if ready(i) {
			return instance, "", nil
		}
	}
	return provider.Instance{}, "", unconfigured(cfg, providers, instances, views, failures)
}

// unkeyed reports whether the provider requires no credential (local server or AuthNone).
func unkeyed(instance provider.Instance) bool {
	return instance.Spec.Local || instance.Spec.Auth == provider.AuthNone
}

// unconfigured builds an actionable error explaining why no provider in the profile can start a session.
func unconfigured(cfg *config.Config, providers *provider.Registry, instances []provider.Instance, views []Viewed,
	failures []error) *NotConfigured {
	failure := &NotConfigured{}
	if name := cfg.Profile(); name != "" && name != profile.Default {
		failure.Profile = name
	}
	held, broken := misread(cfg)
	if read, ok := errors.AsType[*config.ReadError](broken); ok {
		failure.Broken = read.Path
	}
	reason, cause := notReady(cfg, instances, views, failures)
	var off []string
	if reason == "" {
		for _, instance := range providers.Every(cfg) {
			if instance.Disabled {
				off = append(off, instance.Label())
			}
		}
	}
	switch {
	case reason != "":
		failure.Text = "None of your providers is ready. " + reason
		if cause != nil {
			failure.causes = append(failure.causes, cause)
		}
	case len(off) == 1:
		failure.Text = fmt.Sprintf("%s, your only provider, is turned off. Turn it on in /providers.", off[0])
	case len(off) > 1:
		failure.Text = fmt.Sprintf("Your providers %s are all turned off. Turn one on in /providers.", strs.And(off))
	case broken != nil && held:
		failure.Text = "icebath could not load your providers."
	case failure.Profile != "":
		failure.Text = fmt.Sprintf("Profile %s does not have a provider yet. Each profile configures its own; add a provider in /providers on this profile",
			failure.Profile)
		if len(providers.Instances(cfg.In(profile.Default))) > 0 {
			failure.Text += ", or start icebath on the default profile"
		}
		failure.Text += "."
	default:
		failure.Text = "icebath is not connected to any provider yet. Add a provider in /providers."
	}
	if broken != nil {
		failure.Text += " " + strs.Full(broken.Error())
		failure.causes = append(failure.causes, broken)
	}
	return failure
}

// notReady returns the first provider failure or missing/process-only credential reason.
func notReady(cfg *config.Config, instances []provider.Instance, views []Viewed, failures []error) (string, error) {
	for _, err := range failures {
		if err != nil {
			return strs.Full(err.Error()), err
		}
	}
	for i, instance := range instances {
		credential := views[i].Credential
		switch {
		case unkeyed(instance):
		case !credential.held():
			return fmt.Sprintf("%s is missing an API key or sign-in. Add an account in /providers.", instance.Label()), nil
		case !own(cfg, credential):
			name := SourceName(credential.Source)
			return fmt.Sprintf("%s reads its API key from %s, which is only set in the startup environment and not inherited by new sessions. "+
				"Set %s in the profile's .env.", instance.Label(), name, name), nil
		}
	}
	return "", nil
}

// misread reports whether provider settings failed to load and returns the first config read error.
func misread(cfg *config.Config) (bool, error) {
	global := cfg.Global(providerconfig.Key)
	for i, scope := range []bool{global, !global} {
		// Profile-local settings are only loaded when a profile is active.
		if !scope && cfg.Profile() == "" {
			continue
		}
		if failure := cfg.Failed(scope); failure != nil {
			return i == 0, failure
		}
	}
	return false, nil
}

// keyed returns the first environment variable name for spec that has a usable value in the profile environment.
func keyed(cfg *config.Config, spec provider.Spec) string {
	if i := slices.IndexFunc(spec.KeyEnvNames(), func(name string) bool { value, ok := profileEnv(cfg, name); return ok && Usable(value) }); i >= 0 {
		return spec.KeyEnvNames()[i]
	}
	return ""
}

// own reports whether credential comes from profile config or the system rather than only the process environment.
func own(cfg *config.Config, credential Credential) bool {
	if credential.Origin != Environment {
		return true
	}
	_, ok := profileEnv(cfg, SourceName(credential.Source))
	return ok
}

// profileEnv returns the value of name from profile sources (secret stores, .env, or layered config), excluding process-only env vars.
func profileEnv(cfg *config.Config, name string) (string, bool) {
	value, ok := cfg.LookupEnv(name)
	if !ok {
		return "", false
	}
	if cfg.EnvOrigin(name) != "" {
		return value, true
	}
	if held, ok := cfg.Loaded()[name]; ok && held == value {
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
