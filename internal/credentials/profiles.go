package credentials

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Rotating is implemented by registrants with single-use refresh tokens that cannot be copied across profiles.
type Rotating interface {
	Rotates(account Account) bool
}

// RenewsOnce reports whether account uses a single-use refresh token.
func (r *Registry) RenewsOnce(account Account) bool {
	account = r.withPending(account)
	for _, registrant := range r.root().registrants {
		if rotating, ok := registrant.(Rotating); ok && rotating.Rotates(account) {
			return true
		}
	}
	return false
}

// Profiles manages provider accounts when creating or cloning profiles.
type Profiles struct {
	Credentials *Credentials
	Providers   *provider.Registry
	Config      *config.Config
}

// Delete is a no-op because accounts live in the profile's config.yaml.
func (Profiles) Delete(string) error {
	return nil
}

// dropRotating removes accounts with single-use refresh tokens from cfg, returning affected providers.
func (p Profiles) dropRotating(cfg *config.Config) ([]provider.Instance, error) {
	var dropped []provider.Instance
	for _, instance := range p.Providers.Every(cfg) {
		for _, name := range instance.Accounts {
			if !p.Credentials.RenewsOnce(Account{Name: name, Provider: instance, Fields: instance.AccountFields(name)}) {
				continue
			}
			if err := instance.AccountFields(name).Remove(); err != nil {
				return dropped, err
			}
			if instance.Settings.GetString(providerconfig.Account) == name {
				if err := instance.Settings.Set(providerconfig.Account, nil); err != nil {
					return dropped, err
				}
			}
			if !slices.ContainsFunc(dropped, func(one provider.Instance) bool { return one.ID == instance.ID }) {
				dropped = append(dropped, instance)
			}
		}
	}
	return dropped, nil
}

// ownLent copies into every provider of cfg that borrows the default profile's accounts each lent account that two profiles may hold
// at once, so the profile owns its sign-ins. It returns the providers it copied accounts into, and the providers whose accounts with
// single-use refresh tokens it left with the default profile: a refresh through one copy would revoke the other, so such an account
// is never written into cfg. A copied account that reads its key from a variable of the default profile's .env takes that variable
// along (carryLinked), so the copy signs in on its own; a variable of an account left behind stays put.
func (p Profiles) ownLent(cfg *config.Config) (copied, left []provider.Instance, err error) {
	for _, instance := range p.Providers.Every(cfg) {
		lender, borrows := lenderOf(p.Providers, instance)
		if !borrows {
			continue
		}
		stored, _ := lender.Settings.Stored(providerconfig.Accounts).(map[string]any)
		accounts := make(map[string]any, len(stored))
		var names []string
		for name, value := range stored {
			if p.Credentials.RenewsOnce(Account{Name: name, Provider: lender, Fields: lender.AccountFields(name)}) {
				if !slices.ContainsFunc(left, func(one provider.Instance) bool { return one.ID == instance.ID }) {
					left = append(left, instance)
				}
				continue
			}
			accounts[name] = value
			names = append(names, name)
		}
		if len(accounts) == 0 {
			continue
		}
		if err := carryLinked(cfg, lender, names); err != nil {
			return copied, left, err
		}
		if err := instance.Settings.Set(providerconfig.Accounts, accounts); err != nil {
			return copied, left, err
		}
		if pinned, _ := lender.Settings.Stored(providerconfig.Account).(string); accounts[pinned] != nil {
			if err := instance.Settings.Set(providerconfig.Account, pinned); err != nil {
				return copied, left, err
			}
		}
		copied = append(copied, instance)
	}
	return copied, left, nil
}

// carryLinked saves into cfg's .env every variable that one of the named accounts of lender reads its key from, when the lender
// profile's own .env holds it and cfg does not see it yet. The value goes through SaveEnv, which keeps the file private, and is never
// logged.
func carryLinked(cfg *config.Config, lender provider.Instance, names []string) error {
	from := lender.Settings.Config()
	if from == nil {
		return nil
	}
	// A lender a plugin runs elsewhere lends no key: this host takes no value from that profile's .env.
	held := from.Loaded()
	for _, name := range names {
		linked := strings.TrimSpace(lender.AccountFields(name).GetString(providerconfig.KeyEnv))
		value, ok := held[linked]
		if linked == "" || !ok {
			continue
		}
		if _, seen := cfg.LookupEnv(linked); seen {
			continue
		}
		if err := cfg.SaveEnv(linked, value); err != nil {
			return err
		}
	}
	return nil
}

// dropKept removes accounts with stored keys or sign-ins when cloning a profile without credentials.
func (p Profiles) dropKept(cfg *config.Config) error {
	for _, instance := range p.Providers.Every(cfg) {
		for _, name := range instance.Accounts {
			account := Of(instance, name)
			if strings.TrimSpace(account.Fields.GetString(providerconfig.KeyEnv)) != "" || account.Program() != "" {
				continue
			}
			if _, err := p.Providers.RemoveAccount(context.Background(), cfg, instance.ID, name); err != nil {
				return err
			}
		}
	}
	return nil
}

