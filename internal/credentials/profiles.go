package credentials

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Rotating is implemented by registrants with single-use refresh tokens that cannot be copied across profiles.
type Rotating interface {
	Rotates(account Account) bool
}

// RenewsOnce reports whether account uses a single-use refresh token.
func (r *Registry) RenewsOnce(account Account) bool {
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
		if len(held) == 0 || target.View(providerconfig.Key).Exists() {
			return nil, nil
		}
		if making.Launch == profile.Default {
			// New profiles seeded from default borrow default-profile sign-ins instead of copying them.
			if err := p.copyLent(target, held); err != nil {
				return nil, err
			}
			lines = append(lines, fmt.Sprintf("Copied providers from profile %s.", profile.Default))
		} else {
			if err := target.Set(providerconfig.Key, maps.Clone(held)); err != nil {
				return nil, err
			}
			lines = append(lines, fmt.Sprintf("Copied accounts from profile %s.", making.Launch))
		}
	}
	dropped, err := p.dropRotating(target)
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
