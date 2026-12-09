package credentials

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// No provider of the profile can run a session: none is added, or none of those added is ready. Text is the whole sentence. Profile
// names the profile when it is not the default one, Broken the settings file that failed to read
type NotConfigured struct {
	Text, Profile, Broken string
	// Why the first provider of the profile is not ready, and why its settings are not what their file holds, those that apply
	causes []error
}

func (e *NotConfigured) Error() string { return e.Text }

func (e *NotConfigured) Unwrap() []error { return e.causes }

// First chooses which configured provider of the profile a new session uses when settings name none.
// It inspects only providers explicitly added to the profile, in the profile's own order, without preferring any vendor or silently
// adopting unadded providers.
func (r *Registry) First(cfg *config.Config, providers *provider.Registry, wires map[provider.APIMode]provider.Factory) (provider.Instance,
	string, error) {
	instances := providers.Instances(cfg)
	views, failures := make([]Viewed, len(instances)), make([]error, len(instances))
	for i, instance := range instances {
		views[i], failures[i] = r.View(instance, "", "", wires)
	}
	// Whether the provider can take a new session's requests now: one that needs no credential once a request can go to it, any other with
	// a credential that does not come from the environment of this process alone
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
				Msg("A key in the profile's environment selected the new session's provider over a signed-in provider")
		}
		return instance, "", nil
	}
	if signedIn >= 0 {
		// A model the settings name for new sessions without a provider is said, so a session that starts on the signed-in provider is
		// not taken for a choice the settings made
		if providerKey, modelKey, ok := providers.Primary(); ok && modelKey != "" && strings.TrimSpace(cfg.GetString(modelKey)) != "" &&
			(providerKey == "" || strings.TrimSpace(cfg.GetString(providerKey)) == "") {
			log.Warn().Str("provider", instances[signedIn].ID).Str("setting", modelKey).
				Msg("New sessions take the signed-in provider, as the settings name a model for them but no provider")
		}
		return instances[signedIn], "", nil
	}
	// Any ready configured provider (including local or custom endpoints) in profile order
	for i, instance := range instances {
		if ready(i) {
			return instance, "", nil
		}
	}
	return provider.Instance{}, "", unconfigured(cfg, providers, instances, views, failures)
}

// Whether the provider takes requests with no credential: a server on this computer, or one that asks for none
func unkeyed(instance provider.Instance) bool {
	return instance.Spec.Local || instance.Spec.Auth == provider.AuthNone
}

// Why no provider of the profile can run a new session, in words a user acts on: why the first provider is not ready, the providers
// turned off, or that the profile has none, with the settings file that failed to read when one did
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
		failure.Text = "icebath sees none of your providers."
	case failure.Profile != "":
		failure.Text = fmt.Sprintf("The profile %s has no provider yet. Each profile picks its own; add one in /providers on this profile",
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

// Why the providers can't take a new session: the reason of the first that a request can't go to, with its error, otherwise why the first
// is left out whose credential comes from the environment of this process alone or is empty. Empty when every one is ready or there is none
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
			return fmt.Sprintf("%s has no API key or sign-in to use. Add an account to it in /providers.", instance.Label()), nil
		case !own(cfg, credential):
			name := SourceName(credential.Source)
			return fmt.Sprintf("%s reads its API key from %s, which only the environment icebath started in sets, so new sessions don't "+
				"take it. Set %s in the profile's .env.", instance.Label(), name, name), nil
		}
	}
	return "", nil
}

// Whether the failure is of the settings that keep the providers, and why the settings the profile reads are served from a fallback
// rather than from their file, those that keep the providers first. nil while every one reads and parses
func misread(cfg *config.Config) (bool, error) {
	global := cfg.Global(providerconfig.Key)
	for i, scope := range []bool{global, !global} {
		// The profile's own settings are read only for settings of a profile
		if !scope && cfg.Profile() == "" {
			continue
		}
		if failure := cfg.Failed(scope); failure != nil {
			return i == 0, failure
		}
	}
	return false, nil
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