// copyLent copies default-profile providers into target without their accounts when they can borrow from default.
func (p Profiles) copyLent(target *config.Config, held map[string]any) error {
	copied := maps.Clone(held)
	var stripped []string
	for id, value := range held {
		entry, ok := value.(map[string]any)
		accounts, _ := entry[providerconfig.Accounts].(map[string]any)
		if !ok || len(accounts) == 0 {
			continue
		}
		kind, _ := entry[providerconfig.Type].(string)
		if spec, known := p.Providers.Spec(kind); !known || spec.Mode == provider.ModeACP {
			continue
		}
		entry = maps.Clone(entry)
		delete(entry, providerconfig.Accounts)
		if pinned, _ := entry[providerconfig.Account].(string); accounts[pinned] != nil {
			delete(entry, providerconfig.Account)
		}
		copied[id] = entry
		stripped = append(stripped, id)
	}
	if err := target.Set(providerconfig.Key, copied); err != nil {
		return err
	}
	restored, back := maps.Clone(copied), false
	for _, id := range stripped {
		if instance, ok := p.Providers.Instance(target, id); ok {
			if _, lent := lenderOf(p.Providers, instance); lent {
				continue
			}
		}
		restored[id], back = held[id], true
	}
	if !back {
		return nil
	}
	return target.Set(providerconfig.Key, restored)
}

// borrowing returns a notice listing providers in target that borrow default-profile accounts.
func (p Profiles) borrowing(target *config.Config, name string) []string {
	var labels []string
	for _, instance := range p.Providers.Every(target) {
		if _, ok := lenderOf(p.Providers, instance); ok {
			labels = append(labels, instance.Label())
		}
	}
	if len(labels) == 0 {
		return nil
	}
	return []string{fmt.Sprintf("Profile %s uses accounts from profile %s for %s until it configures its own.", name,
		profile.Default, strs.And(labels))}
}

func (p Profiles) Made(making profile.Making) ([]string, error) {
	target := p.Config.In(making.Profile)
	var lines []string
	switch {
	case making.Source != "" && making.Bare:
		if err := p.dropKept(target); err != nil {
			return nil, err
		}
		return p.borrowing(target, making.Profile), nil
	case making.Source != "":
	case making.Bare || making.Launch == "":
		return nil, nil
	default:
		held, _ := p.Config.In(making.Launch).Stored(providerconfig.Key).(map[string]any)
		switch {
		case len(held) == 0 || target.View(providerconfig.Key).Exists():
			if !making.Isolated {
				return nil, nil
			}
		case making.Launch == profile.Default && !making.Isolated:
			// New profiles seeded from default borrow default-profile sign-ins unless an independent copy was asked for.
			if err := p.copyLent(target, held); err != nil {
				return nil, err
			}
			lines = append(lines, fmt.Sprintf("Copied providers from profile %s.", profile.Default))
		default:
			if err := target.Set(providerconfig.Key, maps.Clone(held)); err != nil {
				return nil, err
			}
			lines = append(lines, fmt.Sprintf("Copied accounts from profile %s.", making.Launch))
		}
	}
	var copied, left []provider.Instance
	if making.Isolated {
		// An isolated profile owns copies of the sign-ins it would borrow from the default profile, including those that a named launch
		// profile or clone source borrows itself.
		var err error
		if copied, left, err = p.ownLent(target); err != nil {
			return nil, err
		}
	}
	dropped, err := p.dropRotating(target)
	for _, instance := range left {
		if !slices.ContainsFunc(dropped, func(one provider.Instance) bool { return one.ID == instance.ID }) {
			dropped = append(dropped, instance)
		}
	}
	var owned []string
	for _, instance := range copied {
		owned = append(owned, instance.Label())
	}
	if len(owned) > 0 {
		lines = append(lines, fmt.Sprintf("Copied sign-ins from profile %s for %s.", profile.Default, strs.And(owned)))
	}
	var lent, again []string
	for _, instance := range dropped {
		if now, ok := p.Providers.Instance(target, instance.ID); ok {
			if _, borrows := lenderOf(p.Providers, now); borrows {
				lent = append(lent, instance.Label())
				continue
			}
		}
		again = append(again, instance.Label())
	}
	if len(lent) > 0 {
		lines = append(lines, fmt.Sprintf("Skipped accounts with single-use refresh tokens: %s.", strings.Join(lent, ", ")))
	}
	if len(again) > 0 {
		err = errors.Join(err, profile.Worded(fmt.Sprintf("Skipped accounts with single-use refresh tokens: %s. Sign them in "+
			"again on profile %s.", strings.Join(again, ", "), making.Profile)))
	}
	return append(lines, p.borrowing(target, making.Profile)...), err
}
