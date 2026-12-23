package provider

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/diff"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// SignedOut summarizes the result of signing out of a provider.
type SignedOut struct {
	Said string
	// Cleared lists env variables removed from the keys file, and Reset lists cleared provider selection keys.
	Cleared, Reset []string
}

// outsidePrograms caps how many external program sign-ins SignOut disables in a single pass.
const outsidePrograms = 8

// SignOut removes accounts and disables external credentials for provider id (or the active primary provider if id is empty).
// outside returns the active external credential source remaining after accounts are removed, or empty if none.
func (r *Registry) SignOut(ctx context.Context, cfg *config.Config, id string, all bool,
	outside func(instance Instance) string) (SignedOut, error) {
	keys := r.choosing()
	name := strings.TrimSpace(id)
	var instance Instance
	found := false
	if name == "" {
		for _, key := range keys {
			if instance, found = r.outOf(cfg, cfg.GetString(key)); found {
				break
			}
		}
		if !found {
			return SignedOut{Said: "No provider is selected for new sessions, so there is nothing to sign out of. Specify a provider name."}, nil
		}
	} else if instance, found = r.outOf(cfg, name); !found {
		if spec, ok := r.Spec(strings.ReplaceAll(name, " ", "-")); ok && !spec.Hidden {
			return SignedOut{Said: "No " + spec.Label() + " provider in this profile, so there is nothing to sign out of."}, nil
		}
		return SignedOut{}, r.noneNamed(cfg, name)
	}
	label := instance.Label()
	var done SignedOut
	var titles, named, off []string
	switch {
	case !all && instance.Rotate:
		return done, fmt.Errorf("%s rotates across multiple accounts; signing out of one would leave the others active. Remove an account in "+
			"/providers, or sign out of all accounts for %s.", label, label)
	case !all && instance.Account != "":
		title := instance.AccountTitle(instance.Account)
		removed, err := r.RemoveAccount(ctx, cfg, instance.ID, instance.Account)
		done.Cleared = removed.Variables
		if err != nil {
			return done, err
		}
		titles, named = []string{title}, removed.Named
		if after, ok := r.Instance(cfg, instance.ID); ok && len(after.Accounts) > 0 {
			said := []string{removal(titles, done.Cleared, named)}
			if after.Account != "" {
				said = append(said, label+" now uses "+after.AccountTitle(after.Account)+".")
			}
			said = append(said, label+" still has "+strs.Count(len(after.Accounts), "account")+". The default provider for new sessions is unchanged.")
			done.Said = strings.Join(said, " ")
			return done, nil
		}
	case all:
		for _, account := range instance.Accounts {
			title := instance.AccountTitle(account)
			removed, err := r.RemoveAccount(ctx, cfg, instance.ID, account)
			done.Cleared = append(done.Cleared, removed.Variables...)
			named = append(named, removed.Named...)
			if err != nil {
				return done, err
			}
			titles = append(titles, title)
		}
		// Disable any remaining external credentials or environment keys until none remain.
		for range len(instance.Spec.KeyEnvNames()) + outsidePrograms {
			now, ok := r.Instance(cfg, instance.ID)
			if !ok || outside == nil {
				break
			}
			source := strings.TrimSpace(outside(now))
			if source == "" || !now.Takes(source) || slices.Contains(off, source) {
				break
			}
			changed, err := r.SetOutside(cfg, instance.ID, source, false)
			if err != nil {
				return done, err
			}
			if !changed {
				break
			}
			off = append(off, source)
		}
		if now, ok := r.Instance(cfg, instance.ID); ok && now.Settings.Stored(providerconfig.Account) != nil {
			if err := r.UseAccount(cfg, instance.ID, ""); err != nil {
				return done, err
			}
		}
	}
	still := ""
	if now, ok := r.Instance(cfg, instance.ID); ok && outside != nil && len(now.Accounts) == 0 {
		if source := strings.TrimSpace(outside(now)); source != "" && now.Takes(source) && !slices.Contains(off, source) {
			still = source
		}
	}
	primary, _, _ := r.Primary()
	var reset, kept, refused []string
	unset := map[string]any{}
	for _, key := range keys {
		held, _ := cfg.Expanded(cfg.Stored(key)).(string)
		if !strings.EqualFold(strings.TrimSpace(held), instance.ID) {
			if strings.EqualFold(strings.TrimSpace(cfg.GetString(key)), instance.ID) {
				kept = append(kept, key)
			}
			continue
		}
		if locked := cfg.Lock(key); locked != nil {
			refused = append(refused, locked.Refusal())
			continue
		}
		unset[key] = nil
		reset = append(reset, key)
	}
	if len(unset) > 0 {
		if err := cfg.SetAll(unset); err != nil {
			return done, err
		}
	}
	var phrases []string
	for _, key := range reset {
		// Re-check whether an environment variable still sets the provider after clearing the config file.
		if strings.EqualFold(strings.TrimSpace(cfg.GetString(key)), instance.ID) {
			kept = append(kept, key)
			continue
		}
		done.Reset = append(done.Reset, key)
		phrases = append(phrases, choiceTitle(cfg, key))
	}
	var after []string
	if still != "" {
		line := label + " still uses " + sourceWords(still) + "."
		if !all {
			line += " Sign out of all accounts for " + label + " to disable that too."
		}
		after = append(after, line)
	}
	if len(phrases) > 0 {
		line := strs.And(phrases) + " no longer selects " + label + "."
		if len(phrases) > 1 {
			line = strs.And(phrases) + " no longer select " + label + "."
		}
		if slices.Contains(done.Reset, primary) {
			line += " Pick a model for new sessions with /model, or connect another provider in /providers."
		}
		after = append(after, line)
	}
	after = append(after, refused...)
	for _, key := range kept {
		after = append(after, choiceTitle(cfg, key)+" still selects "+label+" because it is set outside the settings file.")
	}
	if len(phrases) == 0 && len(refused) == 0 && len(kept) == 0 {
		after = append(after, "The default provider for new sessions is unchanged.")
	}
	if len(titles) == 0 && len(off) == 0 && len(done.Reset) == 0 {
		done.Said = strings.Join(append([]string{"No accounts to remove for " + label + "."}, after...), " ")
		return done, nil
	}
	said := []string{"Signed out of " + label + "."}
	if len(titles) > 0 {
		said = append(said, removal(titles, done.Cleared, named))
	}
	if len(off) > 0 {
		var words []string
		for _, source := range off {
			words = append(words, sourceWords(source))
		}
		said = append(said, label+" no longer uses "+strs.And(words)+".")
	}
	done.Said = strings.Join(append(said, after...), " ")
	return done, nil
}

