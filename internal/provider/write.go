package provider

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// SetOutside turns off or on a credential that the provider finds outside its accounts: a variable with a key, or the sign-in that
// another program keeps on this computer. The source is the name of the variable or program, and a list item matches it in its written
// form or in its expanded form. The choice lives in the provider's Ignored list, which nothing else writes. Only that item changes, and
// every other item keeps the form the user wrote. It reports whether the list changed
func (r *Registry) SetOutside(cfg *config.Config, id, source string, on bool) (bool, error) {
	instance, ok := r.Instance(cfg, id)
	source = strings.TrimSpace(source)
	switch {
	case !ok:
		return false, noProvider(id)
	case source == "":
		return false, fmt.Errorf("Give the variable or program with the key or sign-in that %s should use or ignore.", instance.Label())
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

// listed returns the written list without the items that match. An item matches when named reports true for its written text or for
// the expanded text at the same place in read. A kept item stays in its written form with every ${NAME} in it. It also reports whether
// any item matched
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

// KeepKey writes the key that an account read from a variable into the account itself, in one write, and the account stops reading the
// variable. The account keeps the limits it ran into because the key does not change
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

// Takes reports whether the provider uses a credential found outside its accounts. The source is the name of the variable or program that
// gives the credential
func (i Instance) Takes(source string) bool {
	return !slices.Contains(i.Settings.GetStringSlice(providerconfig.Ignored), strings.TrimSpace(source))
}

// SetTurns turns rotation on or off for an account. The same write updates the provider's account choice: when the last account in
// rotation leaves it while the provider rotates its accounts, the choice is cleared, and the provider tries every account in order again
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

// SetAddress writes the server address for the provider. The address must start with http:// or https:// after its variables are
// expanded, and the written form is kept without a trailing slash. An empty address removes the setting, so the provider uses its
// kind's default address. An empty address is refused when the kind has no default address
func (r *Registry) SetAddress(cfg *config.Config, id, address string) error {
	instance, ok := r.Instance(cfg, id)
	if !ok {
		return noProvider(id)
	}
	address = strings.TrimRight(strings.TrimSpace(address), "/")
	if address == "" {
		if kind, known := r.named(instance.Spec.Name); !known || kind.BaseURL == "" {
			return fmt.Errorf("%s needs its server address.", instance.Label())
		}
		return instance.Settings.Set(providerconfig.BaseURL, nil)
	}
	if err := WrittenAddress(cfg, address); err != nil {
		return err
	}
	return instance.Settings.Set(providerconfig.BaseURL, address)
}

// Address returns the reason that text can't be a server address, or nil when the text is a usable address
func Address(address string) error {
	return addressOf(address, address)
}

// WrittenAddress returns the reason that an address in the user's written form can't be a server address, or nil when it is usable. The
// check reads each ${NAME} from the profile's environment, and the refusal shows the written form. A refusal also lists each variable
// in the address that is not set, and never shows the value of a variable that is set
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

// addressOf returns the reason that the expanded address read can't be a server address, and shows the written form in the refusal. A
// usable address starts with http:// or https://, has an origin with a host and a valid port (BaseOrigin), and parses as a URL for
// Go's HTTP client
func addressOf(read, written string) error {
	if !strings.HasPrefix(read, "http://") && !strings.HasPrefix(read, "https://") {
		return fmt.Errorf("%q can't be an address. Start it with http:// or https://.", written)
	}
	if _, err := url.Parse(read); err != nil || httpx.BaseOrigin(read).Host == "" {
		return fmt.Errorf("%q is not a server address. Write it as http://host:port/path.", written)
	}
	return nil
}

// SetOffered shows or hides the provider's models in the model list. The provider's Models setting starts with NoModels while the models
// are hidden, and the picked models after that entry stay unchanged, so the same models come back when they are shown again
func (r *Registry) SetOffered(cfg *config.Config, id string, on bool) error {
	instance, ok := r.Instance(cfg, id)
	if !ok {
		return noProvider(id)
	}
	if instance.Hidden != on {
		return nil
	}
	picked := slices.DeleteFunc(slices.Clone(instance.Listed), func(model string) bool { return model == providerconfig.NoModels })
	if !on {
		return instance.Settings.Set(providerconfig.Models, append([]string{providerconfig.NoModels}, picked...))
	}
	if len(picked) == 0 {
		return instance.Settings.Set(providerconfig.Models, nil)
	}
	return instance.Settings.Set(providerconfig.Models, picked)
}

// Offered reports whether the model list offers the provider's models
func (i Instance) Offered() bool {
	return !i.Hidden
}
