package tools

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Unusable validates the configured values for keys and returns an error for the first invalid setting, or nil if all are valid.
// Invalid settings otherwise silently fall back to defaults.
func Unusable(cfg *config.Config, keys ...string) error {
	for _, key := range keys {
		_, setting, ok := cfg.Setting(key)
		if !ok {
			continue
		}
		if words := cfg.Unusable(setting); words != "" {
			return errors.New(unusableSaid(cfg, setting, words))
		}
	}
	return nil
}

// unusableSaid formats a one-line validation error without exposing environment variable values.
func unusableSaid(cfg *config.Config, setting config.Setting, words string) string {
	words = strings.TrimSuffix(strings.TrimPrefix(words, setting.Title+": "), ".")
	for _, variable := range setting.Env {
		if strings.TrimSpace(cfg.Getenv(variable)) != "" {
			return fmt.Sprintf("%s cannot use $%s: %s.", setting.Title, variable, words)
		}
	}
	return fmt.Sprintf("%s cannot be %q: %s.", setting.Title, strings.TrimSpace(cast.ToString(cfg.Stored(setting.Key))), words)
}