// choosing returns provider selection config keys, starting with the primary session provider key.
func (r *Registry) choosing() []string {
	var keys []string
	if key, _, ok := r.Primary(); ok && key != "" {
		keys = append(keys, key)
	}
	for _, key := range r.Choices() {
		if key != "" && !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys
}

// outOf resolves name as a provider ID or spec name/alias, including disabled providers.
func (r *Registry) outOf(cfg *config.Config, name string) (Instance, bool) {
	id := strings.ToLower(strings.TrimSpace(name))
	if id == "" {
		return Instance{}, false
	}
	every := r.Every(cfg)
	for _, instance := range every {
		if instance.ID == id {
			return instance, true
		}
	}
	spec, ok := r.Spec(strings.ReplaceAll(id, " ", "-"))
	if !ok {
		return Instance{}, false
	}
	for _, instance := range every {
		if instance.Known && instance.Spec.Name == spec.Name {
			return instance, true
		}
	}
	return Instance{}, false
}

// noneNamed returns a not-found error with fuzzy suggestions for an unknown provider name.
func (r *Registry) noneNamed(cfg *config.Config, name string) error {
	var known []string
	for _, spec := range r.Specs() {
		if !spec.Hidden {
			known = append(known, spec.Name)
		}
	}
	for _, instance := range r.Every(cfg) {
		known = append(known, instance.ID)
	}
	slices.Sort(known)
	hint := ""
	if near := diff.Close(strings.ToLower(name), slices.Compact(known), 3, 0.5); len(near) > 0 {
		hint = " Did you mean " + strs.Or(near) + "?"
	}
	return fmt.Errorf("Profile has no provider named %s.%s", name, hint)
}

// removal formats a summary sentence for removed accounts, cleared env keys, and cleared references.
func removal(titles, cleared, named []string) string {
	line := "Removed account " + titles[0]
	if len(titles) > 1 {
		line = "Removed accounts " + strs.And(titles)
	}
	if len(cleared) > 0 {
		line += " and cleared " + strs.And(cleared) + " from your keys file"
	}
	line += "."
	switch {
	case len(named) == 0:
	case len(titles) == 1:
		line += " " + Cleared(named)
	default:
		line += " Cleared them from " + strs.And(named) + "."
	}
	return line
}

// sourceWords formats an external credential source for display.
func sourceWords(source string) string {
	if config.EnvName(source) {
		return "the API key in " + source
	}
	return "the " + source + " sign-in on this machine"
}

// choiceTitle returns a readable label for a config key ("Setting in Section", or key if unregistered).
func choiceTitle(cfg *config.Config, key string) string {
	if section, setting, ok := cfg.Setting(key); ok {
		return setting.Title + " in " + section.Title
	}
	return key
}
