package provider

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

// Turns the use of a credential the provider finds outside its accounts off or on: a variable holding a key, or the sign-in another
// program keeps on this computer, by its name, which an item of the list answers to as it is written or as it reads. The one control of
// that choice, kept in the provider's list of what it leaves out, which nothing else writes, changed from the list as written so that
// every other item stays as the person wrote it; whether it changed
func (r *Registry) SetOutside(cfg *config.Config, id, source string, on bool) (bool, error) {
	instance, ok := r.Instance(cfg, id)
	source = strings.TrimSpace(source)
	switch {
	case !ok:
		return false, noProvider(id)
	case source == "":
		return false, fmt.Errorf("Name the variable or program whose key or sign-in %s should take or leave out.", instance.Label())
	}
	settings := instance.Settings
	ignored, named := listed(settings.Written(providerconfig.Ignored), settings.GetStringSlice(providerconfig.Ignored), func(have string) bool {
		return have == source
	})
	if named != on {
		return false, nil
	}
	if !on {
		ignored = append(ignored, source)
	}
	if len(ignored) == 0 {
		return true, instance.Settings.Set(providerconfig.Ignored, nil)
	}
	return true, instance.Settings.Set(providerconfig.Ignored, ignored)
}

// Items of a list of names as written, every ${NAME} kept, less those that answer to the test as written or as read for use, item by item
// with the list as read; and whether any did
func listed(written any, read []string, named func(item string) bool) ([]string, bool) {
	var left []string
	found := false
	for i, item := range cast.ToStringSlice(written) {
		if named(item) || i < len(read) && named(read[i]) {
			found = true
			continue
		}
		left = append(left, item)
	}
	return left, found
}

// Keeps the key an account read from a variable in the account itself, which stops reading the variable, in one write; the limits it ran
// into stay, as the key is the same
func (r *Registry) KeepKey(cfg *config.Config, id, name, key string) error {
	instance, ok := r.Instance(cfg, id)
	if !ok || !slices.Contains(instance.Accounts, name) {
		return noAccount(instance, id, name)
	}
	return r.rewrite(instance, func(kept map[string]any) error {
		entry, _ := table(kept, providerconfig.Accounts)[name].(map[string]any)
		if entry == nil {
			return noAccount(instance, id, name)
		}
		entry[providerconfig.APIKeyField] = key
		delete(entry, providerconfig.KeyEnv)
		return nil
	})
}

// Whether a credential found outside the accounts is one the provider uses, by the variable or program it comes from
func (i Instance) Takes(source string) bool {
	return !slices.Contains(i.Settings.GetStringSlice(providerconfig.Ignored), strings.TrimSpace(source))
}

// Turns an account's taking turns on or off, in one write with the provider's choice of account: turning it on makes the provider take
// turns between the accounts that do, and turning the last one off makes it try every account in order again
func (r *Registry) SetTurns(cfg *config.Config, id, name string, on bool) error {
	instance, ok := r.Instance(cfg, id)
	if !ok || !slices.Contains(instance.Accounts, name) {
		return noAccount(instance, id, name)
	}
	return r.rewrite(instance, func(kept map[string]any) error {
		accounts := table(kept, providerconfig.Accounts)
		entry, _ := accounts[name].(map[string]any)
		if entry == nil {
			return noAccount(instance, id, name)
		}
		if on {
			entry[providerconfig.InRotation] = true
			kept[providerconfig.Account] = providerconfig.Rotation
			return nil
		}
		delete(entry, providerconfig.InRotation)
		turning := slices.ContainsFunc(instance.Accounts, func(other string) bool {
			marked, _ := table(accounts, other)[providerconfig.InRotation].(bool)
			return other != name && marked
		})
		if !turning && kept[providerconfig.Account] == providerconfig.Rotation {
			delete(kept, providerconfig.Account)
		}
		return nil
	})
}

// Address of the provider's server, which must start http:// or https:// once it is read and is kept as written without a slash at its end;
// empty puts the kind's own back, refused for a kind that has none
func (r *Registry) SetAddress(cfg *config.Config, id, address string) error {
	instance, ok := r.Instance(cfg, id)
	if !ok {
		return noProvider(id)
	}
	address = strings.TrimRight(strings.TrimSpace(address), "/")
	if address == "" {
		if kind, known := r.exact(instance.Spec.Name); !known || kind.BaseURL == "" {
			return fmt.Errorf("%s needs the address of its server to send requests to.", instance.Label())
		}
		return instance.Settings.Set(providerconfig.BaseURL, nil)
	}
	if err := WrittenAddress(cfg, address); err != nil {
		return err
	}
	return instance.Settings.Set(providerconfig.BaseURL, address)
}

// Why text can't be the address of a server, nil when it can
func Address(address string) error {
	return addressOf(address, address)
}

// Why an address as a person wrote it can't be the address of a server, judged by what it reads as, each ${NAME} read as the variable it
// names in the profile's environment, and named as it is written; a variable it names that is not set is said to be, never the value of
// one that is
func WrittenAddress(cfg *config.Config, address string) error {
	read, _ := cfg.Expanded(address).(string)
	err := addressOf(strings.TrimRight(strings.TrimSpace(read), "/"), address)
	if err == nil {
		return nil
	}
	if unset := cfg.Unset(config.Setting{}, address); unset != "" {
		return errors.New(err.Error() + " " + unset)
	}
	return err
}

// Why the address read can't be the address of a server, naming it as it is written
func addressOf(read, written string) error {
	if !strings.HasPrefix(read, "http://") && !strings.HasPrefix(read, "https://") {
		return fmt.Errorf("%q can't be an address. Start it with http:// or https://.", written)
	}
	if BaseHost(read) == "" {
		return fmt.Errorf("%q names no server. Write it as http://host:port/path.", written)
	}
	return nil
}

// Offers the provider's models in the model list, or leaves them out: the provider's place in the providers the model list hides, by its
// name in the profile, changed from the list as written so that every other item stays as the person wrote it
func (r *Registry) SetOffered(cfg *config.Config, id string, on bool) error {
	instance, ok := r.Instance(cfg, id)
	if !ok {
		return noProvider(id)
	}
	named := func(name string) bool { return strings.EqualFold(strings.TrimSpace(name), instance.ID) }
	kept, hidden := listed(cfg.Written(modelsconfig.CatalogExcluded), cfg.GetStringSlice(modelsconfig.CatalogExcluded), named)
	if hidden == !on {
		return nil
	}
	if !on {
		kept = append(kept, instance.ID)
	}
	if len(kept) == 0 {
		return cfg.Set(modelsconfig.CatalogExcluded, nil)
	}
	return cfg.Set(modelsconfig.CatalogExcluded, kept)
}

// Whether the model list offers the provider's models
func (i Instance) Offered(cfg *config.Config) bool {
	return !slices.ContainsFunc(cfg.GetStringSlice(modelsconfig.CatalogExcluded), func(name string) bool {
		return strings.EqualFold(strings.TrimSpace(name), i.ID)
	})
}
