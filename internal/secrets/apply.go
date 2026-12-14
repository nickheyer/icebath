package secrets

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/config"
	secretsconfig "github.com/nickheyer/icebath/v2/internal/secrets/config"
)

// aliasEndings lists suffixes that a profile-scoped secret may precede (for example, ACME_API_KEY_WORK).
var aliasEndings = []string{"_API_KEY", "_TOKEN", "_SECRET", "_KEY", "_PASSWORD"}

// Applied records which secret store set a variable.
type Applied struct {
	Source string
	// Authoritative indicates the store value takes precedence over .env values.
	Authoritative bool
}

// SourceReport summarizes the result of applying secrets from a single store.
type SourceReport struct {
	Name, Label string
	Result      Result
	Applied     []string
	// Skipped variable names: already set, claimed by an earlier store, protected credentials, or invalid names.
	Existing, Claimed, Protected, Invalid []string
}

// Report summarizes the result of applying all enabled secret stores for a profile.
type Report struct {
	Sources []SourceReport
	// Values maps each applied variable name to its secret value.
	Values  map[string]string
	Applied map[string]Applied
	// Conflicts lists messages for variables supplied by multiple stores.
	Conflicts []string
	// ConflictNames lists deduplicated, sorted variable names supplied by multiple stores.
	ConflictNames []string
}

