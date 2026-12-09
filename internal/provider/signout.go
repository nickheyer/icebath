package provider

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/tools/diff"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a sign-out did
type SignedOut struct {
	Said string
	// Variables cleared from the profile's keys file, and the keys of the settings that chose the provider and were reset
	Cleared, Reset []string
}

// The most sign-ins from other programs a sign-out of everything leaves out one after another, beside the provider's variables
const outsidePrograms = 8

// Signs the profile out of a provider named by its id or its kind, with no id the one a setting keeping the choice of provider names.
// outside names the source of a credential from outside the accounts that the provider still finds once its accounts are gone, "" for
// none: the provider server hands it over (PV cannot import CR), and SignOut leaves each such source out with SetOutside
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
			return SignedOut{Said: "No provider is chosen for new sessions, so there is nothing to sign out of. Name the provider to sign out of."}, nil
		}
	} else if instance, found = r.outOf(cfg, name); !found {
		if spec, ok := r.Spec(strings.ReplaceAll(name, " ", "-")); ok && !spec.Hidden {
			return SignedOut{Said: "The profile has no " + spec.Label() + " provider, so there is nothing to sign out of."}, nil
		}
		return SignedOut{}, r.noneNamed(cfg, name)
	}
	label := instance.Label()
	var done SignedOut
	var titles, named, off []string
	switch {
	case !all && instance.Rotate:
		return done, fmt.Errorf("%s takes turns between several accounts, so signing out of one would leave the rest in use. Remove an account in "+
			"/providers, or sign out of everything at %s.", label, label)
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
				said = append(said, label+" now uses the account "+after.AccountTitle(after.Account)+".")
			}
			said = append(said, label+" still has "+strs.Count(len(after.Accounts), "account")+". The choice of provider for new sessions is unchanged.")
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
		// Each credential the provider still finds outside its accounts is left out in turn, until it finds no more: a variable in the
		// profile's environment, its keys file or a secret store, or another program's sign-in. One it leaves out already ends the turns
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
		// A variable the setting reads still names the provider once the file names it no more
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
			line += " Sign out of everything at " + label + " to turn that off too."
		}
		after = append(after, line)
	}
	if len(phrases) > 0 {
		line := strs.And(phrases) + " no longer names " + label + "."
		if len(phrases) > 1 {
			line = strs.And(phrases) + " no longer name " + label + "."
		}
		if slices.Contains(done.Reset, primary) {
			line += " Pick the model for new sessions with /model, or connect another provider in /providers."
		}
		after = append(after, line)
	}
	after = append(after, refused...)
	for _, key := range kept {
		after = append(after, choiceTitle(cfg, key)+" still names "+label+", as it is set outside the settings file.")
	}
	if len(phrases) == 0 && len(refused) == 0 && len(kept) == 0 {
		after = append(after, "The choice of provider for new sessions is unchanged.")
	}
	if len(titles) == 0 && len(off) == 0 && len(done.Reset) == 0 {
		done.Said = strings.Join(append([]string{label + " has no account to remove."}, after...), " ")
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

// Keys of the settings that keep the profile's choice of provider: the one new sessions take theirs from first, then those registrants keep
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

// Provider of the profile a name means, providers turned off among them: the one with the name as its id, otherwise the first of the kind
// the name or an alias of a kind names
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

// Refusal of a name that is neither a provider of the profile nor a kind of provider, with the closest names of either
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
	return fmt.Errorf("The profile has no provider named %s.%s", name, hint)
}

// Sentence saying which accounts a sign-out removed, the variables it cleared from the keys file with them and what else named them
func removal(titles, cleared, named []string) string {
	line := "Removed the account " + titles[0]
	if len(titles) > 1 {
		line = "Removed the accounts " + strs.And(titles)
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
		line += " They were cleared from " + strs.And(named) + "."
	}
	return line
}

// A credential found outside the accounts as a user reads it, by the variable or the program it comes from
func sourceWords(source string) string {
	if config.EnvName(source) {
		return "the API key in " + source
	}
	return "the " + source + " sign-in on this computer"
}

// Setting that keeps a choice of provider as a user reads it: its title and its section's, its key when no section declares it
func choiceTitle(cfg *config.Config, key string) string {
	if section, setting, ok := cfg.Setting(key); ok {
		return setting.Title + " of " + section.Title
	}
	return key
}
