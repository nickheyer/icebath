package tools

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Unusable refuses the first key that holds a value its setting can't take, and returns nil when each can.
// The settings read such a value as unset and take the default, which would mislead a start that depends on it.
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

// unusableSaid returns the one-line refusal: the setting, its written text, then the base's words for what it takes.
// When a variable sets the value, the refusal gives the variable and keeps its value out.
func unusableSaid(cfg *config.Config, setting config.Setting, words string) string {
	words = strings.TrimSuffix(strings.TrimPrefix(words, setting.Title+": "), ".")
	for _, variable := range setting.Env {
		if strings.TrimSpace(cfg.Getenv(variable)) != "" {
			return fmt.Sprintf("%s can't take $%s: %s.", setting.Title, variable, words)
		}
	}
	return fmt.Sprintf("%s can't be %q: %s.", setting.Title, strings.TrimSpace(cast.ToString(cfg.Stored(setting.Key))), words)
}
