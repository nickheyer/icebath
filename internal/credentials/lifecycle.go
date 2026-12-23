package credentials

import (
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// Lifecycle propagates .env credential variable updates to mirrored settings, provider outside flags, and account cooldowns.
type Lifecycle struct {
	Providers *provider.Registry
	// Credentials cleared when a key changes.
	Credentials *Registry
}

// Saved updates mirrored API key settings, enables outside env reading, and resets cooldowns when an env var changes.
func (l Lifecycle) Saved(cfg *config.Config, name, old, value string) error {
	if value != "" && old != "" && old != value {
		if _, err := l.mirrors(cfg, old, value); err != nil {
			return err
		}
	}
	for _, instance := range l.readers(cfg, name) {
		if _, err := l.Providers.SetOutside(cfg, instance.ID, name, true); err != nil {
			return err
		}
	}
	if old == value || l.Credentials == nil {
		return nil
	}
	for _, account := range l.keyedBy(cfg, name) {
		if _, err := l.Credentials.Reset(account); err != nil {
			return err
		}
	}
	return nil
}

// Removed disables outside env reading for name and clears mirrored API key settings matching old.
func (l Lifecycle) Removed(cfg *config.Config, name, old string) (bool, error) {
	for _, instance := range l.readers(cfg, name) {
		if _, err := l.Providers.SetOutside(cfg, instance.ID, name, false); err != nil {
			return false, err
		}
	}
	if old == "" {
		return false, nil
	}
	scrubbed, err := l.mirrors(cfg, old, "")
	return len(scrubbed) > 0, err
}

// readers returns profile providers accepting env var name.
func (l Lifecycle) readers(cfg *config.Config, name string) []provider.Instance {
	var out []provider.Instance
	for _, instance := range l.Providers.Instances(cfg) {
		if slices.Contains(instance.Spec.KeyEnvNames(), name) {
			out = append(out, instance)
		}
	}
	return out
}

// keyedBy returns outside accounts for matching providers and named accounts linked to env var name.
func (l Lifecycle) keyedBy(cfg *config.Config, name string) []Account {
	var out []Account
	for _, instance := range l.Providers.Instances(cfg) {
		if slices.Contains(instance.Spec.KeyEnvNames(), name) {
			out = append(out, Account{Provider: instance, Fields: instance.Settings.Bare()})
		}
		for _, account := range instance.Accounts {
			if strings.TrimSpace(instance.AccountFields(account).GetString(providerconfig.KeyEnv)) == name {
				out = append(out, Of(instance, account))
			}
		}
	}
	return out
}

// mirrors updates or deletes unlocked stored API key fields matching old, removing accounts left without credentials.
func (l Lifecycle) mirrors(cfg *config.Config, old, value string) ([]string, error) {
	var replacement any
	if value != "" {
		replacement = value
	}
	var touched []string
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			if !strings.HasSuffix(setting.Key, "."+providerconfig.APIKeyField) || !cfg.Holds(setting.Key) || cfg.Lock(setting.Key) != nil {
				continue
			}
			if held, _ := cfg.Stored(setting.Key).(string); held != old {
				continue
			}
			if instance, name, ok := l.keeper(cfg, setting.Key); ok && replacement == nil && !Of(instance, name).Holds(providerconfig.APIKeyField) {
				if _, err := l.Providers.RemoveAccount(context.Background(), cfg, instance.ID, name); err != nil {
					return nil, err
				}
			} else if err := cfg.Set(setting.Key, replacement); err != nil {
				return nil, err
			}
			touched = append(touched, setting.Key)
		}
	}
	return touched, nil
}

// keeper parses a provider account API key config path and returns its provider instance and account name.
func (l Lifecycle) keeper(cfg *config.Config, key string) (provider.Instance, string, bool) {
	parts := strings.Split(key, ".")
	if len(parts) != 5 || parts[0] != providerconfig.Key || parts[2] != providerconfig.Accounts || parts[4] != providerconfig.APIKeyField {
		return provider.Instance{}, "", false
	}
	instance, ok := l.Providers.Instance(cfg, parts[1])
	if !ok || instance.ID != parts[1] || !slices.Contains(instance.Accounts, parts[3]) {
		return provider.Instance{}, "", false
	}
	return instance, parts[3], true
}