// ConflictingVariables returns deduplicated, sorted variable names claimed by multiple stores.
func (r Report) ConflictingVariables() []string {
	if len(r.ConflictNames) > 0 {
		return r.ConflictNames
	}
	var names []string
	for _, s := range r.Sources {
		for _, name := range s.Claimed {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	slices.Sort(names)
	return names
}

// alias strips the profile suffix from a matching secret name (for example, ACME_API_KEY_WORK -> ACME_API_KEY in profile work).
func alias(name, profile string) string {
	if profile == "" {
		return ""
	}
	suffix := "_" + strings.ToUpper(strings.ReplaceAll(profile, "-", "_"))
	plain, ok := strings.CutSuffix(name, suffix)
	if !ok || plain == "" || !config.EnvName(plain) {
		return ""
	}
	if slices.ContainsFunc(aliasEndings, func(ending string) bool { return strings.HasSuffix(plain, ending) }) {
		return plain
	}
	return ""
}

// applier applies fetched secrets onto a profile environment map.
type applier struct {
	h         *Secrets
	cfg       *config.Config
	env       map[string]string
	report    *Report
	protected map[string]string
	preserve  map[string]bool
	claimed   map[string]string
}

// apply fetches all enabled stores (mapped first) and applies their secrets to env.
// Earlier stores win conflicts, existing values stay unless overridden and non-preserved, and credentials are protected.
func (h *Secrets) apply(ctx context.Context, cfg *config.Config, env map[string]string, fresh bool) Report {
	report := Report{Values: map[string]string{}, Applied: map[string]Applied{}}
	enabled := h.enabled(cfg)
	if len(enabled) == 0 {
		return report
	}
	preserve := h.preserved(cfg)
	profile := ""
	if cfg.GetBool(secretsconfig.ProfileAlias) && cfg.Profile() != "default" {
		profile = cfg.Profile()
	}
	// Fetch all enabled stores concurrently with per-store timeouts, then apply results in order.
	results := make([]Result, len(enabled))
	var fetching sync.WaitGroup
	for i, source := range enabled {
		fetch := Fetch{Config: cfg, Env: maps.Clone(env), Fresh: fresh}
		fetching.Go(func() { results[i] = h.fetch(ctx, source, fetch) })
	}
	protected := h.protectedEnv(cfg, enabled)
	fetching.Wait()
	direct := map[string]bool{}
	for _, result := range results {
		if result.OK() {
			for name := range result.Secrets {
				direct[name] = true
			}
		}
	}
	a := &applier{h: h, cfg: cfg, env: env, report: &report, protected: protected, preserve: preserve, claimed: map[string]string{}}
	for i, source := range enabled {
		a.source(source.Spec(), results[i], profile, direct)
	}
	slices.Sort(report.ConflictNames)
	return report
}

// preserved returns variable names in secrets.preserve_existing that stores must not overwrite.
func (h *Secrets) preserved(cfg *config.Config) map[string]bool {
	preserve := map[string]bool{}
	for _, name := range cfg.GetStringSlice(secretsconfig.Preserve) {
		if name = strings.TrimSpace(name); name != "" {
			preserve[name] = true
		}
	}
	return preserve
}

// protectedEnv returns variable names that stores must not overwrite, including store credentials and Remote Config variables.
func (h *Secrets) protectedEnv(cfg *config.Config, stores []Source) map[string]string {
	protected := map[string]string{}
	for _, source := range stores {
		spec := source.Spec()
		if spec.TokenSetting != "" || spec.TokenEnv != "" {
			if token := h.TokenEnv(cfg, spec); token != "" {
				if _, has := protected[token]; !has {
					protected[token] = spec.Name
				}
			}
		}
	}
	// Config-plane settings and bearer tokens cannot be overridden by secret stores.
	for _, name := range cfg.ProtectedEnv() {
		if _, has := protected[name]; !has {
			protected[name] = "Remote Config"
		}
	}
	return protected
}

// enabled returns enabled stores for the profile in fetch order.
func (h *Secrets) enabled(cfg *config.Config) []Source {
	var enabled []Source
	for _, source := range h.Asked(cfg) {
		if h.Enabled(cfg, source.Spec().Name) {
			enabled = append(enabled, source)
		}
	}
	return enabled
}

func (a *applier) source(spec Spec, result Result, profile string, direct map[string]bool) {
	report := SourceReport{Name: spec.Name, Label: spec.Label, Result: result}
	defer func() { a.report.Sources = append(a.report.Sources, report) }()
	if !result.OK() {
		return
	}
	override := a.h.Overrides(a.cfg, spec.Name)
	for _, name := range slices.Sorted(maps.Keys(result.Secrets)) {
		value := result.Secrets[name]
		if !a.set(&report, spec, override, name, value) {
			continue
		}
		plain := alias(name, profile)
		if plain == "" || direct[plain] {
			continue
		}
		if _, taken := a.claimed[plain]; taken {
			continue
		}
		if a.set(&report, spec, override, plain, value) {
			report.Result.Warnings = append(report.Result.Warnings, fmt.Sprintf("%s is set from %s for profile %s.", plain, name, profile))
		}
	}
}

// label returns the display label for the named store.
func (a *applier) label(name string) string {
	if source, ok := a.h.Source(a.cfg, name); ok {
		return source.Spec().Label
	}
	return name
}

// set validates and applies a single variable to env, returning true if applied.
func (a *applier) set(report *SourceReport, spec Spec, override bool, name, value string) bool {
	if !config.EnvName(name) {
		report.Invalid = append(report.Invalid, name)
		return false
	}
	if _, protected := a.protected[name]; protected || config.LaunchOnly(name) {
		report.Protected = append(report.Protected, name)
		return false
	}
	if owner, taken := a.claimed[name]; taken {
		report.Claimed = append(report.Claimed, name)
		if !slices.Contains(a.report.ConflictNames, name) {
			a.report.ConflictNames = append(a.report.ConflictNames, name)
		}
		a.report.Conflicts = append(a.report.Conflicts, fmt.Sprintf("%s and %s both have %s, and %s comes first, so its value is used. Remove the "+
			"variable from one store, or put the other first in Order in /secrets.", a.label(owner), spec.Label, name, a.label(owner)))
		return false
	}
	// Treat an unresolved store reference (such as op:// in .env) as unset so the store can supply its value.
	existed := a.env[name] != "" && !a.h.Referenced(a.cfg, a.env[name])
	if existed && (a.preserve[name] || !override) {
		report.Existing = append(report.Existing, name)
		return false
	}
	a.env[name] = value
	a.claimed[name] = spec.Name
	report.Applied = append(report.Applied, name)
	a.report.Values[name] = value
	a.report.Applied[name] = Applied{Source: spec.Name, Authoritative: override && !a.preserve[name]}
	return true
}
