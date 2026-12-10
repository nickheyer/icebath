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

// Registrant whose sign-ins hold a refresh token that works once, so a copy of one in another profile breaks the sign-in it was copied from
// the first time either renews
type Rotating interface {
	Rotates(account Account) bool
}

// Whether the account holds a sign-in its refresh token can renew only once
func (r *Registry) RenewsOnce(account Account) bool {
	for _, registrant := range r.root().registrants {
		if rotating, ok := registrant.(Rotating); ok && rotating.Rotates(account) {
			return true
		}
	}
	return false
}

// What the accounts of providers do as profiles are made: a copy of a profile drops the sign-ins whose refresh token works once, a copy made
// without credentials drops every account that kept a key or a sign-in of its own, and a fresh profile takes the providers of the profile it
// is made from, with their accounts but those when that is a named profile, and without the accounts it borrows when that is the default
// profile. A provider left with no account of its own uses the default profile's accounts
type Profiles struct {
	Credentials *Credentials
	Providers   *provider.Registry
	Config      *config.Config
}

// Accounts live in the profile's config.yaml, which goes with it
func (Profiles) Delete(string) error {
	return nil
}

// Removes the sign-ins of the profile that can't be shared with the one they were copied from: the providers whose sign-ins were dropped,
// those turned off included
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

// Removes the accounts of a copy made without credentials that kept a key or a sign-in of their own, which the copy left out: every account
// but those that read their key from a variable or use the sign-in of another program on this computer. So no account stands without the
// credential that makes it one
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

// Copies the providers of the default profile into the profile without the accounts it can borrow from there, so no copy forks a sign-in
// that renews: a provider whose kind runs a program or is one no plugin gives, and one the profile can't borrow for once copied, such as
// one whose address there differs, keeps a copy of its accounts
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

// Line that names the providers of the profile that use the default profile's accounts, none when no provider does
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
	return []string{fmt.Sprintf("The profile %s uses the accounts of the profile %s for %s, each until it gets an account of its own.", name,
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
			// A profile made from the default one reads the sign-ins it keeps from there
			if err := p.copyLent(target, held); err != nil {
				return nil, err
			}
			lines = append(lines, fmt.Sprintf("Copied the providers from the profile %s.", profile.Default))
		} else {
			if err := target.Set(providerconfig.Key, maps.Clone(held)); err != nil {
				return nil, err
			}
			lines = append(lines, fmt.Sprintf("Copied accounts from the profile %s.", making.Launch))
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
		lines = append(lines, fmt.Sprintf("These accounts were not copied, because each can renew only once: %s.", strings.Join(lent, ", ")))
	}
	if len(again) > 0 {
		err = errors.Join(err, profile.Worded(fmt.Sprintf("These accounts were not copied, because each can renew only once: %s. Sign them in "+
			"again on the profile %s.", strings.Join(again, ", "), making.Profile)))
	}
	return append(lines, p.borrowing(target, making.Profile)...), err
}
